package client_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/client"
	"github.com/cloudwego/kitex/client/callopt"
	kt "github.com/cloudwego/kitex/internal/mocks/thrift"
	"github.com/cloudwego/kitex/internal/mocks/thrift/testservice"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/loadbalance"
	"github.com/cloudwego/kitex/pkg/remote"
	thriftcodec "github.com/cloudwego/kitex/pkg/remote/codec/thrift"
	"github.com/cloudwego/kitex/pkg/remote/trans"
	netpolltrans "github.com/cloudwego/kitex/pkg/remote/trans/netpoll"
	"github.com/cloudwego/kitex/pkg/retry"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
	"github.com/cloudwego/kitex/pkg/rpctimeout"
	"github.com/cloudwego/kitex/pkg/utils"
	"github.com/cloudwego/kitex/server"
	"github.com/cloudwego/kitex/transport"
)

type unaryHooks struct {
	prepare, finish, begin, response, complete func(context.Context, *remote.UnaryCall) error
	prepareOnCaller                            bool
}

func (h *unaryHooks) PrepareOnCaller() bool { return h.prepareOnCaller }

func (h *unaryHooks) ClientPrepare(ctx context.Context, c *remote.UnaryCall) error {
	if h.prepare != nil {
		return h.prepare(ctx, c)
	}
	return nil
}
func (h *unaryHooks) ClientFinish(ctx context.Context, c *remote.UnaryCall) error {
	if h.finish != nil {
		return h.finish(ctx, c)
	}
	return nil
}
func (h *unaryHooks) ServerBegin(ctx context.Context, c *remote.UnaryCall) error {
	if h.begin != nil {
		return h.begin(ctx, c)
	}
	return nil
}
func (h *unaryHooks) ServerResponse(ctx context.Context, c *remote.UnaryCall) error {
	if h.response != nil {
		return h.response(ctx, c)
	}
	return nil
}
func (h *unaryHooks) ServerComplete(ctx context.Context, c *remote.UnaryCall) error {
	if h.complete != nil {
		return h.complete(ctx, c)
	}
	return nil
}

type unaryEcho struct {
	kt.TestService
	calls atomic.Int32
}

func (h *unaryEcho) EchoPingPong(ctx context.Context, r *kt.Request) (*kt.Response, error) {
	h.calls.Add(1)
	return &kt.Response{Message: "echo:" + r.Message}, nil
}

func startUnaryServer(t testing.TB, h *unaryHooks, extra ...server.Option) (string, *unaryEcho) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := new(unaryEcho)
	ready, exit := make(chan struct{}), make(chan error)
	opts := []server.Option{server.WithListener(ln), server.WithExitWaitTime(time.Millisecond), server.WithExitSignal(func() <-chan error {
		close(ready)
		return exit
	})}
	if h != nil {
		opts = append(opts, server.WithUnaryLifecycle(h))
	}
	opts = append(opts, extra...)
	svr := testservice.NewServer(handler, opts...)
	done := make(chan error, 1)
	go func() { done <- svr.Run() }()
	t.Cleanup(func() {
		close(exit)
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(time.Second):
			t.Error("server did not stop")
		}
	})
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("server did not start")
	}
	return ln.Addr().String(), handler
}

func unaryClient(t testing.TB, addr string, h *unaryHooks, opts ...client.Option) testservice.Client {
	return unaryClientWithProtocol(t, addr, h, transport.TTHeaderFramed, opts...)
}

func unaryClientWithProtocol(t testing.TB, addr string, h *unaryHooks, tp transport.Protocol, opts ...client.Option) testservice.Client {
	t.Helper()
	prepare := h.prepare
	h.prepare = func(ctx context.Context, c *remote.UnaryCall) error {
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
		if prepare != nil {
			return prepare(ctx, c)
		}
		return nil
	}
	base := []client.Option{client.WithUnaryLifecycle(h), client.WithTransportProtocol(tp), client.WithRPCTimeout(time.Second)}
	cli, err := testservice.NewClient("meshlib.test", append(base, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return cli
}

type countingPayload struct {
	remote.PayloadCodec
	writes             atomic.Int32
	err                error
	malformedException bool
}

func (p *countingPayload) Marshal(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
	p.writes.Add(1)
	if p.err != nil {
		return p.err
	}
	if p.malformedException && msg.MessageType() == remote.Exception {
		buf := remote.NewWriterBuffer(256)
		defer buf.Release(nil)
		if err := p.PayloadCodec.Marshal(ctx, msg, buf); err != nil {
			return err
		}
		wire, err := buf.Bytes()
		if err != nil {
			return err
		}
		_, _, _, n, err := thrift.Binary.ReadMessageBegin(wire)
		if err != nil || n >= len(wire) {
			return errors.New("missing exception body")
		}
		wire[n] = 127
		_, err = out.WriteBinary(wire)
		return err
	}
	return p.PayloadCodec.Marshal(ctx, msg, out)
}

type unaryMeta struct {
	writes   atomic.Int32
	writeErr error
	read     func(remote.Message) error
}

func (m *unaryMeta) WriteMeta(ctx context.Context, msg remote.Message) (context.Context, error) {
	m.writes.Add(1)
	remote.AccessHeaders(msg.TransInfo()).SetString("phase", "metadata")
	return ctx, m.writeErr
}
func (m *unaryMeta) ReadMeta(ctx context.Context, msg remote.Message) (context.Context, error) {
	if m.read != nil {
		return ctx, m.read(msg)
	}
	return ctx, nil
}

// The inbound call is pooled by the server. Even a client without a
// lifecycle must start a new transport scope when the handler forwards ctx.
func TestNestedUnaryCallScope(t *testing.T) {
	type traceKey struct{}
	parent, cancel := context.WithTimeout(context.WithValue(context.Background(), traceKey{}, "outer-span"), time.Minute)
	defer cancel()
	deadline, _ := parent.Deadline()
	var wrongFinish, prepares, finishes atomic.Int32
	outer := remote.NewUnaryCall(&unaryHooks{finish: func(context.Context, *remote.UnaryCall) error {
		wrongFinish.Add(1)
		return errors.New("client finished the inbound call")
	}})
	defer outer.Recycle()
	outer.Started = true
	ctx := remote.WithUnaryCall(parent, outer)
	addr, echo := startUnaryServer(t, nil)
	check := func(ctx context.Context) error {
		if got, ok := ctx.Deadline(); !ok || got.After(deadline) || ctx.Value(traceKey{}) != "outer-span" {
			return errors.New("lost caller metadata or deadline")
		}
		return nil
	}
	mw := client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, req, resp interface{}) error {
			if err := check(ctx); err != nil {
				return err
			}
			if remote.UnaryCallFromContext(ctx) != nil {
				return errors.New("client middleware inherited the inbound call")
			}
			return next(ctx, req, resp)
		}
	})
	plain, err := testservice.NewClient("direct", client.WithHostPorts(addr), client.WithTransportProtocol(transport.TTHeaderFramed), mw)
	if err != nil {
		t.Fatal(err)
	}
	hooks := &unaryHooks{prepare: func(ctx context.Context, call *remote.UnaryCall) error {
		prepares.Add(1)
		if call == outer || remote.UnaryCallFromContext(ctx) != call {
			return errors.New("prepare received the wrong call")
		}
		// A client hook can itself call an ordinary client before its own I/O.
		_, err := plain.EchoPingPong(ctx, &kt.Request{Message: "nested"})
		return err
	}, finish: func(ctx context.Context, c *remote.UnaryCall) error {
		finishes.Add(1)
		return check(ctx)
	}}
	managed := unaryClient(t, addr, hooks, mw)
	for _, cli := range []testservice.Client{plain, managed} {
		got, err := cli.EchoPingPong(ctx, &kt.Request{Message: "from-handler"})
		if err != nil || got == nil || got.Message != "echo:from-handler" {
			t.Fatalf("nested call: response=%v err=%v", got, err)
		}
	}
	if outer.Finished || outer.Conn != nil || !outer.WriteStart.IsZero() ||
		wrongFinish.Load() != 0 || prepares.Load() != 1 || finishes.Load() != 1 || echo.calls.Load() != 3 {
		t.Fatalf("wrong call ownership: outer finished=%v callbacks=%d/%d/%d echoes=%d",
			outer.Finished, wrongFinish.Load(), prepares.Load(), finishes.Load(), echo.calls.Load())
	}
}

func TestForwardedServerCallFinishesOnServer(t *testing.T) {
	downstream, echo := startUnaryServer(t, nil)
	dial := func(addr string) testservice.Client {
		t.Helper()
		cli, err := testservice.NewClient("plain", client.WithHostPorts(addr), client.WithTransportProtocol(transport.TTHeaderFramed))
		if err != nil {
			t.Fatal(err)
		}
		return cli
	}
	nextHop := dial(downstream)
	completed := make(chan struct{}, 1)
	upstream, _ := startUnaryServer(t, &unaryHooks{
		finish: func(context.Context, *remote.UnaryCall) error {
			return errors.New("client finished a live server call")
		},
		complete: func(context.Context, *remote.UnaryCall) error {
			completed <- struct{}{}
			return nil
		},
	}, server.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, req, resp interface{}) error {
			call := remote.UnaryCallFromContext(ctx)
			if call == nil || !call.Started {
				return errors.New("missing server call")
			}
			conn := call.Conn
			if _, err := nextHop.EchoPingPong(ctx, &kt.Request{Message: "forwarded"}); err != nil {
				return err
			}
			if call.Finished || call.Conn != conn || !call.WriteStart.IsZero() {
				return errors.New("nested transport mutated server call")
			}
			return next(ctx, req, resp)
		}
	}))
	res, err := dial(upstream).EchoPingPong(context.Background(), &kt.Request{Message: "outer"})
	if err != nil || res == nil || res.Message != "echo:outer" || echo.calls.Load() != 1 {
		t.Fatalf("forwarded RPC: response=%v err=%v echoes=%d", res, err, echo.calls.Load())
	}
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("server lifecycle was not completed")
	}
}

