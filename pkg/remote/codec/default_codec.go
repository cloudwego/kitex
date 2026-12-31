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

package codec

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/cloudwego/gopkg/protocol/thrift"
	"github.com/cloudwego/gopkg/protocol/ttheader"
	"github.com/cloudwego/netpoll"

	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec/perrors"
	netpolltrans "github.com/cloudwego/kitex/pkg/remote/trans/netpoll"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

// The byte count of 32 and 16 integer values.
const (
	Size32 = 4
	Size16 = 2
)

const (
	// ThriftV1Magic is the magic code for thrift.VERSION_1
	ThriftV1Magic = 0x80010000
	// ProtobufV1Magic is the magic code for kitex protobuf
	ProtobufV1Magic = 0x90010000

	// MagicMask is bit mask for checking version.
	MagicMask = 0xffff0000
)

var (
	ttHeaderCodec   = ttHeader{}
	meshHeaderCodec = meshHeader{}

	_ remote.Codec       = (*defaultCodec)(nil)
	_ remote.MetaDecoder = (*defaultCodec)(nil)
)

// NewDefaultCodec creates the default protocol sniffing codec supporting thrift and protobuf.
func NewDefaultCodec() remote.Codec {
	// No size limit by default
	return &defaultCodec{
		CodecConfig{MaxSize: 0},
	}
}

// NewDefaultCodecWithSizeLimit creates the default protocol sniffing codec supporting thrift and protobuf but with size limit.
// maxSize is in bytes
func NewDefaultCodecWithSizeLimit(maxSize int) remote.Codec {
	return &defaultCodec{
		CodecConfig{MaxSize: maxSize},
	}
}

// NewDefaultCodecWithConfig creates the default protocol sniffing codec supporting thrift and protobuf with the input config.
func NewDefaultCodecWithConfig(cfg CodecConfig) remote.Codec {
	if cfg.CRC32Check {
		// TODO: crc32 has higher priority now.
		cfg.PayloadValidator = NewCRC32PayloadValidator()
	}
	return &defaultCodec{cfg}
}

// CodecConfig is the config of defaultCodec
type CodecConfig struct {
	// maxSize limits the max size of the payload
	MaxSize int

	// If crc32Check is true, the codec will validate the payload using crc32c.
	// Only effective when transport is TTHeader.
	// Payload is all the data after TTHeader.
	CRC32Check bool

	// PayloadValidator is used to validate payload with customized checksum logic.
	// It prepares a value based on payload in sender-side and validates the value in receiver-side.
	// It can only be used when ttheader is enabled.
	PayloadValidator PayloadValidator
}

type defaultCodec struct {
	CodecConfig
}

// EncodePayload encode payload
func (c *defaultCodec) EncodePayload(ctx context.Context, message remote.Message, out remote.ByteBuffer) error {
	return c.encodePayloadWithCodec(ctx, message, out, nil, nil, nil, PayloadWritePlan{})
}

func (c *defaultCodec) encodePayloadWithCodec(ctx context.Context, message remote.Message, out remote.ByteBuffer, pCodec remote.PayloadCodec, fdw FastDirectWriteBuffer, prepCodec PreparedPayloadCodec, plan PayloadWritePlan) error {
	defer func() {
		// notice: WrittenLen() must exec before flush, or it will be reset
		if ri := message.RPCInfo(); ri != nil {
			if ms := rpcinfo.AsMutableRPCStats(ri.Stats()); ms != nil {
				ms.SetSendSize(uint64(out.WrittenLen()))
			}
		}
	}()
	var err error
	var framedLenField []byte
	headerLen := out.WrittenLen()
	tp := message.RPCInfo().Config().TransportProtocol()

	// 1. malloc framed field if needed
	if tp&transport.Framed == transport.Framed {
		if framedLenField, err = out.Malloc(Size32); err != nil {
			return err
		}
		headerLen += Size32
	}

	// 2. encode payload
	if prepCodec != nil && plan.Kind != PayloadWritePlanNone {
		err = prepCodec.MarshalPrepared(ctx, message, out, fdw, plan)
	} else if pCodec != nil {
		err = pCodec.Marshal(ctx, message, out)
	} else {
		err = c.encodePayload(ctx, message, out)
	}
	if err != nil {
		return err
	}
	if remote.IsProxylessMessage(message) {
		message.SetPayloadLen(out.WrittenLen() - headerLen)
	}

	// 3. fill framed field if needed
	var payloadLen int
	if tp&transport.Framed == transport.Framed {
		if framedLenField == nil {
			return perrors.NewProtocolErrorWithMsg("no buffer allocated for the framed length field")
		}
		payloadLen = out.WrittenLen() - headerLen
		// FIXME: if the `out` buffer using copy to grow when the capacity is not enough, setting the pre-allocated `framedLenField` may not take effect.
		binary.BigEndian.PutUint32(framedLenField, uint32(payloadLen))
	} else if message.RPCInfo().Config().PayloadCodec() == serviceinfo.Protobuf {
		return perrors.NewProtocolErrorWithMsg("protobuf just support 'framed' trans proto")
	}
	if tp&transport.TTHeader == transport.TTHeader {
		payloadLen = out.WrittenLen() - Size32
	}
	err = checkPayloadSize(payloadLen, c.MaxSize)
	return err
}

