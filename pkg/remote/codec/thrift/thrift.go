/*
 * Copyright 2021 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package thrift

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cloudwego/frugal"
	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/internal/generic"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec"
	"github.com/cloudwego/kitex/pkg/remote/codec/perrors"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/pkg/stats"
)

// CodecType is config of the thrift codec. Priority: Frugal > FastMode > Normal
type CodecType int

const (
	// Basic can be used for disabling fastCodec and frugal
	Basic     CodecType = 0b0000
	FastWrite CodecType = 0b0001
	FastRead  CodecType = 0b0010

	FastReadWrite = FastRead | FastWrite

	FrugalWrite CodecType = 0b0100
	FrugalRead  CodecType = 0b1000

	FrugalReadWrite = FrugalWrite | FrugalRead

	EnableSkipDecoder CodecType = 0b10000
)

var (
	errEncodeMismatchMsgType = remote.NewTransErrorWithMsg(remote.InvalidProtocol,
		"encode failed, codec msg type not match with thriftCodec")
	errDecodeMismatchMsgType = remote.NewTransErrorWithMsg(remote.InvalidProtocol,
		"decode failed, codec msg type not match with thriftCodec")
)

const (
	thriftBinaryVersion1    = 0x80010000
	thriftBinaryVersionMask = 0xffff0000
	thriftMessageTypeMask   = 0x0000ffff
)

// NewThriftCodec creates the thrift binary codec.
func NewThriftCodec() remote.PayloadCodec {
	return &thriftCodec{FastWrite | FastRead}
}

// IsThriftCodec checks if the codec is thriftCodec
func IsThriftCodec(c remote.PayloadCodec) bool {
	_, ok := c.(*thriftCodec)
	return ok
}

// NewThriftFrugalCodec creates the thrift binary codec powered by frugal.
// Eg: xxxservice.NewServer(handler, server.WithPayloadCodec(thrift.NewThriftCodecWithConfig(thrift.FastWrite | thrift.FastRead)))
func NewThriftCodecWithConfig(c CodecType) remote.PayloadCodec {
	return &thriftCodec{c}
}

// NewThriftCodecDisableFastMode creates the thrift binary codec which can control if do fast codec.
// Eg: xxxservice.NewServer(handler, server.WithPayloadCodec(thrift.NewThriftCodecDisableFastMode(true, true)))
func NewThriftCodecDisableFastMode(disableFastWrite, disableFastRead bool) remote.PayloadCodec {
	var c CodecType
	if !disableFastRead {
		c |= FastRead
	}
	if !disableFastWrite {
		c |= FastWrite
	}
	return &thriftCodec{c}
}

// thriftCodec implements PayloadCodec
type thriftCodec struct {
	CodecType
}

var (
	_ codec.PreparedPayloadCodec = (*thriftCodec)(nil)
	_ codec.PreparedPayloadCodec = thriftCodec{}
)

// IsSet returns true if t is set
func (c thriftCodec) IsSet(t CodecType) bool {
	return c.CodecType&t != 0
}

// IsDataLenDeterministic return true if dataLen > 0 or we can use SkipDecoder
func (c thriftCodec) IsDataLenDeterministic(dataLen int) bool {
	return dataLen > 0 || c.IsSet(EnableSkipDecoder)
}

type preparedPayloadSizeBuffer interface {
	SetPreparedPayloadSize(n int)
	TakePreparedPayloadSize() (int, bool)
}

func setPreparedPayloadSize(out remote.ByteBuffer, n int) {
	if pb, ok := out.(preparedPayloadSizeBuffer); ok {
		pb.SetPreparedPayloadSize(n)
	}
}

func takePreparedPayloadSize(out bufiox.Writer) (int, bool) {
	if pb, ok := out.(preparedPayloadSizeBuffer); ok {
		return pb.TakePreparedPayloadSize()
	}
	return 0, false
}

type fastMarshalDirectOut interface {
	remote.NocopyWrite
	remote.FastMarshalDirectWriter
}

func willUseFastMarshalDirect(out remote.ByteBuffer, allowDirect bool) bool {
	if !allowDirect || !fastMarshalDirectOn() {
		return false
	}
	_, ok := out.(fastMarshalDirectOut)
	return ok
}

func planFrugalWrite(data interface{}, methodName string, msgType remote.MessageType, seqID int32, beginLen int) codec.PayloadWritePlan {
	objectLen := frugal.EncodedSize(data)
	if objectLen < 0 {
		return codec.PayloadWritePlan{}
	}
	return codec.PayloadWritePlan{
		Size:            beginLen + objectLen,
		Exact:           true,
		Kind:            codec.PayloadWritePlanThriftFrugalExact,
		MsgType:         msgType,
		SeqID:           seqID,
		BeginLen:        beginLen,
		ExactPayloadLen: objectLen,
		MethodName:      methodName,
	}
}

func planFastCodecWrite(data interface{}, fc thrift.FastCodec, methodName string, msgType remote.MessageType, seqID int32, beginLen int, direct bool) codec.PayloadWritePlan {
	if direct {
		e, hint, ok := fastMarshalHintByKey(typeKeyOf(data))
		size := 0
		if ok && hint > 0 {
			usable := hint
			if usable > fastMarshalMaxEstimate {
				usable = fastMarshalMaxEstimate
			}
			size = beginLen + usable + usable/fastMarshalDirectSlackDiv + fastMarshalDirectSlackMin
		}
		return codec.PayloadWritePlan{
			Size:       size,
			Kind:       codec.PayloadWritePlanThriftFastDirect,
			MsgType:    msgType,
			SeqID:      seqID,
			BeginLen:   beginLen,
			FastHint:   hint,
			MethodName: methodName,
			FastCodec:  fc,
			FastEntry:  e,
		}
	}
	payloadLen := fc.BLength()
	if payloadLen < 0 {
		return codec.PayloadWritePlan{}
	}
	return codec.PayloadWritePlan{
		Size:            beginLen + payloadLen,
		Exact:           true,
		Kind:            codec.PayloadWritePlanThriftFastExact,
		MsgType:         msgType,
		SeqID:           seqID,
		BeginLen:        beginLen,
		ExactPayloadLen: payloadLen,
		MethodName:      methodName,
		FastCodec:       fc,
	}
}

// PlanPayloadWrite selects the encode path and computes pre-encode size info on
// the stack so MarshalPrepared runs in a single pass with no duplicate type/map
// lookups or buffer stashing.
func (c thriftCodec) PlanPayloadWrite(message remote.Message, out remote.ByteBuffer, fdw codec.FastDirectWriteBuffer) codec.PayloadWritePlan {
	if message == nil || message.MessageType() == remote.Exception {
		return codec.PayloadWritePlan{}
	}
	data := message.Data()
	if data == nil {
		return codec.PayloadWritePlan{}
	}
	ri := message.RPCInfo()
	if ri == nil {
		return codec.PayloadWritePlan{}
	}
	inv := ri.Invocation()
	if inv == nil {
		return codec.PayloadWritePlan{}
	}
	methodName := inv.MethodName()
	if methodName == "" {
		return codec.PayloadWritePlan{}
	}
	msgType := message.MessageType()
	seqID := inv.SeqID()
	beginLen := thrift.Binary.MessageBeginLength(methodName)
	allowDirect := remote.IsProxylessMessage(message)
	direct := allowDirect && fastMarshalDirectOn() && (fdw != nil || func() bool { _, ok := out.(fastMarshalDirectOut); return ok }())

	if !c.IsSet(FrugalWrite) && c.IsSet(FastWrite) {
		if fc, ok := data.(thrift.FastCodec); ok {
			return planFastCodecWrite(data, fc, methodName, msgType, seqID, beginLen, direct)
		}
	}

	typecodec := getTypeCodec(data)
	if c.IsSet(FrugalWrite) && typecodec.Frugal {
		return planFrugalWrite(data, methodName, msgType, seqID, beginLen)
	}
	if c.IsSet(FastWrite) && typecodec.FastCodec {
		return planFastCodecWrite(data, data.(thrift.FastCodec), methodName, msgType, seqID, beginLen, direct)
	}
	if _, ok := data.(generic.ThriftWriter); ok {
		return codec.PayloadWritePlan{}
	}
	if typecodec.Apache {
		return codec.PayloadWritePlan{}
	}
	if typecodec.FastCodec {
		return planFastCodecWrite(data, data.(thrift.FastCodec), methodName, msgType, seqID, beginLen, direct)
	}
	if typecodec.Frugal {
		return planFrugalWrite(data, methodName, msgType, seqID, beginLen)
	}
	return codec.PayloadWritePlan{}
}

// MarshalPrepared encodes the payload using the stack-passed PayloadWritePlan.
func (c thriftCodec) MarshalPrepared(ctx context.Context, message remote.Message, out remote.ByteBuffer, fdw codec.FastDirectWriteBuffer, plan codec.PayloadWritePlan) error {
	switch plan.Kind {
	case codec.PayloadWritePlanThriftFastDirect:
		var e *fastMarshalEntry
		if plan.FastEntry != nil {
			e, _ = plan.FastEntry.(*fastMarshalEntry)
		}
		if fdw != nil {
			if err, done := fastMarshalDirect(out, fdw, nil, nil, plan.MethodName, plan.MsgType, plan.SeqID, plan.FastCodec, plan.BeginLen, e, plan.FastHint); done {
				return err
			}
			return fastMarshalExact(out, fdw, nil, plan.MethodName, plan.MsgType, plan.SeqID, plan.FastCodec, plan.BeginLen, -1, true)
		}
		nw, _ := out.(remote.NocopyWrite)
		var cw fastDirectCapWriter
		if plan.MsgType != remote.Call {
			if dcw, ok := out.(fastDirectCapWriter); ok {
				cw = dcw
				if nw == nil {
					nw = dcw
				}
			}
		}
		if err, done := fastMarshalDirect(out, nil, nw, cw, plan.MethodName, plan.MsgType, plan.SeqID, plan.FastCodec, plan.BeginLen, e, plan.FastHint); done {
			return err
		}
		return fastMarshalExact(out, nil, nw, plan.MethodName, plan.MsgType, plan.SeqID, plan.FastCodec, plan.BeginLen, -1, true)

	case codec.PayloadWritePlanThriftFastExact:
		var nw remote.NocopyWrite
		if fdw == nil {
			nw, _ = out.(remote.NocopyWrite)
		}
		return fastMarshalExact(out, fdw, nw, plan.MethodName, plan.MsgType, plan.SeqID, plan.FastCodec, plan.BeginLen, plan.ExactPayloadLen, false)

	case codec.PayloadWritePlanThriftFrugalExact:
		return frugalMarshalWithSize(out, fdw, plan.MethodName, plan.MsgType, plan.SeqID, message.Data(), plan.ExactPayloadLen)

	default:
		return c.Marshal(ctx, message, out)
	}
}

func planFrugalWriteSize(out remote.ByteBuffer, beginLen int, data interface{}) (int, bool) {
	objectLen := frugal.EncodedSize(data)
	if objectLen < 0 {
		return 0, false
	}
	setPreparedPayloadSize(out, objectLen)
	return beginLen + objectLen, true
}

func planFastCodecWriteSize(out remote.ByteBuffer, allowDirect bool, beginLen int, data interface{}, fc thrift.FastCodec) (int, bool) {
	if willUseFastMarshalDirect(out, allowDirect) {
		_, hint, ok := fastMarshalHintByKey(typeKeyOf(data))
		if !ok || hint <= 0 {
			return 0, false
		}
		usable := hint
		if usable > fastMarshalMaxEstimate {
			usable = fastMarshalMaxEstimate
		}
		return beginLen + usable + usable/fastMarshalDirectSlackDiv + fastMarshalDirectSlackMin, false
	}
	payloadLen := fc.BLength()
	if payloadLen < 0 {
		return 0, false
	}
	setPreparedPayloadSize(out, payloadLen)
	return beginLen + payloadLen, true
}

// PlanPayloadWriteSize splits deterministic exact write sizes (Frugal and
// non-direct FastCodec) from adaptive fastMarshalTable estimates (only used
// when fastMarshalDirect skips BLength) for custom MetaEncoder callers.
func (c thriftCodec) PlanPayloadWriteSize(message remote.Message, out remote.ByteBuffer) (size int, exact bool) {
	if message == nil || message.MessageType() == remote.Exception {
		return 0, false
	}
	data := message.Data()
	if data == nil {
		return 0, false
	}
	ri := message.RPCInfo()
	if ri == nil || ri.Invocation() == nil {
		return 0, false
	}
	methodName := ri.Invocation().MethodName()
	if methodName == "" {
		return 0, false
	}
	beginLen := thrift.Binary.MessageBeginLength(methodName)
	allowDirect := remote.IsProxylessMessage(message)

	if !c.IsSet(FrugalWrite) && c.IsSet(FastWrite) {
		if fc, ok := data.(thrift.FastCodec); ok {
			return planFastCodecWriteSize(out, allowDirect, beginLen, data, fc)
		}
	}

	typecodec := getTypeCodec(data)
	if c.IsSet(FrugalWrite) && typecodec.Frugal {
		return planFrugalWriteSize(out, beginLen, data)
	}
	if c.IsSet(FastWrite) && typecodec.FastCodec {
		return planFastCodecWriteSize(out, allowDirect, beginLen, data, data.(thrift.FastCodec))
	}
	if _, ok := data.(generic.ThriftWriter); ok {
		return 0, false
	}
	if typecodec.Apache {
		return 0, false
	}
	if typecodec.FastCodec {
		return planFastCodecWriteSize(out, allowDirect, beginLen, data, data.(thrift.FastCodec))
	}
	if typecodec.Frugal {
		return planFrugalWriteSize(out, beginLen, data)
	}
	return 0, false
}

// Marshal implements the remote.PayloadCodec interface.
func (c thriftCodec) Marshal(ctx context.Context, message remote.Message, out remote.ByteBuffer) error {
	// prepare info
	methodName := message.RPCInfo().Invocation().MethodName()
	if methodName == "" {
		// An early protocol failure can map to an exception before the method
		// name is known; the sidecar writes it as an unframed binary exception
		// with an empty method name. Normal RPC messages still require one.
		_, earlyException := remote.PeekMessageTag(message, remote.EarlyException)
		if message.MessageType() != remote.Exception || !earlyException {
			return errors.New("empty methodName in thrift Marshal")
		}
	}
	msgType := message.MessageType()
	seqID := message.RPCInfo().Invocation().SeqID()
	allowDirect := remote.IsProxylessMessage(message)

	// ???? for fixing resp==nil, err==nil? don't know
	if err := codec.NewDataIfNeeded(methodName, message); err != nil {
		return err
	}
	data := message.Data()
	if message.MessageType() == remote.Exception {
		// if remote.Exception, we always use fastcodec
		if transErr, ok := data.(*remote.TransError); ok {
			ex := thrift.NewApplicationException(transErr.TypeID(), transErr.Error())
			return fastMarshal(out, methodName, msgType, seqID, ex, allowDirect)
		} else if err, ok := data.(error); ok {
			ex := thrift.NewApplicationException(remote.InternalError, err.Error())
			return fastMarshal(out, methodName, msgType, seqID, ex, allowDirect)
		} else {
			return fmt.Errorf("got %T for remote.Exception", data)
		}
	}

	// Strict priority: Frugal > FastMode > Normal.
	// Fast-path FastCodec assertion avoids getTypeCodec (reflect.TypeOf + sync.Map.Load)
	// whenever FrugalWrite is disabled and FastWrite is enabled.
	if !c.IsSet(FrugalWrite) && c.IsSet(FastWrite) {
		if fc, ok := data.(thrift.FastCodec); ok {
			return fastMarshal(out, methodName, msgType, seqID, fc, allowDirect)
		}
	}

	typecodec := getTypeCodec(data)

	// encode with frugal codec
	if c.IsSet(FrugalWrite) && typecodec.Frugal {
		return frugalMarshal(out, methodName, msgType, seqID, data)
	}

	// encode with FastWrite
	if c.IsSet(FastWrite) && typecodec.FastCodec {
		return fastMarshal(out, methodName, msgType, seqID, data.(thrift.FastCodec), allowDirect)
	}

	// generic call
	if msg, ok := data.(generic.ThriftWriter); ok {
		return encodeGenericThrift(out, ctx, methodName, msgType, seqID, msg)
	}

	// fallback to old thrift way (slow)
	if typecodec.Apache {
		return apacheMarshal(out, ctx, methodName, msgType, seqID, data)
	}

	// try fallback to fastcodec or frugal even though CodecType=Basic
	if typecodec.FastCodec {
		return fastMarshal(out, methodName, msgType, seqID, data.(thrift.FastCodec), allowDirect)
	}
	if typecodec.Frugal {
		return frugalMarshal(out, methodName, msgType, seqID, data)
	}
	return errEncodeMismatchMsgType
}

func encodeGenericThrift(out bufiox.Writer, ctx context.Context, method string, msgType remote.MessageType, seqID int32, msg generic.ThriftWriter) error {
	binaryWriter := thrift.NewBufferWriter(out)
	if err := binaryWriter.WriteMessageBegin(method, thrift.TMessageType(msgType), seqID); err != nil {
		return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("thrift marshal, Write failed: %s", err.Error()))
	}
	binaryWriter.Recycle()
	if err := msg.Write(ctx, method, out); err != nil {
		return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("thrift marshal, Write failed: %s", err.Error()))
	}
	return nil
}

// Unmarshal implements the remote.PayloadCodec interface.
func (c thriftCodec) Unmarshal(ctx context.Context, message remote.Message, in remote.ByteBuffer) error {
	proxyless := remote.IsProxylessMessage(message)
	// ReadMessageBegin uses a stream reader. Check the fixed fields and
	// method length against this frame before reading the name or sequence.
	// PurePayload has no declared size and follows the streaming read below.
	var peekedPrefix []byte
	if proxyless {
		if n := message.PayloadLen(); n > 0 && message.RPCRole() == remote.Client && message.MessageType() == remote.Reply {
			base := thrift.Binary.MessageBeginLength("")
			if n < base {
				return perrors.NewProtocolErrorWithMsg("truncated Thrift response envelope")
			}
			prefix, err := in.Peek(8)
			if err != nil {
				return perrors.NewProtocolErrorWithErrMsg(err, "cannot read Thrift response envelope")
			}
			if uint64(binary.BigEndian.Uint32(prefix[4:])) > uint64(n-base) {
				return perrors.NewProtocolErrorWithMsg("Thrift method and sequence exceed response frame")
			}
			peekedPrefix = prefix
		}
	}

	payloadLen := message.PayloadLen()
	if payloadLen > 0 && message.MessageType() != remote.Exception {
		// Framed binary Thrift: validate the fixed VERSION_1 envelope with one
		// Peek(8) and one Next, avoiding the BufferReader pool and its three
		// separate ByteBuffer reads. Any anomaly falls back to BufferReader
		// below with the original error paths.
		prefix := peekedPrefix
		var err error
		if len(prefix) < 8 {
			prefix, err = in.Peek(8)
		}
		if err == nil {
			header := binary.BigEndian.Uint32(prefix)
			nameLen := int(int32(binary.BigEndian.Uint32(prefix[4:])))
			wireType := thrift.TMessageType(header & thriftMessageTypeMask)
			if header&thriftBinaryVersionMask == thriftBinaryVersion1 && wireType != thrift.EXCEPTION &&
				payloadLen >= 12 && nameLen >= 0 && nameLen <= payloadLen-12 {
				env, nerr := in.Next(12 + nameLen)
				if nerr != nil {
					return perrors.NewProtocolErrorWithErrMsg(nerr,
						fmt.Sprintf("thrift unmarshal, ReadMessageBegin failed: %s", nerr.Error()))
				}
				msgType := wireType
				seqID := int32(binary.BigEndian.Uint32(env[8+nameLen:]))
				methodNameBytes := env[8 : 8+nameLen]
				if proxyless && message.RPCRole() == remote.Client && message.MessageType() == remote.Reply &&
					remote.MessageType(msgType) == remote.Stream {
					return remote.NewTransErrorWithMsg(remote.InvalidMessageTypeException,
						fmt.Sprintf("client side, invalid message type %d", msgType))
				}
				var call *remote.UnaryCall
				if proxyless && message.RPCRole() == remote.Server {
					call = remote.UnaryCallForMessage(ctx, message)
				}
				var methodName string
				peekedMatch := false
				if call != nil && call.RequestHeaderPeeked && message.RPCRole() == remote.Server {
					if inv := message.RPCInfo().Invocation(); inv != nil && inv.MethodInfo() != nil &&
						remote.MessageType(msgType) == message.MessageType() &&
						seqID == inv.SeqID() &&
						string(methodNameBytes) == inv.MethodName() {
						methodName = inv.MethodName()
						peekedMatch = true
					}
				}
				if !peekedMatch {
					if err := codec.UpdateMsgType(uint32(msgType), message); err != nil {
						return err
					}
					if err := codec.SetOrCheckSeqID(seqID, message); err != nil {
						return err
					}
					methodName, err = codec.SetOrCheckMethodNameBytes(ctx, methodNameBytes, message)
					if err != nil {
						return err
					}
				}
				dataLen := payloadLen - (12 + nameLen)
				clientReply := false
				if proxyless {
					clientReply = message.RPCRole() == remote.Client && payloadLen > 0 &&
						(message.MessageType() == remote.Reply || message.MessageType() == remote.Exception)
					if clientReply && dataLen <= 0 {
						return remote.NewTransErrorWithMsg(remote.ProtocolError, "missing Thrift response body")
					}
				}
				checkSize := clientReply || (call != nil && call.RequestBodyReplaced)
				if checkSize && !clientReply && dataLen <= 0 {
					return remote.NewTransErrorWithMsg(remote.ProtocolError, "missing Thrift body")
				}
				if message.Data() == nil {
					if err := codec.NewDataIfNeeded(methodName, message); err != nil {
						return err
					}
				}
				data := message.Data()
				if dataLen < 0 {
					dataLen = 0
				}
				ri := message.RPCInfo()
				rpcinfo.Record(ctx, ri, stats.WaitReadStart, nil)
				if !c.IsSet(FrugalRead) && c.IsSet(FastRead) && c.IsDataLenDeterministic(dataLen) {
					if fc, ok := data.(thrift.FastCodec); ok {
						err = fastUnmarshalCodec(in, fc, dataLen, checkSize)
						rpcinfo.Record(ctx, ri, stats.WaitReadFinish, err)
						return err
					}
				}
				if msg, ok := data.(generic.ThriftReader); ok {
					err = unmarshalGenericThrift(ctx, msg, methodName, dataLen, in, checkSize)
				} else {
					err = c.decodeThriftData(ctx, in, data, dataLen, checkSize)
				}
				rpcinfo.Record(ctx, ri, stats.WaitReadFinish, err)
				return err
			}
		}
	}

	br := thrift.NewBufferReader(in)
	defer br.Recycle()

	methodName, msgType, seqID, err := br.ReadMessageBegin()
	if err != nil {
		return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("thrift unmarshal, ReadMessageBegin failed: %s", err.Error()))
	}
	// UpdateMsgType also supports streaming. A unary reply must never
	// switch to Stream, which would bypass response sequence validation.
	if proxyless && message.RPCRole() == remote.Client && message.MessageType() == remote.Reply && remote.MessageType(msgType) == remote.Stream {
		return remote.NewTransErrorWithMsg(remote.InvalidMessageTypeException, fmt.Sprintf("client side, invalid message type %d", msgType))
	}
	if err = codec.UpdateMsgType(uint32(msgType), message); err != nil {
		return err
	}

	dataLen := message.PayloadLen() - thrift.Binary.MessageBeginLength(methodName)
	clientReply := false
	if proxyless {
		clientReply = message.RPCRole() == remote.Client && message.PayloadLen() > 0 &&
			(message.MessageType() == remote.Reply || message.MessageType() == remote.Exception)
		if clientReply && dataLen <= 0 {
			return remote.NewTransErrorWithMsg(remote.ProtocolError, "missing Thrift response body")
		}
	}
	// Loose exception validation keeps compatibility with older proxies and
	// Thrift 0.9.2, which may synthesize an exception without a method name.
	if message.MessageType() == remote.Exception {
		if proxyless {
			if message.RPCRole() == remote.Client {
				if seqID != 0 {
					expectSeqID := message.RPCInfo().Invocation().SeqID()
					if expectSeqID != seqID {
						return remote.NewTransErrorWithMsg(remote.BadSequenceID, fmt.Sprintf("method[%s] out of order sequence response, expect[%d], receive[%d]", message.RPCInfo().Invocation().MethodName(), expectSeqID, seqID))
					}
				}
				if seqID != 0 || methodName != "" {
					if err = codec.SetOrCheckMethodName(ctx, methodName, message); err != nil {
						return err
					}
				}
			}
			return unmarshalThriftExceptionBounded(in, dataLen)
		}
		return unmarshalThriftException(in)
	}

	if err = validateMessageBeforeDecode(ctx, message, seqID, methodName); err != nil {
		return err
	}

	// decode thrift data
	data := message.Data()
	// For Buffer Protocol, dataLen would be negative. Set it to zero so as not to confuse
	if dataLen < 0 {
		dataLen = 0
	}

	checkSize := clientReply
	if !checkSize && proxyless && message.RPCRole() == remote.Server {
		if call := remote.UnaryCallForMessage(ctx, message); call != nil && call.RequestBodyReplaced {
			checkSize = true
		}
	}
	if checkSize && !clientReply && dataLen <= 0 {
		return remote.NewTransErrorWithMsg(remote.ProtocolError, "missing Thrift body")
	}
	ri := message.RPCInfo()
	rpcinfo.Record(ctx, ri, stats.WaitReadStart, nil)
	if msg, ok := data.(generic.ThriftReader); ok {
		err = unmarshalGenericThrift(ctx, msg, methodName, dataLen, in, checkSize)
	} else {
		err = c.decodeThriftData(ctx, in, data, dataLen, checkSize)
	}
	rpcinfo.Record(ctx, ri, stats.WaitReadFinish, err)
	if err != nil {
		return err
	}
	return err
}

func unmarshalGenericThrift(ctx context.Context, msg generic.ThriftReader, methodName string, dataLen int, in remote.ByteBuffer, checkSize bool) error {
	if checkSize {
		if dataLen <= 0 {
			return remote.NewTransErrorWithMsg(remote.ProtocolError, "missing Thrift body")
		}
		buf, err := in.Next(dataLen)
		if err != nil {
			return remote.NewTransError(remote.ProtocolError, err)
		}
		br := remote.NewReaderBuffer(buf)
		err = msg.Read(ctx, methodName, dataLen, br)
		rem := br.ReadableLen()
		_ = br.Release(err)
		if err != nil {
			return remote.NewTransError(remote.ProtocolError, err)
		}
		return checkThriftSize(len(buf)-rem, dataLen)
	}
	if err := msg.Read(ctx, methodName, dataLen, in); err != nil {
		return remote.NewTransError(remote.ProtocolError, err)
	}
	return nil
}

// validateMessageBeforeDecode validate message before decode
func validateMessageBeforeDecode(ctx context.Context, message remote.Message, seqID int32, methodName string) (err error) {
	// For server side, the following error can be sent back and 'SetSeqID' should be executed first to ensure the seqID
	// is right when return Exception back.
	if err = codec.SetOrCheckSeqID(seqID, message); err != nil {
		return err
	}

	if err = codec.SetOrCheckMethodName(ctx, methodName, message); err != nil {
		return err
	}

	if err = codec.NewDataIfNeeded(methodName, message); err != nil {
		return err
	}
	return nil
}

// Name implements the remote.PayloadCodec interface.
func (c thriftCodec) Name() string {
	return serviceinfo.Thrift.String()
}