func TestUnaryLifecycleNetwork(t *testing.T) {
	payload := strings.Repeat("x", 16<<10)
	var prepare, finish, begin, response, complete atomic.Int32
	cp := &countingPayload{PayloadCodec: thriftcodec.NewThriftCodec()}
	sp := &countingPayload{PayloadCodec: thriftcodec.NewThriftCodec()}
	cm, sm := new(unaryMeta), new(unaryMeta)
	sm.read = func(m remote.Message) error {
		if remote.AccessHeaders(m.TransInfo()).String("phase") != "server-begin" {
			return errors.New("begin delta was not applied before ReadMeta")
		}
		return nil
	}
	cm.read = func(m remote.Message) error {
		if remote.AccessHeaders(m.TransInfo()).String("phase") != "client-finish" {
			return errors.New("finish delta was not applied before ReadMeta")
		}
		return nil
	}
	sh := &unaryHooks{
		begin: func(ctx context.Context, c *remote.UnaryCall) error {
			begin.Add(1)
			if c.RequestWire.MessageType != uint32(remote.Call) || !c.RequestWire.Framed || c.Request.PayloadLen() <= len(payload) {
				return errors.New("request wire information unavailable")
			}
			if remote.AccessHeaders(c.Request.TransInfo()).String("phase") != "client-prepare" {
				return errors.New("request delta overwritten")
			}
			remote.AccessHeaders(c.Request.TransInfo()).SetString("phase", "server-begin")
			return nil
		},
		response: func(ctx context.Context, c *remote.UnaryCall) error {
			n := response.Add(1)
			if sp.writes.Load() != n-1 || c.Response.PayloadLen() != 0 || c.ResponseWire.MessageType != uint32(remote.Reply) {
				return errors.New("response encoded before header processing")
			}
			remote.AccessHeaders(c.Response.TransInfo()).SetString("phase", "server-response")
			return nil
		},
		complete: func(ctx context.Context, c *remote.UnaryCall) error {
			complete.Add(1)
			if c.HandlerStart.Before(c.ReadEnd) || c.HandlerEnd.Before(c.HandlerStart) || c.WriteStart.Before(c.HandlerEnd) {
				return errors.New("invalid handler timing")
			}
			if c.WriteStart.IsZero() || c.WriteEnd.Before(c.WriteStart) {
				return errors.New("complete before flush")
			}
			if c.Response.PayloadLen() <= len(payload) || c.Request.RPCInfo().Stats().SendSize() <= uint64(c.Response.PayloadLen()) {
				return errors.New("response length missing after flush")
			}
			return c.Err
		},
	}
	addr, handler := startUnaryServer(t, sh, server.WithMetaHandler(sm), server.WithPayloadCodec(sp))
	ch := &unaryHooks{
		prepare: func(ctx context.Context, c *remote.UnaryCall) error {
			n := prepare.Add(1)
			if cp.writes.Load() != n-1 || c.Request.PayloadLen() != 0 || c.RequestWire.MessageType != uint32(remote.Call) {
				return errors.New("request encoded before header processing")
			}
			remote.AccessHeaders(c.Request.TransInfo()).SetString("phase", "client-prepare")
			return nil
		},
		finish: func(ctx context.Context, c *remote.UnaryCall) error {
			n := finish.Add(1)
			if c.Reused != (n > 1) {
				return errors.New("incorrect connection reuse flag")
			}
			if c.Err != nil {
				return c.Err
			}
			if c.ResponseWire.MessageType != uint32(remote.Reply) || c.Response.PayloadLen() <= len(payload) || c.Request.RPCInfo().Stats().SendSize() <= uint64(c.Request.PayloadLen()) {
				return errors.New("response wire information unavailable at finish")
			}
			if remote.AccessHeaders(c.Response.TransInfo()).String("phase") != "server-response" {
				return errors.New("response delta overwritten")
			}
			remote.AccessHeaders(c.Response.TransInfo()).SetString("phase", "client-finish")
			return nil
		},
	}
	cli := unaryClient(t, addr, ch, client.WithMetaHandler(cm), client.WithPayloadCodec(cp))
	for i := 0; i < 2; i++ {
		r, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: payload})
		if err != nil {
			t.Fatal(err)
		}
		if r.Message != "echo:"+payload {
			t.Fatal(r)
		}
	}
	for name, v := range map[string]int32{"prepare": prepare.Load(), "finish": finish.Load(), "begin": begin.Load(), "response": response.Load(), "complete": complete.Load(), "business": handler.calls.Load(), "client marshal": cp.writes.Load(), "server marshal": sp.writes.Load(), "client meta": cm.writes.Load(), "server meta": sm.writes.Load()} {
		if v != 2 {
			t.Errorf("%s = %d, want 2", name, v)
		}
	}
}

func TestUnaryLifecycleReject(t *testing.T) {
	var complete, finish atomic.Int32
	rejected := errors.New("mesh ACL denied")
	addr, handler := startUnaryServer(t, &unaryHooks{
		begin: func(context.Context, *remote.UnaryCall) error { return rejected },
		complete: func(ctx context.Context, c *remote.UnaryCall) error {
			complete.Add(1)
			if !errors.Is(c.Err, rejected) {
				t.Errorf("complete error: %v", c.Err)
			}
			return nil
		},
	})
	cli := unaryClient(t, addr, &unaryHooks{finish: func(ctx context.Context, c *remote.UnaryCall) error {
		finish.Add(1)
		if c.Err == nil {
			t.Error("missing reject error")
		}
		return nil
	}})
	_, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "deny"})
	if err == nil {
		t.Fatal("expected ACL rejection")
	}
	if handler.calls.Load() != 0 || complete.Load() != 1 || finish.Load() != 1 {
		t.Fatal("reject lifecycle incomplete")
	}
}

func TestUnaryLifecycleConnIdentity(t *testing.T) {
	for _, short := range []bool{false, true} {
		name := "long"
		if short {
			name = "short"
		}
		t.Run(name, func(t *testing.T) {
			type identity struct {
				id     uint64
				reused bool
			}
			ingress, egress := make(chan identity, 4), make(chan identity, 4)
			addr, _ := startUnaryServer(t, &unaryHooks{begin: func(ctx context.Context, c *remote.UnaryCall) error {
				ingress <- identity{c.ConnID, c.Reused}
				if c.Begin.IsZero() || c.ReadEnd.Before(c.Begin) || c.Request.RPCInfo().Stats().RecvSize() <= uint64(c.Request.PayloadLen()) {
					return errors.New("ingress metadata unavailable before begin")
				}
				return nil
			}})
			n := 0
			h := &unaryHooks{finish: func(ctx context.Context, c *remote.UnaryCall) error {
				egress <- identity{c.ConnID, c.Reused}
				n++
				if !short && n%2 == 0 {
					rpcinfo.AsTaggable(c.Request.RPCInfo().To()).SetTag(rpcinfo.ConnResetTag, "1")
				}
				return nil
			}}
			var opts []client.Option
			if short {
				opts = append(opts, client.WithShortConnection())
			}
			cli := unaryClient(t, addr, h, opts...)
			previous := [2]identity{}
			for i := 0; i < 4; i++ {
				if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "identity"}); err != nil {
					t.Fatal(err)
				}
				current := [2]identity{<-ingress, <-egress}
				reused := !short && i%2 != 0
				for side, got := range current {
					if got.id == 0 || got.reused != reused {
						t.Fatalf("request %d side %d: %+v, want reused=%v and nonzero ID", i, side, got, reused)
					}
					if i > 0 && (got.id == previous[side].id) != reused {
						t.Fatalf("request %d side %d: ID %d -> %d, reused=%v", i, side, previous[side].id, got.id, reused)
					}
				}
				if current[0].id == current[1].id {
					t.Fatal("client and server IDs collided")
				}
				previous = current
			}
		})
	}
}

func TestUnaryLifecycleTimeoutOwnership(t *testing.T) {
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	addr, _ := startUnaryServer(t, &unaryHooks{begin: func(ctx context.Context, c *remote.UnaryCall) error {
		if c.Request.Data().(*kt.TestServiceEchoPingPongArgs).Req.Message == "timeout" {
			close(entered)
			<-release
		}
		return nil
	}})
	cli := unaryClient(t, addr, &unaryHooks{
		prepare: func(ctx context.Context, c *remote.UnaryCall) error {
			c.State = c.Request.Data().(*kt.TestServiceEchoPingPongArgs).Req.Message == "timeout"
			return nil
		},
		finish: func(ctx context.Context, c *remote.UnaryCall) error {
			if c.State == true {
				if c.Err == nil {
					t.Error("missing timeout at finish")
				}
				// The lifecycle finish must run only after the transport read
				// returned; the read end stamp proves the IO is complete.
				if c.ReadEnd.IsZero() {
					t.Error("lifecycle finished before the transport read completed")
				}
				close(finished)
			} else if c.Err != nil {
				t.Errorf("second call failed: %v", c.Err)
			}
			return nil
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := cli.EchoPingPong(ctx, &kt.Request{Message: "timeout"})
	if err == nil {
		t.Fatal("expected timeout")
	}
	<-entered
	if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "second"}); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("native state was not finalized")
	}
}

