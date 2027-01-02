package trans

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/cloudwego/kitex/internal/mocks"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/transport"
)

type preDecodeMockCodec struct {
	MockCodec
	decodeMetaFn    func(context.Context, remote.Message, remote.ByteBuffer) error
	decodePayloadFn func(context.Context, remote.Message, remote.ByteBuffer) error
	peekFn          func(context.Context, remote.Message, remote.ByteBuffer) (bool, error)
}

func (m *preDecodeMockCodec) PrepareUnaryWire(context.Context, remote.Message, *remote.UnaryCall) error {
	return nil
}

func (m *preDecodeMockCodec) DecodeMeta(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
	return m.decodeMetaFn(ctx, msg, in)
}

func (m *preDecodeMockCodec) DecodePayload(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
	return m.decodePayloadFn(ctx, msg, in)
}

func (m *preDecodeMockCodec) PeekUnaryRequestHeader(ctx context.Context, msg remote.Message, in remote.ByteBuffer) (bool, error) {
	return m.peekFn(ctx, msg, in)
}

type preDecodeByteBuf struct {
	remote.ByteBuffer
	data        []byte
	replacedLen int
}

func (b *preDecodeByteBuf) ReplacePayload(body []byte) {
	b.data = body
	b.replacedLen = len(body)
}

func (b *preDecodeByteBuf) ReadBinary(p []byte) (int, error) {
	n := copy(p, b.data)
	return n, nil
}

type preDecodeLifecycle struct {
	hasPre       bool
	preDecodeFn  func(context.Context, *remote.UnaryCall) ([]byte, bool, error)
	serverBeginC int
}

func (l *preDecodeLifecycle) ClientPrepare(context.Context, *remote.UnaryCall) error  { return nil }
func (l *preDecodeLifecycle) ClientFinish(context.Context, *remote.UnaryCall) error   { return nil }
func (l *preDecodeLifecycle) ServerBegin(context.Context, *remote.UnaryCall) error    { l.serverBeginC++; return nil }
func (l *preDecodeLifecycle) ServerResponse(context.Context, *remote.UnaryCall) error { return nil }
func (l *preDecodeLifecycle) ServerComplete(context.Context, *remote.UnaryCall) error { return nil }
func (l *preDecodeLifecycle) HasPreDecode(*remote.UnaryCall) bool                     { return l.hasPre }
func (l *preDecodeLifecycle) ServerPreDecode(ctx context.Context, call *remote.UnaryCall) ([]byte, bool, error) {
	return l.preDecodeFn(ctx, call)
}