// FastDirectWriteBuffer unifies all write-planning and zero-copy direct TX
// capabilities implemented by pooled ingress write buffers so EncodeMetaAndPayload
// performs a single interface assertion per RPC instead of narrowing interfaces
// repeatedly across the header and payload codecs.
type FastDirectWriteBuffer interface {
	remote.ByteBuffer
	remote.NocopyWrite
	remote.FastMarshalDirectWriter
	DirectFreeCap() int
	DirectBaselineCap() int
	SetExactWriteSize(n int)
	SetEstimatedWriteSize(n int)
}

// PayloadWritePlanKind identifies the fast payload encoding strategy selected
// during write-size planning.
type PayloadWritePlanKind uint8

const (
	PayloadWritePlanNone PayloadWritePlanKind = iota
	PayloadWritePlanThriftFastDirect
	PayloadWritePlanThriftFastExact
	PayloadWritePlanThriftFrugalExact
)

// PayloadWritePlan carries pre-planned payload sizing and metadata by value on
// the stack from PlanPayloadWrite to MarshalPrepared, avoiding buffer field
// stashing and duplicate message/codec type assertions.
type PayloadWritePlan struct {
	Size            int
	Exact           bool
	Kind            PayloadWritePlanKind
	MsgType         remote.MessageType
	SeqID           int32
	BeginLen        int
	ExactPayloadLen int
	FastHint        int
	MethodName      string
	FastCodec       thrift.FastCodec
	FastEntry       any
}

// PreparedPayloadCodec is an optional extension for PayloadCodec that computes
// a stack-passed PayloadWritePlan once and consumes it during payload marshal.
type PreparedPayloadCodec interface {
	PlanPayloadWrite(message remote.Message, out remote.ByteBuffer, fdw FastDirectWriteBuffer) PayloadWritePlan
	MarshalPrepared(ctx context.Context, message remote.Message, out remote.ByteBuffer, fdw FastDirectWriteBuffer, plan PayloadWritePlan) error
}

type writeSizePlanner interface {
	SetExactWriteSize(n int)
	SetEstimatedWriteSize(n int)
	SetPreparedPayloadSize(n int)
}

type preparedPayloadSizeClearer interface {
	SetPreparedPayloadSize(n int)
}

type payloadWriteSizePlanner interface {
	PlanPayloadWriteSize(message remote.Message, out remote.ByteBuffer) (size int, exact bool)
}

// EncodeMetaAndPayload encode meta and payload
func (c *defaultCodec) EncodeMetaAndPayload(ctx context.Context, message remote.Message, out remote.ByteBuffer, me remote.MetaEncoder) error {
	mePtr, ok := me.(*defaultCodec)
	return c.encodeMetaAndPayload(ctx, message, out, me, ok && mePtr == c)
}