func TestUnaryLifecyclePrepareTimeout(t *testing.T) {
	var finishes atomic.Int32
	var changed atomic.Bool
	addr, handler := startUnaryServer(t, &unaryHooks{})
	cli := unaryClient(t, addr, &unaryHooks{
		prepare: func(ctx context.Context, c *remote.UnaryCall) error {
			if err := rpcinfo.AsMutableRPCConfig(c.Request.RPCInfo().Config()).SetRPCTimeout(time.Nanosecond); err != nil {
				return err
			}
			changed.Store(true)
			return nil
		},
		finish: func(ctx context.Context, c *remote.UnaryCall) error {
			finishes.Add(1)
			if c.Err == nil || c.FailureStage != remote.UnaryFailurePrepare || c.Conn != nil {
				t.Errorf("bad prepare timeout: %+v", c)
			}
			return nil
		},
	}, client.Option{F: func(o *client.Options, _ *utils.Slice) { o.Locks.Bits &^= rpcinfo.BitRPCTimeout }})
	if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "expired"}); err == nil {
		t.Fatal("expected prepare timeout")
	}
	if !changed.Load() || finishes.Load() != 1 || handler.calls.Load() != 0 {
		t.Fatal("prepare timeout started IO or failed to finish")
	}
}

func TestUnaryLifecyclePrepareOnCaller(t *testing.T) {
	var prepared, sawDeadline atomic.Bool
	addr, handler := startUnaryServer(t, &unaryHooks{})
	cli := unaryClient(t, addr, &unaryHooks{
		prepareOnCaller: true,
		prepare: func(ctx context.Context, c *remote.UnaryCall) error {
			prepared.Store(true)
			if _, ok := ctx.Deadline(); ok {
				sawDeadline.Store(true)
			}
			return nil
		},
	})
	if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "caller"}); err != nil {
		t.Fatal(err)
	}
	if !prepared.Load() || !sawDeadline.Load() || handler.calls.Load() != 1 {
		t.Fatalf("prepare=%v deadline=%v calls=%d", prepared.Load(), sawDeadline.Load(), handler.calls.Load())
	}
}

func TestUnaryLifecyclePrepareOnCallerTimeout(t *testing.T) {
	entered := make(chan struct{})
	finished := make(chan remote.UnaryFailureStage, 1)
	addr, handler := startUnaryServer(t, &unaryHooks{})
	cli := unaryClient(t, addr, &unaryHooks{
		prepareOnCaller: true,
		prepare: func(ctx context.Context, c *remote.UnaryCall) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		},
		finish: func(ctx context.Context, c *remote.UnaryCall) error {
			if c.Err == nil || c.FailureStage != remote.UnaryFailurePrepare || c.Conn != nil {
				t.Errorf("bad prepare timeout: %+v", c)
			}
			finished <- c.FailureStage
			return nil
		},
	}, client.WithRPCTimeout(30*time.Millisecond))
	start := time.Now()
	if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "timeout"}); err == nil {
		t.Fatal("expected prepare timeout")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("prepare did not observe the attempt deadline: %v", elapsed)
	}
	<-entered
	select {
	case got := <-finished:
		if got != remote.UnaryFailurePrepare {
			t.Fatalf("failure stage = %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("finish missing")
	}
	if handler.calls.Load() != 0 {
		t.Fatal("prepare timeout started IO")
	}
}

func TestUnaryLifecycleNoReuse(t *testing.T) {
	var previous net.Conn
	var calls atomic.Int32
	addr, _ := startUnaryServer(t, &unaryHooks{})
	cli := unaryClient(t, addr, &unaryHooks{finish: func(ctx context.Context, c *remote.UnaryCall) error {
		if c.Conn == previous {
			t.Error("discarded connection reused")
		}
		previous = c.Conn
		calls.Add(1)
		rpcinfo.AsTaggable(c.Request.RPCInfo().To()).SetTag(rpcinfo.ConnResetTag, "1")
		return nil
	}})
	for i := 0; i < 2; i++ {
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "fresh"}); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("finish count")
	}
}

func TestUnaryLifecycleEarlyErrors(t *testing.T) {
	addr, _ := startUnaryServer(t, &unaryHooks{})
	for _, stage := range []string{"prepare", "marshal", "metadata", "connect"} {
		t.Run(stage, func(t *testing.T) {
			var finishes atomic.Int32
			failed := errors.New(stage)
			h := &unaryHooks{finish: func(ctx context.Context, c *remote.UnaryCall) error {
				finishes.Add(1)
				if c.Err == nil {
					t.Error("missing error")
				}
				want := map[string]remote.UnaryFailureStage{"prepare": remote.UnaryFailurePrepare, "marshal": remote.UnaryFailureSend, "connect": remote.UnaryFailureConnect}[stage]
				if c.FailureStage != want {
					t.Errorf("failure stage = %v, want %v", c.FailureStage, want)
				}
				return nil
			}}
			var opts []client.Option
			switch stage {
			case "prepare":
				h.prepare = func(context.Context, *remote.UnaryCall) error { return failed }
			case "marshal":
				opts = append(opts, client.WithPayloadCodec(&countingPayload{PayloadCodec: thriftcodec.NewThriftCodec(), err: failed}))
			case "metadata":
				opts = append(opts, client.WithMetaHandler(&unaryMeta{writeErr: failed}))
			}
			target := addr
			if stage == "connect" {
				target = "127.0.0.1:1"
			}
			cli := unaryClient(t, target, h, opts...)
			if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "error"}); err == nil {
				t.Fatal("expected error")
			}
			want := int32(0)
			if stage != "metadata" {
				want = 1
			}
			if finishes.Load() != want {
				t.Fatalf("finish = %d, want %d", finishes.Load(), want)
			}
		})
	}
}

type unaryOutbound func(context.Context, net.Conn, remote.Message) (context.Context, error)

func (f unaryOutbound) Write(ctx context.Context, conn net.Conn, m remote.Message) (context.Context, error) {
	return f(ctx, conn, m)
}

func TestUnaryLifecycleIOErrors(t *testing.T) {
	for _, stage := range []string{"outbound", "flush", "read"} {
		t.Run(stage, func(t *testing.T) {
			var sh unaryHooks
			if stage == "read" {
				sh.begin = func(ctx context.Context, c *remote.UnaryCall) error { return c.Conn.Close() }
			}
			addr, _ := startUnaryServer(t, &sh)
			finished := make(chan remote.UnaryFailureStage, 1)
			h := &unaryHooks{finish: func(ctx context.Context, c *remote.UnaryCall) error {
				if c.Err == nil {
					t.Error("missing IO error")
				}
				finished <- c.FailureStage
				return nil
			}}
			var opts []client.Option
			if stage != "read" {
				opts = append(opts, client.WithBoundHandler(unaryOutbound(func(ctx context.Context, conn net.Conn, m remote.Message) (context.Context, error) {
					if remote.UnaryCallFromContext(ctx).ConnectEnd.IsZero() {
						t.Error("outbound ran before connect")
					}
					if stage == "outbound" {
						return ctx, errors.New("outbound failed")
					}
					conn.Close()
					return ctx, nil
				})))
			}
			cli := unaryClient(t, addr, h, opts...)
			if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "error"}); err == nil {
				t.Fatal("expected IO error")
			}
			want := remote.UnaryFailureSend
			if stage == "read" {
				want = remote.UnaryFailureReceive
			}
			select {
			case got := <-finished:
				if got != want {
					t.Fatalf("stage = %v, want %v", got, want)
				}
			case <-time.After(time.Second):
				t.Fatal("finish missing")
			}
		})
	}
}

type failingFlush struct {
	remote.ByteBuffer
	err error
}

func (b failingFlush) Flush() error { return b.err }

type failingFlushTransport struct {
	trans.Extension
	err error
}

func (f failingFlushTransport) NewTransHandler(opt *remote.ServerOption) (remote.ServerTransHandler, error) {
	return trans.NewDefaultSvrTransHandler(opt, f)
}

func (f failingFlushTransport) NewWriteByteBuffer(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
	return failingFlush{f.Extension.NewWriteByteBuffer(ctx, conn, msg), f.err}
}

