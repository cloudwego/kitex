package thrift

import (
	"context"
	"testing"

	gthrift "github.com/cloudwego/gopkg/protocol/thrift"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

type preDecodeSearcher struct{ svc *serviceinfo.ServiceInfo }

func (s preDecodeSearcher) SearchService(string, string, bool, serviceinfo.PayloadCodec) *serviceinfo.ServiceInfo {
	return s.svc
}

type preDecodeEmptyStruct struct{}

func (s *preDecodeEmptyStruct) BLength() int { return 1 }
func (s *preDecodeEmptyStruct) FastWriteNocopy(buf []byte, _ gthrift.NocopyWriter) int {
	buf[0] = 0
	return 1
}
func (s *preDecodeEmptyStruct) FastRead([]byte) (int, error) { return 1, nil }

func TestRequestBodyReplacedRejectsTrailingBytes(t *testing.T) {
	svc := &serviceinfo.ServiceInfo{
		ServiceName:  "MockSvc",
		PayloadCodec: serviceinfo.Thrift,
		Methods: map[string]serviceinfo.MethodInfo{
			"Mock": serviceinfo.NewMethodInfo(nil, func() any { return new(preDecodeEmptyStruct) }, nil, false),
		},
	}
	ctx := remote.WithServiceSearcher(context.Background(), preDecodeSearcher{svc: svc})

	var msgHdr [64]byte
	off := gthrift.Binary.WriteMessageBegin(msgHdr[:], "Mock", gthrift.CALL, 9)
	valid := append(append([]byte(nil), msgHdr[:off]...), 0x00)
	trailing := append(append([]byte(nil), valid...), 0xff)

	pc := NewThriftCodec()

	newCallMsg := func(raw []byte, replaced bool) (remote.Message, remote.ByteBuffer) {
		ink := rpcinfo.NewServerInvocation()
		cfg := rpcinfo.NewRPCConfig()
		cfg.(rpcinfo.MutableRPCConfig).SetPayloadCodec(serviceinfo.Thrift)
		_ = cfg.(rpcinfo.MutableRPCConfig).SetTransportProtocol(transport.TTHeaderFramed)
		ri := rpcinfo.NewRPCInfo(nil, rpcinfo.NewEndpointInfo("", "", nil, nil), ink, cfg, rpcinfo.NewRPCStats())
		msg := remote.NewMessage(nil, ri, remote.Call, remote.Server)
		remote.MarkProxylessMessage(msg)
		call := &remote.UnaryCall{Request: msg, RequestBodyReplaced: replaced}
		remote.SetMessageUnaryCall(msg, call)
		msg.SetPayloadLen(len(raw))
		buf := remote.NewReaderWriterBuffer(len(raw))
		_, _ = buf.WriteBinary(raw)
		_ = buf.Flush()
		return msg, buf
	}

	msgOK, bufOK := newCallMsg(valid, true)
	if err := pc.Unmarshal(ctx, msgOK, bufOK); err != nil {
		t.Fatalf("valid replaced body failed: %v", err)
	}

	msgBad, bufBad := newCallMsg(trailing, true)
	if err := pc.Unmarshal(ctx, msgBad, bufBad); err == nil {
		t.Fatalf("expected error on trailing byte when RequestBodyReplaced=true")
	}
}
