package codec

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/cloudwego/gopkg/protocol/thrift"
	"github.com/cloudwego/gopkg/protocol/ttheader"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

type testPreDecodePayloadCodec struct {
	remote.PayloadCodec
	unmarshalFn func(context.Context, remote.Message, remote.ByteBuffer) error
}

func (c testPreDecodePayloadCodec) Name() string { return "thrift" }
func (c testPreDecodePayloadCodec) Unmarshal(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
	return c.unmarshalFn(ctx, msg, in)
}

func makeTTHeaderFramedThriftReq(t *testing.T, msgType thrift.TMessageType, method string, seqID int32, body []byte) []byte {
	t.Helper()
	var msgBuf [256]byte
	off := thrift.Binary.WriteMessageBegin(msgBuf[:], method, msgType, seqID)
	thriftBody := append(append([]byte(nil), msgBuf[:off]...), body...)
	framed := binary.BigEndian.AppendUint32(nil, uint32(len(thriftBody)))
	framed = append(framed, thriftBody...)

	out := remote.NewReaderWriterBuffer(len(framed) + 128)
	param := ttheader.EncodeParam{SeqID: seqID}
	if _, err := ttheader.Encode(context.Background(), param, out); err != nil {
		t.Fatal(err)
	}
	if _, err := out.WriteBinary(framed); err != nil {
		t.Fatal(err)
	}
	if err := out.Flush(); err != nil {
		t.Fatal(err)
	}
	raw, err := out.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(raw[:4], uint32(len(raw)-4))
	return append([]byte(nil), raw...)
}

func TestPeekUnaryRequestHeaderAndFallback(t *testing.T) {
	methods := map[string]serviceinfo.MethodInfo{
		"Mock": serviceinfo.NewMethodInfo(nil, func() any { return new(int32) }, nil, false),
	}
	svc := &serviceinfo.ServiceInfo{
		ServiceName:  "MockSvc",
		PayloadCodec: serviceinfo.Thrift,
		Methods:      methods,
	}
	ctx := remote.WithServiceSearcher(context.Background(), fixedServiceSearcher{svc: svc})
	dc := NewDefaultCodec().(*defaultCodec)

	newMsg := func(tp transport.Protocol, wire []byte) (remote.Message, *remote.UnaryCall, remote.ByteBuffer) {
		ink := rpcinfo.NewServerInvocation()
		cfg := rpcinfo.NewRPCConfig()
		cfg.(rpcinfo.MutableRPCConfig).SetPayloadCodec(serviceinfo.Thrift)
		_ = cfg.(rpcinfo.MutableRPCConfig).SetTransportProtocol(tp)
		ri := rpcinfo.NewRPCInfo(nil, rpcinfo.NewEndpointInfo("", "", nil, nil), ink, cfg, rpcinfo.NewRPCStats())
		msg := remote.NewMessage(nil, ri, remote.Call, remote.Server)
		call := &remote.UnaryCall{Request: msg}
		remote.SetMessageUnaryCall(msg, call)
		buf := remote.NewReaderWriterBuffer(len(wire))
		_, _ = buf.WriteBinary(wire)
		_ = buf.Flush()
		return msg, call, buf
	}

	// Empty struct body = STOP byte 0x00.
	wire := makeTTHeaderFramedThriftReq(t, thrift.CALL, "Mock", 77, []byte{0x00})
	msg, call, buf := newMsg(transport.TTHeaderFramed, wire)
	if err := dc.DecodeMeta(ctx, msg, buf); err != nil {
		t.Fatal(err)
	}
	readBefore := buf.ReadLen()
	readableBefore := buf.ReadableLen()
	ok, err := dc.PeekUnaryRequestHeader(ctx, msg, buf)
	if err != nil || !ok {
		t.Fatalf("PeekUnaryRequestHeader ok=%v err=%v", ok, err)
	}
	if buf.ReadLen() != readBefore || buf.ReadableLen() != readableBefore {
		t.Fatalf("PeekUnaryRequestHeader mutated buffer position: read %d->%d readable %d->%d",
			readBefore, buf.ReadLen(), readableBefore, buf.ReadableLen())
	}
	inv := msg.RPCInfo().Invocation()
	if !call.RequestHeaderPeeked || inv.MethodName() != "Mock" || inv.SeqID() != 77 || inv.MethodInfo() == nil || call.RequestWire.MessageType != uint32(remote.Call) {
		t.Fatalf("unexpected peeked invocation: peeked=%v method=%q seq=%d mi=%v wt=%d",
			call.RequestHeaderPeeked, inv.MethodName(), inv.SeqID(), inv.MethodInfo(), call.RequestWire.MessageType)
	}

	// Oneway must decline pre-decode peek so it follows normal path.
	onewayWire := makeTTHeaderFramedThriftReq(t, thrift.ONEWAY, "Mock", 78, []byte{0x00})
	owMsg, owCall, owBuf := newMsg(transport.TTHeaderFramed, onewayWire)
	if err := dc.DecodeMeta(ctx, owMsg, owBuf); err != nil {
		t.Fatal(err)
	}
	if ok, err := dc.PeekUnaryRequestHeader(ctx, owMsg, owBuf); ok || err != nil || owCall.RequestHeaderPeeked {
		t.Fatalf("expected Oneway peek=(false,nil,peeked=false), got (%v,%v,%v)", ok, err, owCall.RequestHeaderPeeked)
	}

	// Bare Framed (without TTHeader) must also decline pre-decode peek.
	framedBody := wire[len(wire)-(4+12+4+1):]
	rawMsg, rawCall, rawBuf := newMsg(transport.Framed, framedBody)
	if err := dc.DecodeMeta(ctx, rawMsg, rawBuf); err != nil {
		t.Fatal(err)
	}
	if ok, err := dc.PeekUnaryRequestHeader(ctx, rawMsg, rawBuf); ok || err != nil || rawCall.RequestHeaderPeeked {
		t.Fatalf("expected bare Framed peek=(false,nil,peeked=false), got (%v,%v,%v)", ok, err, rawCall.RequestHeaderPeeked)
	}
}