func TestUnaryLifecycleResponseErrors(t *testing.T) {
	flushErr := errors.New("injected flush error")
	for _, stage := range []string{"metadata", "response", "marshal", "encode", "flush"} {
		t.Run(stage, func(t *testing.T) {
			completed := make(chan remote.UnaryFailureStage, 1)
			sh := &unaryHooks{complete: func(ctx context.Context, c *remote.UnaryCall) error {
				if c.Err == nil {
					t.Error("missing server error")
				}
				if stage == "flush" {
					if !errors.Is(c.Err, flushErr) || c.WriteStart.IsZero() || c.WriteEnd.Before(c.WriteStart) {
						t.Errorf("failed flush: err=%v start=%v end=%v", c.Err, c.WriteStart, c.WriteEnd)
					}
				}
				completed <- c.FailureStage
				return nil
			}}
			var opts []server.Option
			switch stage {
			case "metadata":
				opts = append(opts, server.WithMetaHandler(&unaryMeta{writeErr: errors.New("server metadata")}))
			case "response":
				sh.response = func(context.Context, *remote.UnaryCall) error { return errors.New("server response") }
			case "marshal":
				opts = append(opts, server.WithPayloadCodec(&countingPayload{PayloadCodec: thriftcodec.NewThriftCodec(), err: errors.New("server marshal")}))
			case "encode":
				sh.response = func(ctx context.Context, c *remote.UnaryCall) error {
					remote.AccessHeaders(c.Response.TransInfo()).SetString("too-long", strings.Repeat("x", 1<<17))
					return nil
				}
			case "flush":
				opts = append(opts, server.WithTransHandlerFactory(failingFlushTransport{netpolltrans.NewNetpollConnExtension(), flushErr}))
			}
			addr, _ := startUnaryServer(t, sh, opts...)
			cli := unaryClient(t, addr, &unaryHooks{})
			if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "error"}); err == nil {
				t.Fatal("expected response error")
			}
			select {
			case got := <-completed:
				want := remote.UnaryFailureSend
				if stage == "response" {
					want = remote.UnaryFailurePrepare
				}
				if got != want {
					t.Fatalf("stage = %v", got)
				}
			case <-time.After(time.Second):
				t.Fatal("complete missing")
			}
		})
	}
}

func TestUnaryLifecycleRetry(t *testing.T) {
	addr, _ := startUnaryServer(t, &unaryHooks{})
	var prepares, finishes atomic.Int32
	h := &unaryHooks{
		prepare: func(ctx context.Context, c *remote.UnaryCall) error {
			n := prepares.Add(1)
			c.State = n
			if n == 1 {
				remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", "127.0.0.1:1", 1, nil))
			}
			return nil
		},
		finish: func(ctx context.Context, c *remote.UnaryCall) error {
			n := finishes.Add(1)
			if c.State != n {
				t.Errorf("attempt state %v, finish %v", c.State, n)
			}
			return nil
		},
	}
	p := retry.NewFailurePolicyWithResultRetry(retry.AllErrorRetry())
	p.WithMaxRetryTimes(1)
	cli := unaryClient(t, addr, h, client.WithFailureRetry(p))
	if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "retry"}); err != nil {
		t.Fatal(err)
	}
	if prepares.Load() != 2 || finishes.Load() != 2 {
		t.Fatal("attempts were not isolated")
	}
}

func TestUnaryLifecycleRejectProtocol(t *testing.T) {
	_, err := testservice.NewClient("unsupported", client.WithUnaryLifecycle(&unaryHooks{}), client.WithTransportProtocol(transport.GRPC))
	if !errors.Is(err, remote.ErrUnaryLifecycleProtocol) {
		t.Fatal(err)
	}
}

func TestUnaryLifecycleFramedClient(t *testing.T) {
	addr, _ := startUnaryServer(t, nil)
	cli := unaryClientWithProtocol(t, addr, &unaryHooks{}, transport.Framed)
	resp, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "framed"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message != "echo:framed" {
		t.Fatalf("response = %q", resp.Message)
	}
}

func TestUnaryLifecycleBusinessError(t *testing.T) {
	completed := make(chan remote.UnaryFailureStage, 1)
	addr, _ := startUnaryServer(t, &unaryHooks{complete: func(ctx context.Context, c *remote.UnaryCall) error { completed <- c.FailureStage; return nil }}, server.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, req, resp any) error { return errors.New("business failed") }
	}))
	cli := unaryClient(t, addr, &unaryHooks{})
	if _, err := cli.EchoPingPong(context.Background(), &kt.Request{}); err == nil {
		t.Fatal("expected business error")
	}
	if got := <-completed; got != remote.UnaryFailureBusiness {
		t.Fatalf("stage = %v", got)
	}
}

func TestUnaryLifecycleExceptionClassification(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		name := "valid"
		if malformed {
			name = "malformed"
		}
		t.Run(name, func(t *testing.T) {
			finished := make(chan remote.UnaryFailureStage, 1)
			sh := &unaryHooks{response: func(ctx context.Context, c *remote.UnaryCall) error {
				if c.ResponseWire.MessageType != uint32(remote.Exception) || c.Response.PayloadLen() != 0 {
					return errors.New("invalid exception wire information before encoding")
				}
				return nil
			}}
			addr, _ := startUnaryServer(t, sh, server.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
				return func(ctx context.Context, req, resp any) error {
					return remote.NewTransErrorWithMsg(remote.ProtocolError, "peer reported a protocol error")
				}
			}), server.WithPayloadCodec(&countingPayload{PayloadCodec: thriftcodec.NewThriftCodec(), malformedException: malformed}))
			cli := unaryClient(t, addr, &unaryHooks{finish: func(ctx context.Context, c *remote.UnaryCall) error {
				if c.Response.MessageType() != remote.Exception || c.ResponseWire.MessageType != uint32(remote.Exception) {
					t.Errorf("message type = %v, want Exception", c.Response.MessageType())
				}
				var application *thrift.ApplicationException
				if errors.As(c.Err, &application) == malformed {
					t.Errorf("unexpected decoded error type: %T: %v", c.Err, c.Err)
				}
				finished <- c.FailureStage
				return nil
			}})
			if _, err := cli.EchoPingPong(context.Background(), &kt.Request{}); err == nil {
				t.Fatal("expected exception error")
			}
			want := remote.UnaryFailureBusiness
			if malformed {
				want = remote.UnaryFailureReceive
			}
			select {
			case got := <-finished:
				if got != want {
					t.Fatalf("failure stage = %v, want %v", got, want)
				}
			case <-time.After(time.Second):
				t.Fatal("client finish missing")
			}
		})
	}
}