func (c *defaultCodec) encodeMetaAndPayload(ctx context.Context, message remote.Message, out remote.ByteBuffer, me remote.MetaEncoder, meIsSelf bool) error {
	tp := message.RPCInfo().Config().TransportProtocol()
	if c.PayloadValidator != nil && tp&transport.TTHeader == transport.TTHeader {
		return c.encodeMetaAndPayloadWithPayloadValidator(ctx, message, out, me)
	}

	hasTTHeader := tp&transport.TTHeader == transport.TTHeader
	hasFramed := tp&transport.Framed == transport.Framed
	var (
		fdw           FastDirectWriteBuffer
		pCodec        remote.PayloadCodec
		prepCodec     PreparedPayloadCodec
		plan          PayloadWritePlan
		legacyHasPlan bool
	)
	if hasTTHeader || hasFramed {
		var hasFDW bool
		if fdw, hasFDW = out.(FastDirectWriteBuffer); hasFDW {
			var pErr error
			if pCodec, pErr = remote.GetPayloadCodec(message); pErr == nil {
				if meIsSelf {
					if pp, ok := pCodec.(PreparedPayloadCodec); ok {
						prepCodec = pp
						plan = pp.PlanPayloadWrite(message, out, fdw)
						if plan.Size > 0 {
							extra := plan.Size
							if hasTTHeader && hasFramed {
								extra += Size32
							}
							if plan.Exact {
								fdw.SetExactWriteSize(extra)
							} else {
								fdw.SetEstimatedWriteSize(extra)
							}
						}
					} else if pPlanner, ok := pCodec.(payloadWriteSizePlanner); ok {
						payloadSize, plannedExact := pPlanner.PlanPayloadWriteSize(message, out)
						legacyHasPlan = plannedExact || payloadSize > 0
						if payloadSize > 0 {
							extra := payloadSize
							if hasTTHeader && hasFramed {
								extra += Size32
							}
							if plannedExact {
								fdw.SetExactWriteSize(extra)
							} else {
								fdw.SetEstimatedWriteSize(extra)
							}
						}
					}
				} else if pPlanner, ok := pCodec.(payloadWriteSizePlanner); ok {
					payloadSize, plannedExact := pPlanner.PlanPayloadWriteSize(message, out)
					legacyHasPlan = plannedExact || payloadSize > 0
					if payloadSize > 0 {
						extra := payloadSize
						if hasTTHeader && hasFramed {
							extra += Size32
						}
						if plannedExact {
							fdw.SetExactWriteSize(extra)
						} else {
							fdw.SetEstimatedWriteSize(extra)
						}
					}
				}
			}
		}
	}

	var err error
	var totalLenField []byte
	// 1. encode header and return totalLenField if needed
	// totalLenField will be filled after payload encoded
	if hasTTHeader {
		if totalLenField, err = ttHeaderCodec.encode(ctx, message, out); err != nil {
			if legacyHasPlan {
				if cl, ok := out.(preparedPayloadSizeClearer); ok {
					cl.SetPreparedPayloadSize(-1)
				}
			}
			return err
		}
	}
	// 2. encode payload
	if meIsSelf && (prepCodec != nil || pCodec != nil) {
		err = c.encodePayloadWithCodec(ctx, message, out, pCodec, fdw, prepCodec, plan)
	} else {
		err = me.EncodePayload(ctx, message, out)
	}
	if legacyHasPlan {
		if cl, ok := out.(preparedPayloadSizeClearer); ok {
			cl.SetPreparedPayloadSize(-1)
		}
	}
	if err != nil {
		return err
	}
	// 3. fill totalLen field for header if needed
	if tp&transport.TTHeader == transport.TTHeader {
		if totalLenField == nil {
			return perrors.NewProtocolErrorWithMsg("no buffer allocated for the header length field")
		}
		// FIXME: if the `out` buffer using copy to grow when the capacity is not enough, setting the pre-allocated `totalLenField` may not take effect.
		payloadLen := out.WrittenLen() - Size32
		binary.BigEndian.PutUint32(totalLenField, uint32(payloadLen))
	}
	return nil
}

// Encode implements the remote.Codec interface, it does complete message encode include header and payload.
func (c *defaultCodec) Encode(ctx context.Context, message remote.Message, out remote.ByteBuffer) (err error) {
	if remote.IsProxylessMessage(message) {
		if call := remote.UnaryCallForMessage(ctx, message); call != nil {
			if err := c.PrepareUnaryWire(ctx, message, call); err != nil {
				return err
			}
		}
	}
	return c.encodeMetaAndPayload(ctx, message, out, c, true)
}