func TestDecodePayloadPreservesPreDecodeRecvSize(t *testing.T) {
	dc := NewDefaultCodec().(*defaultCodec)
	newCallMsg := func(preSetSize uint64) (remote.Message, remote.ByteBuffer) {
		cfg := rpcinfo.NewRPCConfig()
		cfg.(rpcinfo.MutableRPCConfig).SetPayloadCodec(serviceinfo.Thrift)
		_ = cfg.(rpcinfo.MutableRPCConfig).SetTransportProtocol(transport.TTHeaderFramed)
		ri := rpcinfo.NewRPCInfo(nil, rpcinfo.NewEndpointInfo("", "", nil, nil), rpcinfo.NewServerInvocation(), cfg, rpcinfo.NewRPCStats())
		if preSetSize > 0 {
			rpcinfo.AsMutableRPCStats(ri.Stats()).SetRecvSize(preSetSize)
		}
		msg := remote.NewMessage(nil, ri, remote.Call, remote.Server)
		remote.MarkProxylessMessage(msg)
		call := &remote.UnaryCall{Request: msg, RequestBodyReplaced: true}
		remote.SetMessageUnaryCall(msg, call)
		msg.SetPayloadCodec(testPreDecodePayloadCodec{
			unmarshalFn: func(_ context.Context, _ remote.Message, in remote.ByteBuffer) error {
				_, err := in.Next(8)
				return err
			},
		})
		buf := remote.NewReaderBuffer([]byte("12345678"))
		return msg, buf
	}

	msgPreset, bufPreset := newCallMsg(50)
	if err := dc.DecodePayload(context.Background(), msgPreset, bufPreset); err != nil {
		t.Fatal(err)
	}
	if got := msgPreset.RPCInfo().Stats().RecvSize(); got != 50 {
		t.Fatalf("RecvSize=%d, want preserved 50", got)
	}

	msgUnset, bufUnset := newCallMsg(0)
	if err := dc.DecodePayload(context.Background(), msgUnset, bufUnset); err != nil {
		t.Fatal(err)
	}
	if got := msgUnset.RPCInfo().Stats().RecvSize(); got != 8 {
		t.Fatalf("RecvSize=%d, want 8 when unset", got)
	}
}