func BenchmarkUnaryLifecycleNetwork(b *testing.B) {
	for _, hooks := range []bool{false, true} {
		name := "direct"
		if hooks {
			name = "hooks"
		}
		b.Run(name, func(b *testing.B) {
			var sh *unaryHooks
			if hooks {
				sh = &unaryHooks{}
			}
			addr, _ := startUnaryServer(b, sh)
			var cli testservice.Client
			if hooks {
				cli = unaryClient(b, addr, &unaryHooks{})
			} else {
				var err error
				cli, err = testservice.NewClient("direct", client.WithHostPorts(addr), client.WithTransportProtocol(transport.TTHeaderFramed), client.WithRPCTimeout(time.Second))
				if err != nil {
					b.Fatal(err)
				}
			}
			req := &kt.Request{Message: "benchmark"}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := cli.EchoPingPong(context.Background(), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

type staticMeshResolver struct{ inst discovery.Instance }

func (r staticMeshResolver) Target(context.Context, rpcinfo.EndpointInfo) string { return "mesh" }
func (r staticMeshResolver) Resolve(context.Context, string) (discovery.Result, error) {
	return discovery.Result{Cacheable: true, CacheKey: "mesh", Instances: []discovery.Instance{r.inst}}, nil
}
func (r staticMeshResolver) Diff(string, discovery.Result, discovery.Result) (discovery.Change, bool) {
	return discovery.Change{}, false
}
func (r staticMeshResolver) Name() string { return "static-mesh" }

// TestUnaryLifecycleExplicitTargets verifies the explicit-target capture:
// client.WithHostPorts becomes FixedTargets, callopt.WithHostPort becomes
// ExplicitHostPort and wins over the fixed list, and mesh_proxy instances are
// never treated as explicit host:port targets.
func TestUnaryLifecycleExplicitTargets(t *testing.T) {
	addr, _ := startUnaryServer(t, &unaryHooks{})
	var fixed, explicit atomic.Value
	h := &unaryHooks{prepare: func(_ context.Context, c *remote.UnaryCall) error {
		fixed.Store(c.FixedTargets)
		explicit.Store(c.ExplicitHostPort)
		return nil
	}}

	// Client-level fixed targets.
	cli := unaryClientWithProtocol(t, addr, h, transport.TTHeaderFramed, client.WithHostPorts(addr))
	if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "fixed"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := fixed.Load().(string); got != addr {
		t.Fatalf("FixedTargets = %q, want %q", got, addr)
	}
	if got, _ := explicit.Load().(string); got != "" {
		t.Fatalf("ExplicitHostPort = %q, want empty", got)
	}

	// Per-call target wins over a dead client-level fixed list.
	cli = unaryClientWithProtocol(t, addr, h, transport.TTHeaderFramed, client.WithHostPorts("127.0.0.1:1"))
	ctx := client.NewCtxWithCallOptions(context.Background(), []callopt.Option{callopt.WithHostPort(addr)})
	if _, err := cli.EchoPingPong(ctx, &kt.Request{Message: "call"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := fixed.Load().(string); got != "127.0.0.1:1" {
		t.Fatalf("FixedTargets = %q", got)
	}
	if got, _ := explicit.Load().(string); got != addr {
		t.Fatalf("ExplicitHostPort = %q, want %q", got, addr)
	}

	// mesh_proxy instances must not be captured as explicit targets.
	mesh := discovery.NewInstance("mesh_proxy", "mesh-proxy:1", discovery.DefaultWeight, nil)
	meshCalls := new(atomic.Int32)
	cli = unaryClientWithProtocol(t, addr, h, transport.TTHeaderFramed, client.WithResolver(countingStaticResolver{name: "explicit-mesh-proxy", inst: mesh, calls: meshCalls}))
	if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "mesh"}); err != nil {
		t.Fatal(err)
	}
	if meshCalls.Load() == 0 {
		t.Fatal("custom mesh_proxy resolver was not invoked")
	}
	if got, _ := explicit.Load().(string); got != "" {
		t.Fatalf("mesh_proxy leaked into ExplicitHostPort: %q", got)
	}
}

type countingStaticResolver struct {
	name  string
	inst  discovery.Instance
	calls *atomic.Int32
}

func (r countingStaticResolver) Target(context.Context, rpcinfo.EndpointInfo) string {
	if r.name != "" {
		return r.name
	}
	return "counting-static"
}
func (r countingStaticResolver) Resolve(context.Context, string) (discovery.Result, error) {
	if r.calls != nil {
		r.calls.Add(1)
	}
	return discovery.Result{Cacheable: true, CacheKey: r.Name(), Instances: []discovery.Instance{r.inst}}, nil
}
func (r countingStaticResolver) Diff(string, discovery.Result, discovery.Result) (discovery.Change, bool) {
	return discovery.Change{}, false
}
func (r countingStaticResolver) Name() string {
	if r.name != "" {
		return r.name
	}
	return "counting-static"
}

type seqPicker struct {
	insts []discovery.Instance
	idx   *atomic.Int32
}

func (p seqPicker) Next(context.Context, interface{}) discovery.Instance {
	i := int(p.idx.Add(1) - 1)
	if i >= len(p.insts) {
		return p.insts[len(p.insts)-1]
	}
	return p.insts[i]
}

type seqBalancer struct {
	pickInst func(discovery.Result) discovery.Instance
}

func (b seqBalancer) GetPicker(res discovery.Result) loadbalance.Picker {
	return funcPicker(func() discovery.Instance { return b.pickInst(res) })
}
func (b seqBalancer) Name() string { return "seq-balancer" }

type funcPicker func() discovery.Instance

func (p funcPicker) Next(context.Context, interface{}) discovery.Instance { return p() }

type seqResolver struct {
	insts []discovery.Instance
	calls *atomic.Int32
}

func (r seqResolver) Target(context.Context, rpcinfo.EndpointInfo) string { return "seq" }
func (r seqResolver) Resolve(context.Context, string) (discovery.Result, error) {
	if r.calls != nil {
		r.calls.Add(1)
	}
	return discovery.Result{Cacheable: true, CacheKey: "seq", Instances: r.insts}, nil
}
func (r seqResolver) Diff(string, discovery.Result, discovery.Result) (discovery.Change, bool) {
	return discovery.Change{}, false
}
func (r seqResolver) Name() string { return "seq-resolver" }

type seqPickBalancer struct {
	idx *atomic.Int32
}

func (b seqPickBalancer) GetPicker(res discovery.Result) loadbalance.Picker {
	return seqPicker{insts: res.Instances, idx: b.idx}
}
func (b seqPickBalancer) Name() string { return "seq-pick-balancer" }

func TestUnaryLifecycleCustomResolverAndBalancer(t *testing.T) {
	addr, _ := startUnaryServer(t, &unaryHooks{})
	var fixed, explicit atomic.Value
	capture := func() *unaryHooks {
		return &unaryHooks{prepare: func(_ context.Context, c *remote.UnaryCall) error {
			fixed.Store(c.FixedTargets)
			explicit.Store(c.ExplicitHostPort)
			return nil
		}}
	}

	t.Run("custom_resolver", func(t *testing.T) {
		var calls atomic.Int32
		customAddr := "127.0.0.1:29001"
		r := countingStaticResolver{
			name:  "custom-resolver",
			inst:  discovery.NewInstance("tcp", customAddr, discovery.DefaultWeight, nil),
			calls: &calls,
		}
		cli := unaryClientWithProtocol(t, addr, capture(), transport.TTHeaderFramed, client.WithResolver(r))
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "r"}); err != nil {
			t.Fatal(err)
		}
		if calls.Load() == 0 {
			t.Fatal("custom resolver was not invoked")
		}
		if got, _ := explicit.Load().(string); got != customAddr {
			t.Fatalf("ExplicitHostPort = %q, want %q", got, customAddr)
		}
	})

	t.Run("combine_instance_not_explicit", func(t *testing.T) {
		r := countingStaticResolver{
			name: "combine-instance",
			inst: discovery.NewInstance("combine", "combine-proxy:1", discovery.DefaultWeight, nil),
		}
		cli := unaryClientWithProtocol(t, addr, capture(), transport.TTHeaderFramed, client.WithResolver(r))
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "combine"}); err != nil {
			t.Fatal(err)
		}
		if got, _ := explicit.Load().(string); got != "" {
			t.Fatalf("combine instance leaked into ExplicitHostPort: %q", got)
		}
	})

	t.Run("hostports_without_lb_keeps_fixed_targets", func(t *testing.T) {
		cli := unaryClientWithProtocol(t, addr, capture(), transport.TTHeaderFramed,
			client.WithHostPorts("127.0.0.1:29001", "127.0.0.1:29002"))
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "hp"}); err != nil {
			t.Fatal(err)
		}
		if got, _ := fixed.Load().(string); got != "127.0.0.1:29001,127.0.0.1:29002" {
			t.Fatalf("FixedTargets = %q", got)
		}
		if got, _ := explicit.Load().(string); got != "" {
			t.Fatalf("ExplicitHostPort = %q, want empty", got)
		}
	})

	t.Run("hostports_with_lb_runs_resolve", func(t *testing.T) {
		lb := seqBalancer{pickInst: func(res discovery.Result) discovery.Instance {
			if len(res.Instances) < 2 {
				return nil
			}
			return res.Instances[1]
		}}
		cli := unaryClientWithProtocol(t, addr, capture(), transport.TTHeaderFramed,
			client.WithHostPorts("127.0.0.1:29001", "127.0.0.1:29002"),
			client.WithLoadBalancer(lb))
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "hp-lb"}); err != nil {
			t.Fatal(err)
		}
		if got, _ := explicit.Load().(string); got != "127.0.0.1:29002" {
			t.Fatalf("ExplicitHostPort = %q, want 127.0.0.1:29002", got)
		}
	})

	t.Run("callopt_hostport_skips_resolve", func(t *testing.T) {
		var calls atomic.Int32
		r := countingStaticResolver{
			name:  "callopt-override",
			inst:  discovery.NewInstance("tcp", "127.0.0.1:29001", discovery.DefaultWeight, nil),
			calls: &calls,
		}
		cli := unaryClientWithProtocol(t, addr, capture(), transport.TTHeaderFramed, client.WithResolver(r))
		ctx := client.NewCtxWithCallOptions(context.Background(), []callopt.Option{callopt.WithHostPort("127.0.0.1:29009")})
		if _, err := cli.EchoPingPong(ctx, &kt.Request{Message: "override"}); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 0 {
			t.Fatalf("resolver invoked %d times despite callopt.WithHostPort", calls.Load())
		}
		if got, _ := explicit.Load().(string); got != "127.0.0.1:29009" {
			t.Fatalf("ExplicitHostPort = %q, want 127.0.0.1:29009", got)
		}
	})

	t.Run("resolver_then_hostports_wins", func(t *testing.T) {
		var calls atomic.Int32
		r := countingStaticResolver{
			name:  "resolver-then-hp",
			inst:  discovery.NewInstance("tcp", "127.0.0.1:29001", discovery.DefaultWeight, nil),
			calls: &calls,
		}
		cli := unaryClientWithProtocol(t, addr, capture(), transport.TTHeaderFramed,
			client.WithResolver(r),
			client.WithHostPorts("127.0.0.1:29005"))
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "r-then-hp"}); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 0 {
			t.Fatalf("overwritten resolver invoked %d times", calls.Load())
		}
		if got, _ := fixed.Load().(string); got != "127.0.0.1:29005" {
			t.Fatalf("FixedTargets = %q, want 127.0.0.1:29005", got)
		}
		if got, _ := explicit.Load().(string); got != "" {
			t.Fatalf("ExplicitHostPort = %q, want empty", got)
		}
	})

	t.Run("hostports_then_resolver_wins", func(t *testing.T) {
		var calls atomic.Int32
		r := countingStaticResolver{
			name:  "hp-then-resolver",
			inst:  discovery.NewInstance("tcp", "127.0.0.1:29007", discovery.DefaultWeight, nil),
			calls: &calls,
		}
		cli := unaryClientWithProtocol(t, addr, capture(), transport.TTHeaderFramed,
			client.WithHostPorts("127.0.0.1:29005"),
			client.WithResolver(r))
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "hp-then-r"}); err != nil {
			t.Fatal(err)
		}
		if calls.Load() == 0 {
			t.Fatal("custom resolver overriding WithHostPorts was not invoked")
		}
		if got, _ := explicit.Load().(string); got != "127.0.0.1:29007" {
			t.Fatalf("ExplicitHostPort = %q, want 127.0.0.1:29007", got)
		}
	})

	t.Run("resolve_retry_switches_target_across_attempts", func(t *testing.T) {
		var seq []string
		var mu sync.Mutex
		record := func(s string) {
			mu.Lock()
			seq = append(seq, s)
			mu.Unlock()
		}
		var attempt atomic.Int32
		var pickIdx atomic.Int32
		h := &unaryHooks{
			prepare: func(_ context.Context, c *remote.UnaryCall) error {
				n := attempt.Add(1)
				record("prepare:" + c.ExplicitHostPort)
				if n == 1 {
					return kerrors.ErrGetConnection
				}
				remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
				return nil
			},
		}
		r := seqResolver{insts: []discovery.Instance{
			discovery.NewInstance("tcp", "127.0.0.1:29011", discovery.DefaultWeight, nil),
			discovery.NewInstance("tcp", "127.0.0.1:29012", discovery.DefaultWeight, nil),
		}}
		cli, err := testservice.NewClient("meshlib.test",
			client.WithUnaryLifecycle(h),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(time.Second),
			client.WithResolver(r),
			client.WithLoadBalancer(seqPickBalancer{idx: &pickIdx}),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "retry"}); err != nil {
			t.Fatal(err)
		}
		want := "prepare:127.0.0.1:29011,prepare:127.0.0.1:29012"
		if got := strings.Join(seq, ","); got != want {
			t.Fatalf("attempt sequence = %q, want %q", got, want)
		}
	})

	t.Run("default_client_no_resolve_or_lbcache", func(t *testing.T) {
		var sawInstance atomic.Bool
		h := &unaryHooks{prepare: func(_ context.Context, c *remote.UnaryCall) error {
			if c.ExplicitHostPort != "" || c.FixedTargets != "" {
				sawInstance.Store(true)
			}
			remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
			return nil
		}}
		cli, err := testservice.NewClient("meshlib.test",
			client.WithUnaryLifecycle(h),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "default"}); err != nil {
			t.Fatal(err)
		}
		if sawInstance.Load() {
			t.Fatal("default proxyless client unexpectedly populated target fields")
		}
	})
}