func TestServerHandlerPreDecodeLifecycle(t *testing.T) {
	newTestMsg := func() (remote.Message, *remote.UnaryCall, rpcinfo.RPCInfo) {
		ri := rpcinfo.NewRPCInfo(
			rpcinfo.NewEndpointInfo("c", "c", nil, nil),
			rpcinfo.NewEndpointInfo("s", mocks.MockMethod, nil, nil),
			rpcinfo.NewInvocation("svc", mocks.MockMethod),
			rpcinfo.NewRPCConfig(),
			rpcinfo.NewRPCStats(),
		)
		_ = ri.Config().(rpcinfo.MutableRPCConfig).SetTransportProtocol(transport.TTHeaderFramed)
		msg := remote.NewMessage(nil, ri, remote.Call, remote.Server)
		call := &remote.UnaryCall{Request: msg}
		remote.SetMessageUnaryCall(msg, call)
		return msg, call, ri
	}

	runCase := func(t *testing.T, peekOK bool, lcFn func(context.Context, *remote.UnaryCall) ([]byte, bool, error), decodeFn func(*preDecodeByteBuf) error) (*remote.UnaryCall, remote.Message, int, int, error) {
		t.Helper()
		decodeCalls := 0
		rb := &preDecodeByteBuf{ByteBuffer: remote.NewReaderWriterBuffer(64), data: []byte("orig")}
		lc := &preDecodeLifecycle{hasPre: true, preDecodeFn: lcFn}
		c := &preDecodeMockCodec{
			decodeMetaFn: func(_ context.Context, msg remote.Message, in remote.ByteBuffer) error {
				_, _ = in.WriteBinary([]byte("0123456789abcdef"))
				_ = in.Flush()
				_, _ = in.Next(12)
				msg.SetPayloadLen(20)
				return nil
			},
			peekFn: func(context.Context, remote.Message, remote.ByteBuffer) (bool, error) { return peekOK, nil },
			decodePayloadFn: func(_ context.Context, _ remote.Message, in remote.ByteBuffer) error {
				decodeCalls++
				return decodeFn(in.(*preDecodeByteBuf))
			},
		}
		opt := &remote.ServerOption{
			SvcSearcher: svcSearcher,
			Codec:       c,
		}
		opt.UnaryLifecycle = lc
		h, err := NewDefaultSvrTransHandler(opt, &MockExtension{
			NewReadByteBufferFunc: func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return rb },
			ReleaseBufferFunc:     func(remote.ByteBuffer, error) error { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		msg, call, _ := newTestMsg()
		call.Lifecycle = lc
		_, err = h.Read(context.Background(), &mocks.Conn{}, msg)
		return call, msg, decodeCalls, lc.serverBeginC, err
	}

	t.Run("forward_decodes_once", func(t *testing.T) {
		var seen []byte
		call, msg, decC, sbC, err := runCase(t, true,
			func(context.Context, *remote.UnaryCall) ([]byte, bool, error) { return nil, false, nil },
			func(b *preDecodeByteBuf) error { seen = b.data; return nil },
		)
		if err != nil || call.Err != nil || decC != 1 || sbC != 0 || string(seen) != "orig" || call.RequestBodyReplaced || msg.Tags()[remote.ReadFailed] != nil {
			t.Fatalf("unexpected forward result: err=%v callErr=%v dec=%d sb=%d seen=%q replaced=%v", err, call.Err, decC, sbC, seen, call.RequestBodyReplaced)
		}
	})

	t.Run("modify_replaces_payload_and_decodes_once", func(t *testing.T) {
		var seen []byte
		call, msg, decC, sbC, err := runCase(t, true,
			func(context.Context, *remote.UnaryCall) ([]byte, bool, error) { return []byte("modified"), false, nil },
			func(b *preDecodeByteBuf) error { seen = b.data; return nil },
		)
		if err != nil || call.Err != nil || decC != 1 || sbC != 0 || string(seen) != "modified" || msg.PayloadLen() != len("modified") || !call.RequestBodyReplaced {
			t.Fatalf("unexpected modify result: err=%v callErr=%v dec=%d sb=%d seen=%q len=%d replaced=%v", err, call.Err, decC, sbC, seen, msg.PayloadLen(), call.RequestBodyReplaced)
		}
	})

	t.Run("modify_malformed_sets_prepare_failure_without_closing_conn", func(t *testing.T) {
		badErr := io.ErrUnexpectedEOF
		call, msg, decC, sbC, err := runCase(t, true,
			func(context.Context, *remote.UnaryCall) ([]byte, bool, error) { return []byte("bad"), false, nil },
			func(*preDecodeByteBuf) error { return badErr },
		)
		if err != nil || !errors.Is(call.Err, badErr) || call.FailureStage != remote.UnaryFailurePrepare || decC != 1 || sbC != 0 || msg.Tags()[remote.ReadFailed] != nil {
			t.Fatalf("unexpected malformed modify result: err=%v callErr=%v stage=%v dec=%d sb=%d", err, call.Err, call.FailureStage, decC, sbC)
		}
	})

	t.Run("forward_decode_error_sets_call_err_and_read_failed", func(t *testing.T) {
		badErr := io.ErrUnexpectedEOF
		call, msg, decC, sbC, err := runCase(t, true,
			func(context.Context, *remote.UnaryCall) ([]byte, bool, error) { return nil, false, nil },
			func(*preDecodeByteBuf) error { return badErr },
		)
		if !errors.Is(err, badErr) || !errors.Is(call.Err, badErr) || call.FailureStage != remote.UnaryFailurePrepare || decC != 1 || sbC != 0 || call.RequestBodyReplaced || msg.Tags()[remote.ReadFailed] != true {
			t.Fatalf("unexpected forward decode error result: err=%v callErr=%v stage=%v dec=%d sb=%d replaced=%v rf=%v",
				err, call.Err, call.FailureStage, decC, sbC, call.RequestBodyReplaced, msg.Tags()[remote.ReadFailed])
		}
	})

	t.Run("modify_preserves_wire_recv_size_and_updates_read_end", func(t *testing.T) {
		var tDuring time.Time
		call, msg, decC, sbC, err := runCase(t, true,
			func(context.Context, *remote.UnaryCall) ([]byte, bool, error) { return []byte("modified"), false, nil },
			func(*preDecodeByteBuf) error {
				time.Sleep(2 * time.Millisecond)
				tDuring = time.Now()
				return nil
			},
		)
		if err != nil || call.Err != nil || decC != 1 || sbC != 0 || !call.RequestBodyReplaced {
			t.Fatalf("unexpected modify result: err=%v callErr=%v dec=%d sb=%d replaced=%v", err, call.Err, decC, sbC, call.RequestBodyReplaced)
		}
		if gotSize := msg.RPCInfo().Stats().RecvSize(); gotSize != 32 {
			t.Fatalf("RecvSize=%d, want 32 (original wire size)", gotSize)
		}
		if call.ReadEnd.Before(tDuring) {
			t.Fatalf("ReadEnd=%v occurred before DecodePayload finished at %v", call.ReadEnd, tDuring)
		}
	})

	t.Run("reject_skips_decode_payload", func(t *testing.T) {
		rejErr := remote.NewTransErrorWithMsg(6, "policy")
		call, msg, decC, sbC, err := runCase(t, true,
			func(_ context.Context, c *remote.UnaryCall) ([]byte, bool, error) {
				c.FailureStage = remote.UnaryFailureBusiness
				return nil, true, rejErr
			},
			func(*preDecodeByteBuf) error { t.Fatal("unexpected DecodePayload after Reject"); return nil },
		)
		if err != nil || call.Err != rejErr || call.FailureStage != remote.UnaryFailureBusiness || decC != 0 || sbC != 0 || msg.Tags()[remote.ReadFailed] != nil {
			t.Fatalf("unexpected reject result: err=%v callErr=%v stage=%v dec=%d sb=%d", err, call.Err, call.FailureStage, decC, sbC)
		}
		if gotSize := msg.RPCInfo().Stats().RecvSize(); gotSize != 32 {
			t.Fatalf("RecvSize=%d on Reject, want 32", gotSize)
		}
	})

	t.Run("fallback_when_peek_declines", func(t *testing.T) {
		call, _, decC, sbC, err := runCase(t, false,
			func(context.Context, *remote.UnaryCall) ([]byte, bool, error) { t.Fatal("unexpected ServerPreDecode"); return nil, false, nil },
			func(*preDecodeByteBuf) error { return nil },
		)
		if err != nil || call.Err != nil || decC != 1 || sbC != 1 {
			t.Fatalf("unexpected fallback result: err=%v callErr=%v dec=%d sb=%d", err, call.Err, decC, sbC)
		}
	})
}

type gatedPreDecodeLifecycle struct {
	preDecodeLifecycle
	enabled       bool
	hasPreCalled  int
}

func (l *gatedPreDecodeLifecycle) HasPreDecodeEnabled() bool { return l.enabled }
func (l *gatedPreDecodeLifecycle) HasPreDecode(call *remote.UnaryCall) bool {
	l.hasPreCalled++
	return l.preDecodeLifecycle.HasPreDecode(call)
}

func TestServerHandlerSkipsPreDecoderWhenDisabled(t *testing.T) {
	ri := rpcinfo.NewRPCInfo(
		rpcinfo.NewEndpointInfo("c", "c", nil, nil),
		rpcinfo.NewEndpointInfo("s", mocks.MockMethod, nil, nil),
		rpcinfo.NewInvocation("svc", mocks.MockMethod),
		rpcinfo.NewRPCConfig(),
		rpcinfo.NewRPCStats(),
	)
	_ = ri.Config().(rpcinfo.MutableRPCConfig).SetTransportProtocol(transport.TTHeaderFramed)
	msg := remote.NewMessage(nil, ri, remote.Call, remote.Server)
	defer remote.RecycleMessage(msg)
	call := &remote.UnaryCall{Request: msg}
	remote.SetMessageUnaryCall(msg, call)

	lc := &gatedPreDecodeLifecycle{
		preDecodeLifecycle: preDecodeLifecycle{hasPre: true},
		enabled:            false,
	}
	call.Lifecycle = lc
	decC := 0
	codec := &preDecodeMockCodec{
		decodeMetaFn: func(_ context.Context, m remote.Message, in remote.ByteBuffer) error {
			_, _ = in.WriteBinary([]byte("0123456789abcdef"))
			_ = in.Flush()
			_, _ = in.Next(12)
			m.SetPayloadLen(20)
			return nil
		},
		decodePayloadFn: func(context.Context, remote.Message, remote.ByteBuffer) error { decC++; return nil },
		peekFn: func(context.Context, remote.Message, remote.ByteBuffer) (bool, error) {
			t.Fatal("PeekUnaryRequestHeader must not be called when HasPreDecodeEnabled is false")
			return false, nil
		},
	}
	opt := &remote.ServerOption{
		SvcSearcher: svcSearcher,
		Codec:       codec,
	}
	opt.UnaryLifecycle = lc
	rb := &preDecodeByteBuf{ByteBuffer: remote.NewReaderWriterBuffer(64), data: []byte("orig")}
	h, err := NewDefaultSvrTransHandler(opt, &MockExtension{
		NewReadByteBufferFunc: func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return rb },
		ReleaseBufferFunc:     func(remote.ByteBuffer, error) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Read(context.Background(), &mocks.Conn{}, msg); err != nil {
		t.Fatal(err)
	}
	if lc.hasPreCalled != 0 || decC != 1 || lc.serverBeginC != 1 {
		t.Fatalf("unexpected counts: hasPreCalled=%d decC=%d serverBeginC=%d", lc.hasPreCalled, decC, lc.serverBeginC)
	}
}