// DecodeMeta decode header
func (c *defaultCodec) DecodeMeta(ctx context.Context, message remote.Message, in remote.ByteBuffer) (err error) {
	var flagBuf []byte
	proxyless := remote.IsProxylessMessage(message)
	var call *remote.UnaryCall
	if proxyless {
		call = remote.UnaryCallForMessage(ctx, message)
	}
	// A fused RX+BEGIN transport already parsed the TTHeader key/value
	// section into a governed native block. Bind that block and advance to
	// the payload instead of decoding the wire header again.
	if proxyless {
		if fused, ok := in.(remote.FusedTTHeader); ok {
			if fb, ok := fused.FusedTTHeader(); ok {
				if err = fused.ConsumeVerifiedPrefix(); err != nil {
					return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("default codec read failed: %s", err.Error()))
				}
				// Next() (not Skip) keeps the read accounting identical to the
				// ordinary verified decode, which counts the header-info bytes.
				if _, err = in.Next(fb.HeaderInfoSize); err != nil {
					return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("ttheader read header info failed: %s", err.Error()))
				}
				if !remote.BindFusedRequestBlock(message, fb.Block, fb.HeaderInfoSize, fb.ShortKeys,
					fb.MetaMask, fb.MetaMaskExt, fb.MetaMaskValid, fb.MetaMaskExtValid,
					int(fb.IDLServiceEntry), fb.IDLServiceEntrySet) {
					return perrors.NewProtocolErrorWithMsg("fused ttheader block is invalid")
				}
				headerLen := TTHeaderMetaSize + fb.HeaderInfoSize
				param := ttheader.DecodeParam{
					Flags:      ttheader.HeaderFlags(fb.HeaderFlags),
					SeqID:      fb.SeqID,
					ProtocolID: ttheader.ProtocolID(fb.ProtocolID),
					HeaderLen:  headerLen,
					PayloadLen: fb.TotalLen + Size32 - headerLen,
				}
				ttHeaderCodec.apply(ctx, message, param)
				if call != nil {
					if !call.SetFusedBegin(fb.Status, fb.ChangedFields, fb.Result, fb.MethodChanged) {
						return perrors.NewProtocolErrorWithMsg("fused ttheader result is missing")
					}
				}
				if flagBuf, err = in.Peek(2 * Size32); err != nil {
					return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("ttheader read payload first 8 byte failed: %s", err.Error()))
				}
				if c.PayloadValidator != nil {
					if pErr := payloadChecksumValidate(ctx, c.PayloadValidator, in, message); pErr != nil {
						return pErr
					}
				}
				// A Thrift frame nested inside TTHeader has two independent lengths.
				if message.RPCRole() == remote.Client && isThriftFramedBinary(flagBuf) && !isThriftBinary(flagBuf) {
					n := binary.BigEndian.Uint32(flagBuf)
					if n == 0 || int(n) != message.PayloadLen()-Size32 {
						return remote.NewTransErrorWithMsg(remote.ProtocolError, "inconsistent TTHeader and Thrift frame lengths")
					}
				}
				replaceProtocol := call != nil && message.RPCRole() == remote.Client && call.DeclaredProtocol != 0
				if err = checkPayload(flagBuf, message, in, true, c.MaxSize, replaceProtocol); err != nil {
					return err
				}
				if call != nil {
					framed := isThriftFramedBinary(flagBuf) || isProtobufKitex(flagBuf)
					if message.RPCRole() == remote.Server {
						call.RequestWire.Framed = framed
					} else {
						call.ResponseWire.Framed = framed
					}
				}
				return nil
			}
		}
		if v, ok := in.(remote.VerifiedTTHeader); ok {
			if infoSize, flags, seqID, totalLen, verified := v.VerifiedTTHeader(); verified {
				if err = v.ConsumeVerifiedPrefix(); err != nil {
					return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("default codec read failed: %s", err.Error()))
				}
				if err = ttHeaderCodec.decodeVerified(ctx, message, in, uint32(totalLen), ttheader.HeaderFlags(flags), seqID, uint32(infoSize)); err != nil {
					return err
				}
				if flagBuf, err = in.Peek(2 * Size32); err != nil {
					return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("ttheader read payload first 8 byte failed: %s", err.Error()))
				}
				if c.PayloadValidator != nil {
					if pErr := payloadChecksumValidate(ctx, c.PayloadValidator, in, message); pErr != nil {
						return pErr
					}
				}
				// A Thrift frame nested inside TTHeader has two independent lengths.
				if message.RPCRole() == remote.Client && isThriftFramedBinary(flagBuf) && !isThriftBinary(flagBuf) {
					n := binary.BigEndian.Uint32(flagBuf)
					if n == 0 || int(n) != message.PayloadLen()-Size32 {
						return remote.NewTransErrorWithMsg(remote.ProtocolError, "inconsistent TTHeader and Thrift frame lengths")
					}
				}
				replaceProtocol := call != nil && message.RPCRole() == remote.Client && call.DeclaredProtocol != 0
				if err = checkPayload(flagBuf, message, in, true, c.MaxSize, replaceProtocol); err != nil {
					return err
				}
				if call != nil {
					framed := isThriftFramedBinary(flagBuf) || isProtobufKitex(flagBuf)
					if message.RPCRole() == remote.Server {
						call.RequestWire.Framed = framed
					} else {
						call.ResponseWire.Framed = framed
					}
				}
				return nil
			}
		}
	}
	if flagBuf, err = in.Peek(2 * Size32); err != nil {
		return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("default codec read failed: %s", err.Error()))
	}

	isTTHeader := IsTTHeader(flagBuf)
	headerDecoded := false
	// 1. decode header
	if isTTHeader {
		headerDecoded = true
		// TTHeader
		if err = ttHeaderCodec.decode(ctx, message, in); err != nil {
			return err
		}
		// Stream-backed buffers would otherwise wait for the next frame
		// even though this TTHeader response is already complete.
		if proxyless && message.RPCRole() == remote.Client && message.PayloadLen() < 2*Size32 {
			return perrors.NewProtocolErrorWithMsg("TTHeader response too short to identify its payload")
		}
		if flagBuf, err = in.Peek(2 * Size32); err != nil {
			return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("ttheader read payload first 8 byte failed: %s", err.Error()))
		}
		if c.PayloadValidator != nil {
			if pErr := payloadChecksumValidate(ctx, c.PayloadValidator, in, message); pErr != nil {
				return pErr
			}
		}
	} else if isMeshHeader(flagBuf) {
		headerDecoded = true
		message.Tags()[remote.MeshHeader] = true
		// MeshHeader
		if err = meshHeaderCodec.decode(ctx, message, in); err != nil {
			return err
		}
		if flagBuf, err = in.Peek(2 * Size32); err != nil {
			return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("meshHeader read payload first 8 byte failed: %s", err.Error()))
		}
	}
	if headerDecoded && message.RPCRole() == remote.Client && !proxyless {
		fillBasicInfoOfTTHeader(message)
	}
	// A Thrift frame nested inside TTHeader has two independent lengths.
	// Do not read past the outer response, wait for another frame, or
	// publish metadata from a partially consumed response.
	if proxyless && isTTHeader && message.RPCRole() == remote.Client && isThriftFramedBinary(flagBuf) && !isThriftBinary(flagBuf) {
		n := binary.BigEndian.Uint32(flagBuf)
		if n == 0 || int(n) != message.PayloadLen()-Size32 {
			return remote.NewTransErrorWithMsg(remote.ProtocolError, "inconsistent TTHeader and Thrift frame lengths")
		}
	}
	replaceProtocol := call != nil && message.RPCRole() == remote.Client && call.DeclaredProtocol != 0
	if err = checkPayload(flagBuf, message, in, isTTHeader, c.MaxSize, replaceProtocol); err != nil {
		return err
	}
	if call != nil {
		framed := isThriftFramedBinary(flagBuf) || isProtobufKitex(flagBuf)
		if message.RPCRole() == remote.Server {
			call.RequestWire.Framed = framed
		} else {
			if !isTTHeader {
				// A bare reply echoes the request sequence and flags. Payload
				// decoding still validates the sequence carried by Thrift.
				call.ResponseWire.SeqID = call.RequestWire.SeqID
				call.ResponseWire.Flags = call.RequestWire.Flags
				call.ResponseWire.ProtocolID = uint16(getProtocolID(message.RPCInfo().Config().PayloadCodec()))
			}
			call.ResponseWire.Framed = framed
		}
	}
	return nil
}