// TestUnaryCallRecycleClearsTargets verifies a pooled UnaryCall never leaks the
// previous attempt's explicit targets into the next ordinary call.
func TestUnaryCallRecycleClearsTargets(t *testing.T) {
	call := remote.NewUnaryCall(nil)
	call.FixedTargets = "127.0.0.1:1"
	call.ExplicitHostPort = "127.0.0.1:2"
	call.Recycle()

	next := remote.NewUnaryCall(nil)
	defer next.Recycle()
	if next.FixedTargets != "" || next.ExplicitHostPort != "" {
		t.Fatalf("recycled call leaked targets: %q %q", next.FixedTargets, next.ExplicitHostPort)
	}
}

// governedTimeout is an unlocked client-level default RPC timeout (the governance
// path changes it in ClientPrepare without the lock bit).
type governedTimeout time.Duration

func (p governedTimeout) Timeouts(rpcinfo.RPCInfo) rpcinfo.Timeouts { return p }
func (p governedTimeout) RPCTimeout() time.Duration                 { return time.Duration(p) }
func (p governedTimeout) ConnectTimeout() time.Duration             { return time.Second }
func (p governedTimeout) ReadWriteTimeout() time.Duration           { return 0 }

func governedSlowServer(t testing.TB, delay time.Duration) string {
	t.Helper()
	var active sync.WaitGroup
	addr, _ := startUnaryServer(t, nil, server.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, req, resp interface{}) error {
			active.Add(1)
			defer active.Done()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			return next(ctx, req, resp)
		}
	}))
	// Registered after the server cleanup, so it runs first (LIFO): the slow
	// handler must finish before graceful shutdown starts.
	t.Cleanup(active.Wait)
	return addr
}

// governedSilentServer accepts and drains connections without ever answering, so a
// client-side timeout path can be exercised without a Kitex server whose
// shutdown would race with a still-running slow handler.
func governedSilentServer(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns sync.Map
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Store(conn, struct{}{})
			go func(c net.Conn) {
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		conns.Range(func(k, _ any) bool {
			_ = k.(net.Conn).Close()
			return true
		})
	})
	return ln.Addr().String()
}

func unaryClientUnlocked(t testing.TB, addr string, h *unaryHooks, timeout time.Duration, opts ...client.Option) testservice.Client {
	t.Helper()
	prepare := h.prepare
	h.prepare = func(ctx context.Context, c *remote.UnaryCall) error {
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
		if prepare != nil {
			return prepare(ctx, c)
		}
		return nil
	}
	base := []client.Option{
		client.WithUnaryLifecycle(h),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithTimeoutProvider(governedTimeout(timeout)),
	}
	cli, err := testservice.NewClient("meshlib.test", append(base, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return cli
}

// TestUnaryLifecycleGovernedTimeoutExtension pins the governed deadline rearm: a
// ClientPrepare that changes the unlocked RPC budget must move the attempt
// timer in both directions instead of only shrinking it.
func TestUnaryLifecycleGovernedTimeoutExtension(t *testing.T) {
	// 50 ms default extended to 3 s by prepare: a 120 ms server must succeed.
	addr := governedSlowServer(t, 120*time.Millisecond)
	h := &unaryHooks{prepareOnCaller: true, prepare: func(_ context.Context, c *remote.UnaryCall) error {
		return rpcinfo.AsMutableRPCConfig(c.Request.RPCInfo().Config()).SetRPCTimeout(3 * time.Second)
	}}
	res, err := unaryClientUnlocked(t, addr, h, 50*time.Millisecond).EchoPingPong(context.Background(), &kt.Request{Message: "extend"})
	if err != nil || res == nil || res.Message != "echo:extend" {
		t.Fatalf("governed extension: response=%v err=%v", res, err)
	}

	// 5 s default shrunk to 300 ms by prepare: a silent peer must time out.
	addr = governedSilentServer(t)
	h = &unaryHooks{prepareOnCaller: true, prepare: func(_ context.Context, c *remote.UnaryCall) error {
		return rpcinfo.AsMutableRPCConfig(c.Request.RPCInfo().Config()).SetRPCTimeout(300 * time.Millisecond)
	}}
	start := time.Now()
	_, err = unaryClientUnlocked(t, addr, h, 5*time.Second).EchoPingPong(context.Background(), &kt.Request{Message: "shrink"})
	spent := time.Since(start)
	if !errors.Is(err, kerrors.ErrRPCTimeout) {
		t.Fatalf("governed shrink: err=%v, want 103", err)
	}
	if spent < 250*time.Millisecond || spent > 550*time.Millisecond {
		t.Fatalf("governed shrink fired at %v, want about 300 ms", spent)
	}
}

func setFineGrainedTimeoutCodes(t *testing.T, enabled bool) {
	t.Helper()
	prev := rpctimeout.LoadGlobalNeedFineGrainedErrCode()
	if enabled {
		rpctimeout.EnableGlobalNeedFineGrainedErrCode()
	} else {
		rpctimeout.DisableGlobalNeedFineGrainedErrCode()
	}
	t.Cleanup(func() {
		if prev {
			rpctimeout.EnableGlobalNeedFineGrainedErrCode()
		} else {
			rpctimeout.DisableGlobalNeedFineGrainedErrCode()
		}
	})
}

// TestUnaryLifecycleTimeoutAttribution pins the non-Ring 123/124/103
// mapping on the prepare-on-caller workerless path.
func TestUnaryLifecycleTimeoutAttribution(t *testing.T) {
	setFineGrainedTimeoutCodes(t, true)
	addr := governedSilentServer(t)
	newCli := func(opts ...client.Option) testservice.Client {
		return unaryClientWithProtocol(t, addr, &unaryHooks{prepareOnCaller: true}, transport.TTHeaderFramed, opts...)
	}

	t.Run("parent cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(40*time.Millisecond, cancel)
		defer cancel()
		_, err := newCli().EchoPingPong(ctx, &kt.Request{Message: "cancel"})
		if !errors.Is(err, kerrors.ErrCanceledByBusiness) {
			t.Fatalf("parent cancel = %v, want 123", err)
		}
	})

	t.Run("parent deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		_, err := newCli().EchoPingPong(ctx, &kt.Request{Message: "deadline"})
		if !errors.Is(err, kerrors.ErrTimeoutByBusiness) || kerrors.IsTimeoutError(err) {
			t.Fatalf("parent deadline = %v, want 124 (not IsTimeoutError)", err)
		}
	})

	t.Run("rpc budget", func(t *testing.T) {
		_, err := newCli(client.WithRPCTimeout(40*time.Millisecond)).EchoPingPong(context.Background(), &kt.Request{Message: "budget"})
		if !errors.Is(err, kerrors.ErrRPCTimeout) || !kerrors.IsTimeoutError(err) {
			t.Fatalf("RPC budget = %v, want 103 (IsTimeoutError)", err)
		}
	})
}

func TestUnaryLifecycleTimeoutAttributionFineGrainedOff(t *testing.T) {
	setFineGrainedTimeoutCodes(t, false)
	addr := governedSilentServer(t)
	cli := unaryClientWithProtocol(t, addr, &unaryHooks{prepareOnCaller: true}, transport.TTHeaderFramed)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, cancel)
	defer cancel()
	_, err := cli.EchoPingPong(ctx, &kt.Request{Message: "cancel"})
	if !errors.Is(err, kerrors.ErrRPCTimeout) {
		t.Fatalf("fine-grained off parent cancel = %v, want 103", err)
	}
}

