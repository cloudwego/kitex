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
	"fmt"
	"strings"

	"github.com/cloudwego/gopkg/protocol/ttheader"

	"github.com/cloudwego/kitex/pkg/klog"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec/perrors"
	"github.com/cloudwego/kitex/pkg/remote/transmeta"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/pkg/utils"
)

// Header keys
const (
	// Header Magics
	TTHeaderMagic            = ttheader.TTHeaderMagic
	MeshHeaderMagic   uint32 = 0xFFAF0000
	MeshHeaderLenMask uint32 = 0x0000FFFF

	// HeaderMask         = 0xFFFF0000
	FlagsMask     = ttheader.FlagsMask
	MethodMask    = ttheader.MethodMask
	MaxFrameSize  = ttheader.MaxFrameSize
	MaxHeaderSize = ttheader.MaxHeaderSize
)

type HeaderFlags = ttheader.HeaderFlags

const (
	HeaderFlagsKey              string = "HeaderFlags"
	HeaderFlagSupportOutOfOrder        = ttheader.HeaderFlagSupportOutOfOrder
	HeaderFlagDuplexReverse            = ttheader.HeaderFlagDuplexReverse
	HeaderFlagSASL                     = ttheader.HeaderFlagSASL
)

const (
	TTHeaderMetaSize = ttheader.TTHeaderMetaSize
)

type ProtocolID = ttheader.ProtocolID

const (
	ProtocolIDThriftBinary    = ttheader.ProtocolIDThriftBinary
	ProtocolIDThriftCompact   = ttheader.ProtocolIDThriftCompact
	ProtocolIDThriftCompactV2 = ttheader.ProtocolIDThriftCompactV2
	ProtocolIDKitexProtobuf   = ttheader.ProtocolIDKitexProtobuf
	ProtocolIDDefault         = ttheader.ProtocolIDDefault
)

type InfoIDType = ttheader.InfoIDType

const (
	InfoIDPadding     = ttheader.InfoIDPadding
	InfoIDKeyValue    = ttheader.InfoIDKeyValue
	InfoIDIntKeyValue = ttheader.InfoIDIntKeyValue
	InfoIDACLToken    = ttheader.InfoIDACLToken
)

type ttHeader struct{}

func (t ttHeader) encode(ctx context.Context, message remote.Message, out remote.ByteBuffer) (totalLenField []byte, err error) {
	headers := remote.Headers(message)
	if totalLenField, err = headers.EncodeTTHeader(ctx, ttheader.EncodeParam{
		Flags:      getFlags(message),
		SeqID:      message.RPCInfo().Invocation().SeqID(),
		ProtocolID: getProtocolID(message.RPCInfo().Config().PayloadCodec()),
	}, out); err != nil {
		return nil, perrors.NewProtocolError(err)
	}
	return totalLenField, nil
}

func (t ttHeader) decode(ctx context.Context, message remote.Message, in remote.ByteBuffer) (err error) {
	param, err := remote.Headers(message).DecodeTTHeader(ctx, in)
	if err != nil {
		return perrors.NewProtocolError(err)
	}
	t.apply(ctx, message, param)
	return nil
}

// decodeVerified decodes the header-info section after the transport has
// consumed and validated the fixed 14 B TTHeader prefix.
func (t ttHeader) decodeVerified(ctx context.Context, message remote.Message, in remote.ByteBuffer, totalLen uint32, flags ttheader.HeaderFlags, seqID int32, headerInfoSize uint32) (err error) {
	param, err := remote.Headers(message).DecodeTTHeaderInfo(ctx, in, totalLen, flags, seqID, headerInfoSize)
	if err != nil {
		return perrors.NewProtocolError(err)
	}
	t.apply(ctx, message, param)
	return nil
}

func (t ttHeader) apply(ctx context.Context, message remote.Message, param ttheader.DecodeParam) {
	if remote.IsProxylessMessage(message) {
		if call := remote.UnaryCallFromContext(ctx); call != nil {
			wire := remote.UnaryWire{SeqID: param.SeqID, ProtocolID: uint16(param.ProtocolID), Flags: uint16(param.Flags)}
			if message.RPCRole() == remote.Server {
				call.RequestWire = wire
			} else {
				call.ResponseWire = wire
			}
		}
	}
	setFlags(param.Flags, message)
	if err := SetOrCheckSeqID(param.SeqID, message); err != nil {
		klog.Warnf("the seqID in TTHeader check failed, error=%s", err.Error())
		// some framework doesn't write correct seqID in TTheader, to ignore err only check it in payload
		// print log to push the downstream framework to refine it.
	}
	if message.RPCRole() == remote.Server {
		fillBasicInfoOfTTHeader(message)
	}
	message.SetPayloadLen(param.PayloadLen)
}

func readStrKVInfo(idx *int, buf []byte, info map[string]string) (has bool, err error) {
	return readStrKVInfoSink(idx, buf, func(key, val string) { info[key] = val })
}

func readStrKVInfoSink(idx *int, buf []byte, set func(string, string)) (has bool, err error) {
	kvSize, err := Bytes2Uint16(buf, *idx)
	*idx += 2
	if err != nil {
		return false, fmt.Errorf("error reading str kv info size: %s", err.Error())
	}
	if kvSize <= 0 {
		return false, nil
	}
	for i := uint16(0); i < kvSize; i++ {
		key, n, err := ReadString2BLen(buf, *idx)
		*idx += n
		if err != nil {
			return false, fmt.Errorf("error reading str kv info: %s", err.Error())
		}
		val, n, err := ReadString2BLen(buf, *idx)
		*idx += n
		if err != nil {
			return false, fmt.Errorf("error reading str kv info: %s", err.Error())
		}
		set(key, val)
	}
	return true, nil
}

