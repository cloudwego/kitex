package remote

import (
	"context"
	"net"
	"reflect"
	"testing"
)

type pipelineDecorateKey struct{}

type pipelineInbound struct {
	order *[]string
}

func (h *pipelineInbound) OnActive(ctx context.Context, conn net.Conn) (context.Context, error) {
	return ctx, nil
}

func (h *pipelineInbound) OnInactive(ctx context.Context, conn net.Conn) context.Context {
	return ctx
}

func (h *pipelineInbound) OnRead(ctx context.Context, conn net.Conn) (context.Context, error) {
	return ctx, nil
}

func (h *pipelineInbound) OnMessage(ctx context.Context, args, result Message) (context.Context, error) {
	*h.order = append(*h.order, "inbound")
	return context.WithValue(ctx, pipelineDecorateKey{}, "meta"), nil
}

type pipelineNetHandler struct {
	order *[]string
	got   context.Context
}

func (h *pipelineNetHandler) Write(ctx context.Context, conn net.Conn, send Message) (context.Context, error) {
	return ctx, nil
}

func (h *pipelineNetHandler) Read(ctx context.Context, conn net.Conn, msg Message) (context.Context, error) {
	return ctx, nil
}

func (h *pipelineNetHandler) OnInactive(ctx context.Context, conn net.Conn) {}

func (h *pipelineNetHandler) OnError(ctx context.Context, err error, conn net.Conn) {}

func (h *pipelineNetHandler) OnMessage(ctx context.Context, args, result Message) (context.Context, error) {
	*h.order = append(*h.order, "handler")
	h.got = ctx
	return ctx, nil
}

func (h *pipelineNetHandler) SetPipeline(pipeline *TransPipeline) {}

// TestPipelineDecoratesAfterInboundMeta verifies the request context aggregate
// is installed after the inbound meta handlers have produced their values and
// before the server handler/middleware chain runs.
func TestPipelineDecoratesAfterInboundMeta(t *testing.T) {
	prev := RequestContextDecorator
	defer func() { RequestContextDecorator = prev }()
	var order []string
	RequestContextDecorator = func(ctx context.Context) context.Context {
		order = append(order, "decorate")
		return context.WithValue(ctx, pipelineDecorateKey{}, "decorated")
	}
	netHdlr := &pipelineNetHandler{order: &order}
	pl := NewTransPipeline(netHdlr)
	pl.AddInboundHandler(&pipelineInbound{order: &order})
	req := NewMessage(nil, nil, Call, Server)
	resp := NewMessage(nil, nil, Reply, Server)
	if _, err := pl.OnMessage(context.Background(), req, resp); err != nil {
		t.Fatal(err)
	}
	want := []string{"inbound", "decorate", "handler"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	if got := netHdlr.got.Value(pipelineDecorateKey{}); got != "decorated" {
		t.Fatalf("handler context = %v, want decorated", got)
	}

	// A client result (args == nil) must not be decorated.
	order = nil
	clientResp := NewMessage(nil, nil, Reply, Client)
	if _, err := pl.OnMessage(context.Background(), nil, clientResp); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(order, []string{"inbound", "handler"}) {
		t.Fatalf("client order = %v, want inbound/handler", order)
	}
}