// TestUnaryLifecyclePrepareErrorAttribution pins the preparation-phase
// attribution on the non-Ring path: a real parent cancel/deadline and an
// exhausted attempt budget map to 123/124/103, while a handler's own
// context error with a live parent and unspent budget stays a local failure.
func TestUnaryLifecyclePrepareErrorAttribution(t *testing.T) {
	setFineGrainedTimeoutCodes(t, true)
	addr, handler := startUnaryServer(t, &unaryHooks{})
	blockingPrepare := func(ctx context.Context, _ *remote.UnaryCall) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ownFailure := func(t *testing.T, err error) {
		t.Helper()
		if kerrors.IsTimeoutError(err) || errors.Is(err, kerrors.ErrRPCTimeout) ||
			errors.Is(err, kerrors.ErrTimeoutByBusiness) || errors.Is(err, kerrors.ErrCanceledByBusiness) {
			t.Fatalf("handler-owned context error must stay a local failure: %v", err)
		}
	}
	cases := []struct {
		name    string
		prepare func(context.Context, *remote.UnaryCall) error
		parent  func() (context.Context, context.CancelFunc)
		timeout time.Duration
		check   func(*testing.T, error)
	}{
		{
			name:    "parent cancel",
			prepare: blockingPrepare,
			parent: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(30*time.Millisecond, cancel)
				return ctx, cancel
			},
			timeout: 2 * time.Second,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, kerrors.ErrCanceledByBusiness) {
					t.Fatalf("parent cancel during prepare = %v, want 123", err)
				}
			},
		},
		{
			name:    "parent deadline",
			prepare: blockingPrepare,
			parent: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 40*time.Millisecond)
			},
			timeout: 2 * time.Second,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, kerrors.ErrTimeoutByBusiness) || kerrors.IsTimeoutError(err) {
					t.Fatalf("parent deadline during prepare = %v, want 124 (not IsTimeoutError)", err)
				}
			},
		},
		{
			name:    "rpc budget",
			prepare: blockingPrepare,
			parent:  func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			timeout: 40 * time.Millisecond,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, kerrors.ErrRPCTimeout) || !kerrors.IsTimeoutError(err) {
					t.Fatalf("prepare budget = %v, want 103 (IsTimeoutError)", err)
				}
			},
		},
		{
			name: "handler own deadline",
			prepare: func(context.Context, *remote.UnaryCall) error {
				return context.DeadlineExceeded
			},
			parent:  func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			timeout: 2 * time.Second,
			check:   ownFailure,
		},
		{
			name: "handler own cancel",
			prepare: func(context.Context, *remote.UnaryCall) error {
				return context.Canceled
			},
			parent:  func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			timeout: 2 * time.Second,
			check:   ownFailure,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler.calls.Store(0)
			cli := unaryClient(t, addr, &unaryHooks{prepareOnCaller: true, prepare: tc.prepare},
				client.WithRPCTimeout(tc.timeout))
			parent, cancel := tc.parent()
			defer cancel()
			_, err := cli.EchoPingPong(parent, &kt.Request{Message: tc.name})
			tc.check(t, err)
			if handler.calls.Load() != 0 {
				t.Fatalf("%s deliveries = %d, want 0", tc.name, handler.calls.Load())
			}
		})
	}

	// The locked worker path prepares inside the timeout worker; a parent
	// cancel must still be attributed on the original parent (123), not as the
	// worker's own 103.
	t.Run("worker prepare parent cancel", func(t *testing.T) {
		handler.calls.Store(0)
		cli := unaryClient(t, addr, &unaryHooks{prepare: blockingPrepare}, client.WithRPCTimeout(5*time.Second))
		parent, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)
		defer cancel()
		ctx := client.NewCtxWithCallOptions(parent, []callopt.Option{callopt.WithRPCTimeout(5 * time.Second)})
		_, err := cli.EchoPingPong(ctx, &kt.Request{Message: "worker-cancel"})
		if !errors.Is(err, kerrors.ErrCanceledByBusiness) {
			t.Fatalf("worker prepare parent cancel = %v, want 123", err)
		}
		if handler.calls.Load() != 0 {
			t.Fatalf("worker prepare deliveries = %d, want 0", handler.calls.Load())
		}
	})
}

type derivedLifetimeKey struct{}

// derivedLifetimeMeta returns a short-deadline or canceled child context from
// WriteMeta and records what ReadMeta observes.
type derivedLifetimeMeta struct {
	key      any
	deadline time.Duration
	cancel   bool
	sawValue atomic.Value
	sawErr   atomic.Value
}

func (m *derivedLifetimeMeta) WriteMeta(ctx context.Context, _ remote.Message) (context.Context, error) {
	child, cancel := context.WithTimeout(ctx, m.deadline)
	if m.cancel {
		cancel()
	} else {
		time.AfterFunc(time.Second, cancel)
	}
	return context.WithValue(child, m.key, "kept"), nil
}

func (m *derivedLifetimeMeta) ReadMeta(ctx context.Context, _ remote.Message) (context.Context, error) {
	if v := ctx.Value(m.key); v != nil {
		m.sawValue.Store(v)
	}
	if err := ctx.Err(); err != nil {
		m.sawErr.Store(err.Error())
	}
	return ctx, nil
}

// TestUnaryLifecycleWriteMetaDerivedLifetime pins the prepare boundary: a
// WriteMeta child that expires (or is already canceled) before the I/O phase
// must not leak its lifetime, while its Value stays visible to ReadMeta.
func TestUnaryLifecycleWriteMetaDerivedLifetime(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{"derived deadline", false},
		{"canceled child", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, h := startUnaryServer(t, nil)
			meta := &derivedLifetimeMeta{
				key:      derivedLifetimeKey{},
				deadline: 10 * time.Millisecond,
				cancel:   tc.cancel,
			}
			hooks := &unaryHooks{prepare: func(ctx context.Context, c *remote.UnaryCall) error {
				time.Sleep(30 * time.Millisecond)
				return nil
			}}
			cli := unaryClient(t, addr, hooks, client.WithMetaHandler(meta))
			resp, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "derived"})
			if err != nil {
				t.Fatalf("%s cut the I/O phase: %v", tc.name, err)
			}
			if resp.Message != "echo:derived" {
				t.Fatalf("reply = %q", resp.Message)
			}
			if h.calls.Load() != 1 {
				t.Fatalf("deliveries = %d, want 1", h.calls.Load())
			}
			if v, _ := meta.sawValue.Load().(string); v != "kept" {
				t.Fatalf("ReadMeta lost the WriteMeta value: %q", v)
			}
			if v := meta.sawErr.Load(); v != nil {
				t.Fatalf("prepare leaked the derived lifetime: %v", v)
			}
		})
	}
}

type connectRetryHooks struct {
	unaryHooks
	badAddr, goodAddr string
	retries           atomic.Int32
}

func (h *connectRetryHooks) RetryConnect(_ context.Context, c *remote.UnaryCall, dialErr error) (bool, time.Duration, error) {
	if dialErr == nil || h.retries.Load() != 0 {
		return false, 0, nil
	}
	h.retries.Add(1)
	if to := remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()); to != nil {
		to.SetInstance(discovery.NewInstance("tcp", h.goodAddr, 1, nil))
	}
	return true, 0, nil
}

// TestUnaryLifecycleConnectRetry verifies the lifecycle dial retry loop clears
// the consumed dial error and redials the endpoint supplied by the lifecycle.
func TestUnaryLifecycleConnectRetry(t *testing.T) {
	addr, handler := startUnaryServer(t, &unaryHooks{})
	badLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	badAddr := badLn.Addr().String()
	_ = badLn.Close()
	h := &connectRetryHooks{badAddr: badAddr, goodAddr: addr}
	h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", badAddr, 1, nil))
		return nil
	}
	cli, err := testservice.NewClient("meshlib.test",
		client.WithUnaryLifecycle(h),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	res, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "retry"})
	if err != nil || res == nil || res.Message != "echo:retry" {
		t.Fatalf("retry call response=%v err=%v", res, err)
	}
	if got := h.retries.Load(); got != 1 {
		t.Fatalf("RetryConnect calls = %d, want 1", got)
	}
	if got := handler.calls.Load(); got != 1 {
		t.Fatalf("server deliveries = %d, want 1", got)
	}
}

type mappedFinishHooks struct {
	unaryHooks
	code int32
}

func (h *mappedFinishHooks) ClientFinish(_ context.Context, c *remote.UnaryCall) error {
	if c.Err == nil {
		return nil
	}
	return remote.NewTransErrorWithMsg(h.code, "error_code=1204 mapped sidecar timeout")
}

func (h *mappedFinishHooks) MapFinishError(_ context.Context, _ *remote.UnaryCall, original, finishErr error) error {
	if original == nil || finishErr == nil {
		return nil
	}
	return finishErr
}

func (h *mappedFinishHooks) PreferAttemptError(_ context.Context, err error) bool {
	te, ok := err.(*remote.TransError)
	return ok && te.TypeID() == 1204
}