// PeekUnaryRequestHeader peeks the leading binary Thrift CALL header without
// advancing in so a pre-decode ingress lifecycle can inspect/rewrite the raw
// request before DecodePayload unmarshals it.
func (c *defaultCodec) PeekUnaryRequestHeader(ctx context.Context, message remote.Message, in remote.ByteBuffer) (bool, error) {
	if message == nil || message.RPCRole() != remote.Server {
		return false, nil
	}
	ri := message.RPCInfo()
	if ri == nil || ri.Config() == nil ||
		ri.Config().PayloadCodec() != serviceinfo.Thrift ||
		ri.Config().TransportProtocol()&transport.TTHeader == 0 {
		return false, nil
	}
	payloadLen := message.PayloadLen()
	if payloadLen < 12 {
		return false, nil
	}
	prefix, err := in.Peek(2 * Size32)
	if err != nil {
		return false, nil
	}
	header := binary.BigEndian.Uint32(prefix)
	msgType := thrift.TMessageType(header & 0x0000ffff)
	if header&MagicMask != ThriftV1Magic || msgType != thrift.CALL {
		return false, nil
	}
	nameLen := int(int32(binary.BigEndian.Uint32(prefix[Size32:])))
	if nameLen <= 0 || nameLen > payloadLen-12 {
		return false, nil
	}
	env, err := in.Peek(12 + nameLen)
	if err != nil {
		return false, nil
	}
	seqID := int32(binary.BigEndian.Uint32(env[8+nameLen:]))
	if err := UpdateMsgType(uint32(msgType), message); err != nil {
		return false, err
	}
	if err := SetOrCheckSeqID(seqID, message); err != nil {
		return false, err
	}
	if _, err := SetOrCheckMethodNameBytes(ctx, env[8:8+nameLen], message); err != nil {
		return false, err
	}
	if call := remote.UnaryCallForMessage(ctx, message); call != nil {
		call.RequestWire.MessageType = uint32(message.MessageType())
		call.RequestHeaderPeeked = true
	}
	return true, nil
}

