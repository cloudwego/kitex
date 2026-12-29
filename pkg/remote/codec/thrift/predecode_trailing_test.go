package thrift

import (
	"context"
	"errors"
	"testing"

	"github.com/cloudwego/gopkg/bufiox"
	gthrift "github.com/cloudwego/gopkg/protocol/thrift"
	"github.com/cloudwego/gopkg/protocol/thrift/apache"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

type preDecodeSearcher struct {
	svc   *serviceinfo.ServiceInfo
	calls int
}

func (s *preDecodeSearcher) SearchService(string, string, bool, serviceinfo.PayloadCodec) *serviceinfo.ServiceInfo {
	s.calls++
	return s.svc
}

type preDecodeEmptyStruct struct{}

func (s *preDecodeEmptyStruct) BLength() int { return 1 }
func (s *preDecodeEmptyStruct) FastWriteNocopy(buf []byte, _ gthrift.NocopyWriter) int {
	buf[0] = 0
	return 1
}
func (s *preDecodeEmptyStruct) FastRead([]byte) (int, error) { return 1, nil }

type preDecodeGenericStruct struct {
	consume int
}

func (s *preDecodeGenericStruct) Read(_ context.Context, _ string, _ int, r bufiox.Reader) error {
	_, err := r.Next(s.consume)
	return err
}

type preDecodeApacheStruct struct{}

func TestRequestBodyReplacedRejectsTrailingBytes(t *testing.T) {
	methods := map[string]serviceinfo.MethodInfo{
		"Mock":        serviceinfo.NewMethodInfo(nil, func() any { return new(preDecodeEmptyStruct) }, nil, false),
		"MockGeneric": serviceinfo.NewMethodInfo(nil, func() any { return &preDecodeGenericStruct{consume: 1} }, nil, false),
		"MockApache":  serviceinfo.NewMethodInfo(nil, func() any { return new(preDecodeApacheStruct) }, nil, false),
	}
	svc := &serviceinfo.ServiceInfo{
		ServiceName:  "MockSvc",
		PayloadCodec: serviceinfo.Thrift,
		Methods:      methods,
	}
	ctx := remote.WithServiceSearcher(context.Background(), &preDecodeSearcher{svc: svc})

	buildWire := func(method string, body []byte) []byte {
		var msgHdr [64]byte
		off := gthrift.Binary.WriteMessageBegin(msgHdr[:], method, gthrift.CALL, 9)
		return append(append([]byte(nil), msgHdr[:off]...), body...)
	}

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

	t.Run("fastcodec", func(t *testing.T) {
		pc := NewThriftCodec()
		msgOK, bufOK := newCallMsg(buildWire("Mock", []byte{0x00}), true)
		if err := pc.Unmarshal(ctx, msgOK, bufOK); err != nil {
			t.Fatalf("valid replaced body failed: %v", err)
		}
		msgBad, bufBad := newCallMsg(buildWire("Mock", []byte{0x00, 0xff}), true)
		if err := pc.Unmarshal(ctx, msgBad, bufBad); err == nil {
			t.Fatalf("expected error on trailing byte for FastCodec")
		}
		msgEmpty, bufEmpty := newCallMsg(buildWire("Mock", nil), true)
		if err := pc.Unmarshal(ctx, msgEmpty, bufEmpty); err == nil {
			t.Fatalf("expected error on empty body for FastCodec")
		}
	})

	t.Run("generic_thrift_reader", func(t *testing.T) {
		pc := NewThriftCodec()
		msgOK, bufOK := newCallMsg(buildWire("MockGeneric", []byte{0x00}), true)
		if err := pc.Unmarshal(ctx, msgOK, bufOK); err != nil {
			t.Fatalf("valid generic replaced body failed: %v", err)
		}
		msgBad, bufBad := newCallMsg(buildWire("MockGeneric", []byte{0x00, 0xff}), true)
		if err := pc.Unmarshal(ctx, msgBad, bufBad); err == nil {
			t.Fatalf("expected error on trailing byte for generic.ThriftReader")
		}
		msgEmpty, bufEmpty := newCallMsg(buildWire("MockGeneric", nil), true)
		if err := pc.Unmarshal(ctx, msgEmpty, bufEmpty); err == nil {
			t.Fatalf("expected error on empty body for generic.ThriftReader")
		}
	})

	t.Run("apache", func(t *testing.T) {
		apache.RegisterCheckTStruct(func(data interface{}) error {
			if _, ok := data.(*preDecodeApacheStruct); ok {
				return nil
			}
			return errors.New("not preDecodeApacheStruct")
		})
		apache.RegisterThriftRead(func(in bufiox.Reader, v interface{}) error {
			if _, ok := v.(*preDecodeApacheStruct); !ok {
				return errors.New("unexpected type")
			}
			_, err := in.Next(1)
			return err
		})
		t.Cleanup(func() {
			apache.RegisterCheckTStruct(nil)
			apache.RegisterThriftRead(nil)
		})

		pc := NewThriftCodecWithConfig(Basic)
		msgOK, bufOK := newCallMsg(buildWire("MockApache", []byte{0x00}), true)
		if err := pc.Unmarshal(ctx, msgOK, bufOK); err != nil {
			t.Fatalf("valid apache replaced body failed: %v", err)
		}
		msgBad, bufBad := newCallMsg(buildWire("MockApache", []byte{0x00, 0xff}), true)
		if err := pc.Unmarshal(ctx, msgBad, bufBad); err == nil {
			t.Fatalf("expected error on trailing byte for Apache")
		}
		msgEmpty, bufEmpty := newCallMsg(buildWire("MockApache", nil), true)
		if err := pc.Unmarshal(ctx, msgEmpty, bufEmpty); err == nil {
			t.Fatalf("expected error on empty body for Apache")
		}
	})
}

func TestRequestHeaderPeekedSkipsDuplicateSearchService(t *testing.T) {
	mi := serviceinfo.NewMethodInfo(nil, func() any { return new(preDecodeEmptyStruct) }, nil, false)
	svc := &serviceinfo.ServiceInfo{
		ServiceName:  "MockSvc",
		PayloadCodec: serviceinfo.Thrift,
		Methods:      map[string]serviceinfo.MethodInfo{"Mock": mi},
	}
	pc := NewThriftCodec()

	makeMsg := func(method string, seq int32, searcher *preDecodeSearcher) (context.Context, remote.Message, remote.ByteBuffer) {
		var msgHdr [64]byte
		off := gthrift.Binary.WriteMessageBegin(msgHdr[:], method, gthrift.CALL, seq)
		raw := append(append([]byte(nil), msgHdr[:off]...), 0x00)
		ink := rpcinfo.NewServerInvocation()
		ink.(rpcinfo.InvocationSetter).SetMethodName("Mock")
		ink.(rpcinfo.InvocationSetter).SetServiceName("MockSvc")
		ink.(rpcinfo.InvocationSetter).SetSeqID(9)
		ink.(rpcinfo.InvocationSetter).SetMethodInfo(mi)
		cfg := rpcinfo.NewRPCConfig()
		cfg.(rpcinfo.MutableRPCConfig).SetPayloadCodec(serviceinfo.Thrift)
		_ = cfg.(rpcinfo.MutableRPCConfig).SetTransportProtocol(transport.TTHeaderFramed)
		ri := rpcinfo.NewRPCInfo(nil, rpcinfo.NewEndpointInfo("", "", nil, nil), ink, cfg, rpcinfo.NewRPCStats())
		msg := remote.NewMessage(nil, ri, remote.Call, remote.Server)
		remote.MarkProxylessMessage(msg)
		call := &remote.UnaryCall{Request: msg, RequestHeaderPeeked: true, RequestBodyReplaced: true}
		remote.SetMessageUnaryCall(msg, call)
		msg.SetPayloadLen(len(raw))
		buf := remote.NewReaderBuffer(raw)
		return remote.WithServiceSearcher(context.Background(), searcher), msg, buf
	}

	t.Run("matching_peeked_header_skips_search", func(t *testing.T) {
		searcher := &preDecodeSearcher{svc: svc}
		ctx, msg, buf := makeMsg("Mock", 9, searcher)
		if err := pc.Unmarshal(ctx, msg, buf); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if searcher.calls != 0 {
			t.Fatalf("SearchService calls = %d, want 0", searcher.calls)
		}
	})

	t.Run("replaced_method_mismatch_researches", func(t *testing.T) {
		searcher := &preDecodeSearcher{svc: svc}
		ctx, msg, buf := makeMsg("Unknown", 9, searcher)
		if err := pc.Unmarshal(ctx, msg, buf); err == nil {
			t.Fatalf("expected UnknownMethod error")
		}
		if searcher.calls != 1 {
			t.Fatalf("SearchService calls = %d, want 1", searcher.calls)
		}
	})
}