// TestUnaryLifecycleMappedFinishError verifies MapFinishError replaces a
// transport timeout and PreferAttemptError keeps the mapped Sidecar code when
// the attempt timer fires while the caller parent is still live.
func TestUnaryLifecycleMappedFinishError(t *testing.T) {
	addr := governedSilentServer(t)
	h := &mappedFinishHooks{code: 1204}
	h.prepareOnCaller = true
	h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
		return nil
	}
	cli, err := testservice.NewClient("meshlib.test",
		client.WithUnaryLifecycle(h),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(40*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "mapped"})
	var te *remote.TransError
	if !errors.As(err, &te) || te.TypeID() != 1204 || !strings.HasPrefix(te.Error(), "error_code=1204 ") {
		t.Fatalf("mapped timeout error = %v, want TransError 1204", err)
	}
}

type checkoutLifecycle struct {
	*unaryHooks
	check func(*remote.UnaryCall) error
}

func (h *checkoutLifecycle) ClientCheckPeer(_ context.Context, c *remote.UnaryCall) error {
	return h.check(c)
}

func TestUnaryPeerRejectionBeforeEncodingOnPoolHit(t *testing.T) {
	addr, handler := startUnaryServer(t, nil)
	codec := &countingPayload{PayloadCodec: thriftcodec.NewThriftCodec()}
	var finishes atomic.Int32
	hooks := &unaryHooks{finish: func(_ context.Context, c *remote.UnaryCall) error {
		finishes.Add(1)
		return nil
	}}
	rejected := errors.New("peer rejected")
	var first uint64
	var checks atomic.Int32
	lifecycle := &checkoutLifecycle{unaryHooks: hooks, check: func(c *remote.UnaryCall) error {
		if c.Conn == nil || c.ConnID == 0 || !c.WriteStart.IsZero() {
			return errors.New("missing connection or already writing")
		}
		switch checks.Add(1) {
		case 1:
			first = c.ConnID
		case 2:
			if c.ConnID != first || !c.Reused {
				return errors.New("expected the first connection")
			}
			return rejected
		case 3:
			if c.ConnID == first || c.Reused {
				return errors.New("rejected connection returned to pool")
			}
		}
		return nil
	}}
	cli := unaryClient(t, addr, hooks, client.WithUnaryLifecycle(lifecycle), client.WithPayloadCodec(codec))
	for i := 0; i < 3; i++ {
		_, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "peer"})
		if i == 1 {
			if !errors.Is(err, rejected) {
				t.Fatalf("expected peer rejection, got %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if checks.Load() != 3 || finishes.Load() != 3 || codec.writes.Load() != 2 || handler.calls.Load() != 2 {
		t.Fatalf("checks=%d finishes=%d writes=%d calls=%d", checks.Load(), finishes.Load(), codec.writes.Load(), handler.calls.Load())
	}
}

// TestUnaryLifecycleWorkerHandlerCanceledNotMappedToTimeout ensures that when a
// worker-pooled attempt (!PrepareOnCaller) has a live parent and unexpired RPC
// budget, a context.Canceled error returned directly by the prepare/handler
// is not misclassified as ErrRPCTimeout.
func TestUnaryLifecycleWorkerHandlerCanceledNotMappedToTimeout(t *testing.T) {
	addr := governedSilentServer(t)
	h := &unaryHooks{
		prepareOnCaller: false,
		prepare: func(_ context.Context, c *remote.UnaryCall) error {
			remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
			return context.Canceled
		},
	}
	cli, err := testservice.NewClient("meshlib.test",
		client.WithUnaryLifecycle(h),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "canceled"})
	if !errors.Is(err, context.Canceled) || kerrors.IsTimeoutError(err) {
		t.Fatalf("worker handler context.Canceled mapped to %v, must not look like ErrRPCTimeout", err)
	}
}

type ringTestLifecycle struct {
	*unaryHooks
	invoke func(context.Context, rpcinfo.RPCInfo, *remote.UnaryCall, remote.Codec,
		[]remote.MetaHandler, []remote.StreamingMetaHandler, bool, remote.PayloadCodec) (bool, error)
}

func (r *ringTestLifecycle) InvokeRing(ctx context.Context, ri rpcinfo.RPCInfo, call *remote.UnaryCall,
	codec remote.Codec, metaHandlers []remote.MetaHandler,
	streamingMetaHandlers []remote.StreamingMetaHandler, shortConn bool,
	payloadCodec remote.PayloadCodec) (bool, error) {
	return r.invoke(ctx, ri, call, codec, metaHandlers, streamingMetaHandlers, shortConn, payloadCodec)
}

func TestUnaryLifecycleRingSkipsAttemptContextAndPreservesUnaryCallIsolation(t *testing.T) {
	outer := remote.NewUnaryCall(&unaryHooks{finish: func(context.Context, *remote.UnaryCall) error {
		return errors.New("outer call was finished by the inner client")
	}})
	defer outer.Recycle()
	outer.Started = true
	parent := context.WithValue(context.Background(), struct{ name string }{"trace"}, "outer-span")
	outerCtx := remote.WithUnaryCall(parent, outer)

	var invokes, finishes, prepares atomic.Int32
	hooks := &unaryHooks{
		prepare: func(context.Context, *remote.UnaryCall) error {
			prepares.Add(1)
			return nil
		},
		finish: func(ctx context.Context, call *remote.UnaryCall) error {
			finishes.Add(1)
			if call == outer || remote.UnaryCallFromContext(ctx) != call {
				return errors.New("ClientFinish observed the wrong UnaryCall")
			}
			if _, ok := ctx.(*remote.AttemptContext); ok {
				return errors.New("ring path built an AttemptContext")
			}
			if p, ok := ctx.(interface{ Parent() context.Context }); ok {
				parent := p.Parent()
				if parent == nil || parent.Value(struct{ name string }{"trace"}) != "outer-span" {
					return errors.New("ring context parent lost caller values")
				}
				if remote.UnaryCallFromContext(parent) == call {
					return errors.New("ring context parent exposed the inner UnaryCall")
				}
			} else {
				return errors.New("ring context did not expose its parent")
			}
			return nil
		},
	}
	lifecycle := &ringTestLifecycle{
		unaryHooks: hooks,
		invoke: func(ctx context.Context, ri rpcinfo.RPCInfo, call *remote.UnaryCall, codec remote.Codec,
			metaHandlers []remote.MetaHandler, streamingMetaHandlers []remote.StreamingMetaHandler,
			shortConn bool, payloadCodec remote.PayloadCodec) (bool, error) {
			invokes.Add(1)
			if call.Attempt != nil {
				t.Error("ring path allocated AttemptContext")
			}
			if _, ok := ctx.(*remote.AttemptContext); ok {
				t.Error("ring InvokeRing received AttemptContext")
			}
			if got := remote.UnaryCallFromContext(ctx); got != call || got == outer {
				t.Error("ring ctx resolved the outer UnaryCall instead of the inner call")
			}
			p, ok := ctx.(interface{ Parent() context.Context })
			if !ok || p.Parent() == nil || p.Parent().Value(struct{ name string }{"trace"}) != "outer-span" {
				t.Error("ring ctx parent did not preserve caller values")
			} else if remote.UnaryCallFromContext(p.Parent()) == call {
				t.Error("ring ctx parent exposed the inner UnaryCall")
			}
			if ctx.Value(struct{ name string }{"trace"}) != "outer-span" {
				t.Error("ring ctx lost parent values")
			}
			call.Started = true
			return true, nil
		},
	}
	cli, err := testservice.NewClient("meshlib.test",
		client.WithUnaryLifecycle(lifecycle),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.EchoPingPong(outerCtx, &kt.Request{Message: "ring"}); err != nil {
		t.Fatalf("ring call failed: %v", err)
	}
	if invokes.Load() != 1 || finishes.Load() != 1 || prepares.Load() != 0 {
		t.Fatalf("callbacks invoke=%d finish=%d prepare=%d", invokes.Load(), finishes.Load(), prepares.Load())
	}
	if outer.Finished || outer.Err != nil {
		t.Fatalf("outer call mutated: finished=%v err=%v", outer.Finished, outer.Err)
	}
}

func TestAttemptContextClosedOnHandedOff(t *testing.T) {
	addr, _ := startUnaryServer(t, nil)
	var captured *remote.AttemptContext
	hooks := &unaryHooks{
		prepareOnCaller: false,
		prepare: func(ctx context.Context, call *remote.UnaryCall) error {
			captured = call.Attempt
			return nil
		},
	}
	cli := unaryClient(t, addr, hooks)
	parent, cancel := context.WithCancel(context.Background())
	if _, err := cli.EchoPingPong(parent, &kt.Request{Message: "handoff"}); err != nil {
		t.Fatalf("call failed: %v", err)
	}
	if captured == nil {
		t.Fatal("expected non-nil AttemptContext on handed-off non-ring call")
	}
	done := captured.Done()
	if done == parent.Done() {
		t.Fatal("expected AttemptContext to be initialized before return")
	}
	cancel()
	// If actx.Close() ran, parentStop() detached captured from parent, so
	// canceling parent after return must not cancel captured's own channel.
	select {
	case <-done:
		t.Fatal("AttemptContext was not closed on handed-off return: parent cancel closed Done()")
	case <-time.After(20 * time.Millisecond):
	}
}