// DecodePayload decode payload
func (c *defaultCodec) DecodePayload(ctx context.Context, message remote.Message, in remote.ByteBuffer) error {
	proxyless := remote.IsProxylessMessage(message)
	var bodyReplaced bool
	if proxyless {
		if call := remote.UnaryCallForMessage(ctx, message); call != nil {
			bodyReplaced = call.RequestBodyReplaced
			tp := message.RPCInfo().Config().TransportProtocol()
			if message.RPCRole() == remote.Client && call.DeclaredProtocol != 0 {
				// The adapter may have changed the effective egress protocol (for
				// example TTHeader drained to PurePayload). The lifecycle gate
				// still applies to the protocol the client declared.
				tp = call.DeclaredProtocol
			}
			if err := remote.CheckUnaryLifecycleRoleProtocol(message.RPCInfo(), tp, message.RPCRole()); err != nil {
				return err
			}
			defer func() {
				if message.RPCRole() == remote.Client {
					call.ResponseWire.MessageType = uint32(message.MessageType())
				} else {
					call.RequestWire.MessageType = uint32(message.MessageType())
				}
			}()
		}
	}
	defer func() {
		if ri := message.RPCInfo(); ri != nil {
			if st := ri.Stats(); st != nil {
				if !bodyReplaced || st.RecvSize() == 0 {
					if ms := rpcinfo.AsMutableRPCStats(st); ms != nil {
						ms.SetRecvSize(uint64(in.ReadLen()))
					}
				}
			}
		}
	}()

	hasRead := in.ReadLen()
	pCodec, err := remote.GetPayloadCodec(message)
	if err != nil {
		return err
	}
	err = pCodec.Unmarshal(ctx, message, in)
	if proxyless && message.RPCRole() == remote.Client &&
		(err == nil || remote.IsThriftApplicationException(message, err)) && ctx.Err() == nil {
		fillBasicInfoOfTTHeader(message)
	}
	if err != nil {
		return err
	}
	if message.PayloadLen() == 0 {
		// if protocol is PurePayload, should set payload length after decoded
		message.SetPayloadLen(in.ReadLen() - hasRead)
	}
	return nil
}

// Decode implements the remote.Codec interface, it does complete message decode include header and payload.
func (c *defaultCodec) Decode(ctx context.Context, message remote.Message, in remote.ByteBuffer) (err error) {
	// 1. decode meta
	if err = c.DecodeMeta(ctx, message, in); err != nil {
		return err
	}

	// 2. decode payload
	return c.DecodePayload(ctx, message, in)
}

