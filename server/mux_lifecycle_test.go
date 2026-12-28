package server

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/kitex/internal/mocks"
	"github.com/cloudwego/kitex/pkg/remote"
)

type muxTestLifecycle struct{}

func (muxTestLifecycle) ClientPrepare(context.Context, *remote.UnaryCall) error  { return nil }
func (muxTestLifecycle) ClientFinish(context.Context, *remote.UnaryCall) error   { return nil }
func (muxTestLifecycle) ServerBegin(context.Context, *remote.UnaryCall) error    { return nil }
func (muxTestLifecycle) ServerResponse(context.Context, *remote.UnaryCall) error { return nil }
func (muxTestLifecycle) ServerComplete(context.Context, *remote.UnaryCall) error { return nil }

func TestWithMuxTransportRejectedWithUnaryLifecycle(t *testing.T) {
	svr := NewServer(WithUnaryLifecycle(muxTestLifecycle{}), WithMuxTransport())
	if err := svr.RegisterService(mocks.ServiceInfo(), mocks.MyServiceHandler()); err != nil {
		t.Fatalf("RegisterService: %v", err)
	}
	err := svr.Run()
	if err == nil {
		t.Fatal("expected error when combining WithUnaryLifecycle and WithMuxTransport")
	}
	if !strings.Contains(err.Error(), "WithMuxTransport") {
		t.Fatalf("unexpected error: %v", err)
	}
}
