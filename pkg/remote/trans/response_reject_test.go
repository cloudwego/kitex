package trans

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/golang/mock/gomock"

	"github.com/cloudwego/kitex/internal/mocks"
	"github.com/cloudwego/kitex/internal/mocks/stats"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

// rejectResponseLifecycle simulates a response FFI Reject: the reply has
// already been written as an application exception and the call records the
// business failure without returning an error from the server lifecycle.
type rejectResponseLifecycle struct {
	reject error
}

func (l *rejectResponseLifecycle) ClientPrepare(context.Context, *remote.UnaryCall) error {
	return nil
}
func (l *rejectResponseLifecycle) ClientFinish(context.Context, *remote.UnaryCall) error {
	return nil
}
func (l *rejectResponseLifecycle) ServerBegin(context.Context, *remote.UnaryCall) error {
	return nil
}
func (l *rejectResponseLifecycle) ServerResponse(_ context.Context, call *remote.UnaryCall) error {
	call.Err = l.reject
	call.FailureStage = remote.UnaryFailureBusiness
	return nil
}
func (l *rejectResponseLifecycle) ServerComplete(context.Context, *remote.UnaryCall) error {
	return nil
}

func TestSvrTransHandlerResponseRejectReportsTracerError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	rejectErr := errors.New("meshlib-response-rejected")
	var finishedErr error
	mockTracer := stats.NewMockTracer(ctrl)
	mockTracer.EXPECT().Start(gomock.Any()).DoAndReturn(func(ctx context.Context) context.Context {
		return ctx
	}).AnyTimes()
	mockTracer.EXPECT().Finish(gomock.Any()).Do(func(ctx context.Context) {
		finishedErr = rpcinfo.GetRPCInfo(ctx).Stats().Error()
	}).Times(1)
	tracerCtl := &rpcinfo.TraceController{}
	tracerCtl.Append(mockTracer)

	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}
	codec := &lifecycleCodec{}
	codec.DecodeFunc = func(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
		mink := msg.RPCInfo().Invocation().(rpcinfo.InvocationSetter)
		mink.SetServiceName(mocks.MockServiceName)
		mink.SetMethodName(mocks.MockMethod)
		mink.SetMethodInfo(svcInfo.MethodInfo(context.Background(), mocks.MockMethod))
		return nil
	}
	opt := &remote.ServerOption{
		Codec:       codec,
		Option:      remote.Option{UnaryLifecycle: &rejectResponseLifecycle{reject: rejectErr}},
		SvcSearcher: svcSearcher,
		TracerCtl:   tracerCtl,
		InitOrResetRPCInfoFunc: func(ri rpcinfo.RPCInfo, addr net.Addr) rpcinfo.RPCInfo {
			rpcinfo.AsMutableEndpointInfo(ri.From()).SetAddress(addr)
			return ri
		},
	}
	cfg := rpcinfo.NewRPCConfig()
	rpcinfo.AsMutableRPCConfig(cfg).SetPayloadCodec(serviceinfo.Thrift)
	rpcinfo.AsMutableRPCConfig(cfg).SetTransportProtocol(transport.TTHeaderFramed)
	ri := rpcinfo.NewRPCInfo(rpcinfo.EmptyEndpointInfo(), rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{}),
		rpcinfo.NewInvocation("", mocks.MockMethod), cfg, rpcinfo.NewRPCStats())
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	h, err := NewDefaultSvrTransHandler(opt, ext)
	if err != nil {
		t.Fatal(err)
	}
	pl := remote.NewTransPipeline(h)
	h.SetPipeline(pl)
	if setter, ok := h.(remote.InvokeHandleFuncSetter); ok {
		setter.SetInvokeHandleFunc(func(ctx context.Context, req, resp interface{}) error {
			return nil
		})
	}
	conn := &mocks.Conn{RemoteAddrFunc: func() net.Addr {
		return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4567}
	}}
	if err := h.OnRead(ctx, conn); err != nil {
		t.Fatalf("OnRead = %v", err)
	}
	if !errors.Is(finishedErr, rejectErr) {
		t.Fatalf("tracer error = %v, want %v", finishedErr, rejectErr)
	}
}