func (c *defaultCodec) Name() string {
	return "default"
}

// HasPayloadValidator reports whether outbound/inbound payload checksum
// generation or validation is configured on this codec.
func (c *defaultCodec) HasPayloadValidator() bool {
	return c != nil && c.PayloadValidator != nil
}

// MaxPayloadSize reports the configured payload size limit in bytes (0 means unlimited).
func (c *defaultCodec) MaxPayloadSize() int {
	if c == nil {
		return 0
	}
	return c.MaxSize
}

// encodeMetaAndPayloadWithPayloadValidator encodes payload and meta with checksum of the payload.
func (c *defaultCodec) encodeMetaAndPayloadWithPayloadValidator(ctx context.Context, message remote.Message, out remote.ByteBuffer, me remote.MetaEncoder) (err error) {
	writer := netpoll.NewLinkBuffer()
	payloadOut := netpolltrans.NewWriterByteBuffer(writer)
	defer func() {
		payloadOut.Release(err)
	}()

	// 1. encode payload and calculate value via payload validator
	if err = me.EncodePayload(ctx, message, payloadOut); err != nil {
		return err
	}
	// get the payload from buffer
	// use copy api here because the payload will be used as an argument of Generate function in validator
	payload, err := getWrittenBytes(writer)
	if err != nil {
		return err
	}
	if c.PayloadValidator != nil {
		if err = payloadChecksumGenerate(ctx, c.PayloadValidator, payload, message); err != nil {
			return err
		}
	}
	// set payload length before encode TTHeader
	message.SetPayloadLen(len(payload))
	if _, isNocopy := out.(remote.NocopyWrite); !isNocopy && len(payload) > 0 {
		if planner, ok := out.(writeSizePlanner); ok {
			planner.SetExactWriteSize(len(payload))
		}
	}

	// 2. encode header and return totalLenField if needed
	totalLenField, err := ttHeaderCodec.encode(ctx, message, out)
	if err != nil {
		return err
	}

	// 3. write payload to the buffer after TTHeader
	if ncWriter, ok := out.(remote.NocopyWrite); ok {
		err = ncWriter.WriteDirect(payload, 0)
	} else {
		_, err = out.WriteBinary(payload)
	}

	// 4. fill totalLen field for header if needed
	// FIXME: if the `out` buffer using copy to grow when the capacity is not enough, setting the pre-allocated `totalLenField` may not take effect.
	if totalLenField == nil {
		return perrors.NewProtocolErrorWithMsg("no buffer allocated for the header length field")
	}
	payloadLen := out.WrittenLen() - Size32
	binary.BigEndian.PutUint32(totalLenField, uint32(payloadLen))
	return err
}

// Select to use thrift or protobuf according to the protocol.
func (c *defaultCodec) encodePayload(ctx context.Context, message remote.Message, out remote.ByteBuffer) error {
	pCodec, err := remote.GetPayloadCodec(message)
	if err != nil {
		return err
	}
	return pCodec.Marshal(ctx, message, out)
}

/**
 * +------------------------------------------------------------+
 * |                  4Byte                 |       2Byte       |
 * +------------------------------------------------------------+
 * |   			     Length			    	|   HEADER MAGIC    |
 * +------------------------------------------------------------+
 */
func IsTTHeader(flagBuf []byte) bool {
	return binary.BigEndian.Uint32(flagBuf[Size32:])&MagicMask == ttheader.TTHeaderMagic
}

/**
 * +----------------------------------------+
 * |       2Byte        |       2Byte       |
 * +----------------------------------------+
 * |    HEADER MAGIC    |   HEADER SIZE     |
 * +----------------------------------------+
 */
func isMeshHeader(flagBuf []byte) bool {
	return binary.BigEndian.Uint32(flagBuf[:Size32])&MagicMask == ttheader.MeshHeaderMagic
}

/**
 * Kitex protobuf has framed field
 * +------------------------------------------------------------+
 * |                  4Byte                 |       2Byte       |
 * +------------------------------------------------------------+
 * |   			     Length			    	|   HEADER MAGIC    |
 * +------------------------------------------------------------+
 */