func getFlags(message remote.Message) ttheader.HeaderFlags {
	var headerFlags ttheader.HeaderFlags
	if message.Tags() != nil && message.Tags()[HeaderFlagsKey] != nil {
		if hfs, ok := message.Tags()[HeaderFlagsKey].(ttheader.HeaderFlags); ok {
			headerFlags = hfs
		} else {
			klog.Warnf("KITEX: the type of headerFlags is invalid, %T", message.Tags()[HeaderFlagsKey])
		}
	}
	return headerFlags
}

func setFlags(flags ttheader.HeaderFlags, message remote.Message) {
	if message.MessageType() == remote.Call {
		message.Tags()[HeaderFlagsKey] = flags
	}
}

// protoID just for ttheader
func getProtocolID(ct serviceinfo.PayloadCodec) ProtocolID {
	switch ct {
	case serviceinfo.Protobuf:
		// ProtocolIDKitexProtobuf is 0x03 at old version(<=v1.9.1) , but it conflicts with ThriftCompactV2.
		// Change the ProtocolIDKitexProtobuf to 0x04 from v1.9.2. But notice! that it is an incompatible change of protocol.
		// For keeping compatible, Kitex use ProtocolIDDefault send ttheader+KitexProtobuf request to ignore the old version
		// check failed if use 0x04. It doesn't make sense, but it won't affect the correctness of RPC call because the actual
		// protocol check at checkPayload func which check payload with HEADER MAGIC bytes of payload.
		return ttheader.ProtocolIDDefault
	}
	return ttheader.ProtocolIDDefault
}

/**
 * +-------------2Byte-------------|-------------2Byte--------------+
 * +----------------------------------------------------------------+
 * |       HEADER MAGIC            |      HEADER SIZE               |
 * +----------------------------------------------------------------+
 * |       HEADER MAP SIZE         |    HEADER MAP...               |
 * +----------------------------------------------------------------+
 * |                                                                |
 * |                            PAYLOAD                             |
 * |                                                                |
 * +----------------------------------------------------------------+
 */
type meshHeader struct{}

//lint:ignore U1000 until encode is used
func (m meshHeader) encode(ctx context.Context, message remote.Message, payloadBuf, out remote.ByteBuffer) error {
	// do nothing, kitex just support decode meshHeader, encode protocol depend on the payload
	return nil
}

func (m meshHeader) decode(ctx context.Context, message remote.Message, in remote.ByteBuffer) error {
	headerMeta, err := in.Next(Size32)
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("meshHeader read header meta failed, %s", err.Error()))
	}
	if !isMeshHeader(headerMeta) {
		return perrors.NewProtocolErrorWithMsg("not MeshHeader protocol")
	}
	headerLen := Bytes2Uint16NoCheck(headerMeta[Size16:])
	var headerInfo []byte
	if headerInfo, err = in.Next(int(headerLen)); err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("meshHeader read header buf failed, %s", err.Error()))
	}
	if err = decodeMeshHeaderStrings(message, headerInfo); err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("meshHeader read kv info failed, %s", err.Error()))
	}
	if message.RPCRole() == remote.Server {
		fillBasicInfoOfTTHeader(message)
	}
	return nil
}

// Servers use the caller identity for decode diagnostics. Clients must only
// commit the returned address after the response payload has been validated.
func fillBasicInfoOfTTHeader(msg remote.Message) {
	headers := remote.Headers(msg)
	shared := headers.SharedFields()
	if msg.RPCRole() == remote.Server {
		fi := rpcinfo.AsMutableEndpointInfo(msg.RPCInfo().From())
		if fi != nil {
			if v, ok := headers.StringValueBorrowed(transmeta.HeaderTransRemoteAddr); ok && v != "" {
				// Keep the transport's cached address (ingressio.cachedAddr)
				// when the TTHeader rip matches it; replacing it with a plain
				// NetAddr would lose the IPString() fast path in the tracer.
				current := msg.RPCInfo().From().Address()
				if current == nil || current.Network() != "tcp" || current.String() != v {
					if shared {
						v = strings.Clone(v)
					}
					fi.SetAddress(utils.NewNetAddr("tcp", v))
				}
			}
			// Borrowed reads: RPCInfo retains these three short fields, so
			// clone just the field itself. The owning accessors would
			// materialize the whole 3.5 KiB wire header section
			// (sharedFields.wireSpan) for ~60 B of values.
			if v, ok := headers.IntValueBorrowed(transmeta.FromService); ok && v != "" {
				if shared {
					v = strings.Clone(v)
				}
				fi.SetServiceName(v)
			}
			if v, ok := headers.IntValueBorrowed(transmeta.FromMethod); ok && v != "" {
				if shared {
					v = strings.Clone(v)
				}
				fi.SetMethod(v)
			}
		}
		if ink, ok := msg.RPCInfo().Invocation().(rpcinfo.InvocationSetter); ok {
			if svcName, ok := headers.StringValueBorrowed(transmeta.HeaderIDLServiceName); ok {
				if shared {
					svcName = strings.Clone(svcName)
				}
				ink.SetServiceName(svcName)
			}
		}
	} else {
		ti := remoteinfo.AsRemoteInfo(msg.RPCInfo().To())
		if ti != nil {
			if v, ok := headers.StringValueBorrowed(transmeta.HeaderTransRemoteAddr); ok && v != "" {
				if shared {
					v = strings.Clone(v)
				}
				ti.SetRemoteAddr(utils.NewNetAddr("tcp", v))
			}
		}
	}
}