func isProtobufKitex(flagBuf []byte) bool {
	return binary.BigEndian.Uint32(flagBuf[Size32:])&MagicMask == ProtobufV1Magic
}

/**
 * +-------------------+
 * |       2Byte       |
 * +-------------------+
 * |   HEADER MAGIC    |
 * +-------------------
 */
func isThriftBinary(flagBuf []byte) bool {
	return binary.BigEndian.Uint32(flagBuf[:Size32])&MagicMask == ThriftV1Magic
}

/**
 * +------------------------------------------------------------+
 * |                  4Byte                 |       2Byte       |
 * +------------------------------------------------------------+
 * |   			     Length			    	|   HEADER MAGIC    |
 * +------------------------------------------------------------+
 */
func isThriftFramedBinary(flagBuf []byte) bool {
	return binary.BigEndian.Uint32(flagBuf[Size32:])&MagicMask == ThriftV1Magic
}

func checkPayload(flagBuf []byte, message remote.Message, in remote.ByteBuffer, isTTHeader bool, maxPayloadSize int, replaceProtocol bool) error {
	var transProto transport.Protocol
	var codecType serviceinfo.PayloadCodec
	if isThriftBinary(flagBuf) {
		codecType = serviceinfo.Thrift
		if isTTHeader {
			transProto = transport.TTHeader
		} else {
			transProto = transport.PurePayload
		}
	} else if isThriftFramedBinary(flagBuf) {
		codecType = serviceinfo.Thrift
		if isTTHeader {
			transProto = transport.TTHeaderFramed
		} else {
			transProto = transport.Framed
		}
		payloadLen := binary.BigEndian.Uint32(flagBuf[:Size32])
		message.SetPayloadLen(int(payloadLen))
		if err := in.Skip(Size32); err != nil {
			return err
		}
	} else if isProtobufKitex(flagBuf) {
		codecType = serviceinfo.Protobuf
		if isTTHeader {
			transProto = transport.TTHeaderFramed
		} else {
			transProto = transport.Framed
		}
		payloadLen := binary.BigEndian.Uint32(flagBuf[:Size32])
		message.SetPayloadLen(int(payloadLen))
		if err := in.Skip(Size32); err != nil {
			return err
		}
	} else {
		first4Bytes := binary.BigEndian.Uint32(flagBuf[:Size32])
		second4Bytes := binary.BigEndian.Uint32(flagBuf[Size32:])
		// 0xfff4fffd is the interrupt message of telnet
		err := perrors.NewProtocolErrorWithMsg(fmt.Sprintf("invalid payload (first4Bytes=%#x, second4Bytes=%#x)", first4Bytes, second4Bytes))
		return err
	}
	if err := checkPayloadSize(message.PayloadLen(), maxPayloadSize); err != nil {
		return err
	}
	cfg := rpcinfo.AsMutableRPCConfig(message.RPCInfo().Config())
	if cfg != nil {
		// Non-zero protocol bits are additive. Replace the request bits only
		// after the reply's magic, framing and payload size are valid.
		// Ordinary Thrift clients (including SHMIPC) also need the actual
		// reply framing. Preserve protocol bits owned by other transports.
		if !replaceProtocol && remote.IsProxylessMessage(message) && codecType == serviceinfo.Thrift &&
			message.RPCRole() == remote.Client && message.MessageType() == remote.Reply {
			replaceProtocol = message.RPCInfo().Config().TransportProtocol()&^transport.TTHeaderFramed == 0
		}
		if replaceProtocol {
			_ = cfg.SetTransportProtocol(transport.PurePayload)
		}
		cfg.SetTransportProtocol(transProto)
		cfg.SetPayloadCodec(codecType)
	}
	return nil
}

func checkPayloadSize(payloadLen, maxSize int) error {
	if maxSize > 0 && payloadLen > 0 && payloadLen > maxSize {
		return perrors.NewProtocolErrorWithType(
			perrors.InvalidData,
			fmt.Sprintf("invalid data: payload size(%d) larger than the limit(%d)", payloadLen, maxSize),
		)
	}
	return nil
}

// getWrittenBytes gets all written bytes from linkbuffer.
func getWrittenBytes(lb *netpoll.LinkBuffer) (buf []byte, err error) {
	if err = lb.Flush(); err != nil {
		return nil, err
	}
	return lb.Bytes(), nil
}
