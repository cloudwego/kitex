//go:build !proxyless

package remote

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/cloudwego/kitex/internal"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/remote/transmeta"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/pkg/utils"
	"github.com/cloudwego/kitex/transport"
)

func TestCheckUnaryLifecycleRole(t *testing.T) {
	cases := []struct {
		name    string
		tp      transport.Protocol
		role    RPCRole
		wantErr bool
	}{
		{name: "client-ttheader", tp: transport.TTHeader, role: Client},
		{name: "client-ttheader-framed", tp: transport.TTHeaderFramed, role: Client},
		{name: "client-framed", tp: transport.Framed, role: Client},
		{name: "client-pure-payload", tp: transport.PurePayload, role: Client, wantErr: true},
		{name: "client-grpc", tp: transport.GRPC, role: Client, wantErr: true},
		{name: "server-ttheader", tp: transport.TTHeader, role: Server},
		{name: "server-ttheader-framed", tp: transport.TTHeaderFramed, role: Server},
		{name: "server-framed", tp: transport.Framed, role: Server},
		{name: "server-pure-payload", tp: transport.PurePayload, role: Server},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := rpcinfo.NewRPCConfig()
			mutable := rpcinfo.AsMutableRPCConfig(cfg)
			mutable.SetPayloadCodec(serviceinfo.Thrift)
			mutable.SetTransportProtocol(tc.tp)
			ri := rpcinfo.NewRPCInfo(nil, nil, rpcinfo.NewInvocation("", ""), cfg, nil)
			defer rpcinfo.PutRPCInfo(ri)
			err := CheckUnaryLifecycleRole(ri, tc.role)
			if tc.wantErr {
				if !errors.Is(err, ErrUnaryLifecycleProtocol) {
					t.Fatalf("err = %v, want ErrUnaryLifecycleProtocol", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckUnaryLifecycleRoleProtocolUsesDeclared(t *testing.T) {
	cfg := rpcinfo.NewRPCConfig()
	mutable := rpcinfo.AsMutableRPCConfig(cfg)
	mutable.SetPayloadCodec(serviceinfo.Thrift)
	// The response decode may have rewritten the config to the effective wire
	// protocol; the declared TTHeader must still pass the client gate.
	mutable.SetTransportProtocol(transport.PurePayload)
	ri := rpcinfo.NewRPCInfo(nil, nil, rpcinfo.NewInvocation("", ""), cfg, nil)
	defer rpcinfo.PutRPCInfo(ri)
	if err := CheckUnaryLifecycleRoleProtocol(ri, transport.TTHeader, Client); err != nil {
		t.Fatal(err)
	}
	if err := CheckUnaryLifecycleRoleProtocol(ri, transport.PurePayload, Client); !errors.Is(err, ErrUnaryLifecycleProtocol) {
		t.Fatalf("declared PurePayload err = %v, want ErrUnaryLifecycleProtocol", err)
	}
}

type unaryAddressConn struct {
	net.Conn
	addr net.Addr
}

func (c unaryAddressConn) RemoteAddr() net.Addr { return c.addr }

type unaryAddressInstance struct {
	discovery.Instance
	addr    net.Addr
	updates int
}

func (i *unaryAddressInstance) Address() net.Addr { return i.addr }

func (i *unaryAddressInstance) RefreshInstanceWithAddr(addr net.Addr) discovery.Instance {
	i.addr = addr
	i.updates++
	return i
}

func TestRefreshUnaryRPCInfoAddress(t *testing.T) {
	for _, role := range []RPCRole{Client, Server} {
		name := "client"
		if role == Server {
			name = "server"
		}
		t.Run(name, func(t *testing.T) {
			initial := utils.NewNetAddr("tcp", "127.0.0.1:8000")
			peer := utils.NewNetAddr("tcp", "127.0.0.1:9000")
			conn := &unaryAddressConn{addr: peer}
			from := rpcinfo.NewEndpointInfo("before", "old-method", initial, nil)
			to := remoteinfo.NewRemoteInfo(&rpcinfo.EndpointBasicInfo{}, "")
			instance := &unaryAddressInstance{addr: initial}
			to.SetInstance(instance)
			ri := rpcinfo.NewRPCInfo(from, to, rpcinfo.NewInvocation("", ""), rpcinfo.NewRPCConfig(), nil)
			defer rpcinfo.PutRPCInfo(ri)
			msg := NewMessage(nil, ri, Call, role)
			defer RecycleMessage(msg)
			h := msg.TransInfo().TransStrInfo()
			h[transmeta.HeaderTransRemoteAddr] = initial.String()
			msg.TransInfo().TransIntInfo()[transmeta.FromService] = "after"
			msg.TransInfo().TransIntInfo()[transmeta.FromMethod] = "new-method"
			endpoint := rpcinfo.EndpointInfo(to)
			if role == Server {
				endpoint = from
			}
			if n := testing.AllocsPerRun(100, func() { RefreshUnaryRPCInfo(msg, conn) }); n != 0 {
				t.Errorf("unchanged address allocated %v objects per refresh", n)
			}
			if endpoint.Address() != initial || instance.updates != 0 {
				t.Fatal("unchanged address was replaced")
			}
			if role == Server && (from.ServiceName() != "after" || from.Method() != "new-method") {
				t.Fatal("address optimization skipped source metadata updates")
			}
			h[transmeta.HeaderTransRemoteAddr] = "127.0.0.1:8001"
			RefreshUnaryRPCInfo(msg, conn)
			if endpoint.Address().Network() != "tcp" || endpoint.Address().String() != h[transmeta.HeaderTransRemoteAddr] {
				t.Fatal("changed header address was not applied")
			}
			delete(h, transmeta.HeaderTransRemoteAddr)
			RefreshUnaryRPCInfo(msg, conn)
			if endpoint.Address() != peer || conn.RemoteAddr() != peer {
				t.Fatal("deleted address did not restore the real peer")
			}
		})
	}
}

func TestRefreshUnaryRPCInfoKeepsBaseCaller(t *testing.T) {
	initial := utils.NewNetAddr("tcp", "127.0.0.1:8000")
	peer := utils.NewNetAddr("tcp", "127.0.0.1:9000")
	conn := &unaryAddressConn{addr: peer}
	// The base meta handler fills From from the Thrift Base before the
	// lifecycle runs. A raw request has no TTHeader to refresh it from.
	from := rpcinfo.NewEndpointInfo("base.caller", "", initial, nil)
	ri := rpcinfo.NewRPCInfo(from, nil, rpcinfo.NewInvocation("", ""), rpcinfo.NewRPCConfig(), nil)
	defer rpcinfo.PutRPCInfo(ri)
	msg := NewMessage(nil, ri, Call, Server)
	defer RecycleMessage(msg)
	RefreshUnaryRPCInfo(msg, conn)
	if got := from.ServiceName(); got != "base.caller" {
		t.Fatalf("From service = %q, want the base caller", got)
	}
	if from.Address() != peer {
		t.Fatalf("From address = %v, want %v", from.Address(), peer)
	}
}

func TestCorrectUnaryRPCInfoAppliesFinalSharedValues(t *testing.T) {
	initial := utils.NewNetAddr("tcp", "127.0.0.1:8000")
	peer := utils.NewNetAddr("tcp", "127.0.0.1:9000")
	conn := &unaryAddressConn{addr: peer}
	from := rpcinfo.NewEndpointInfo("before.caller", "From", initial, nil)
	ri := rpcinfo.NewRPCInfo(from, nil, rpcinfo.NewInvocation("", ""), rpcinfo.NewRPCConfig(), nil)
	defer rpcinfo.PutRPCInfo(ri)
	msg := NewMessageWithSharedHeaders(nil, ri, Call, Server, true)
	defer RecycleMessage(msg)
	h := Headers(msg)

	// An in-place rewrite with an empty journal must still reach RPCInfo.
	h.SetInt(transmeta.FromService, "after.caller")
	h.SetInt(transmeta.FromMethod, "After")
	h.SetString(transmeta.HeaderTransRemoteAddr, "127.0.0.1:8082")
	CorrectUnaryRPCInfo(msg, conn, 0, false)
	if from.ServiceName() != "after.caller" || from.Method() != "After" {
		t.Fatalf("From = %s/%s, want after.caller/After", from.ServiceName(), from.Method())
	}
	if got := from.Address().String(); got != "127.0.0.1:8082" {
		t.Fatalf("From address = %s, want the rewritten rip", got)
	}

	// A deleted entry clears the value the decoder prefilled; a missing rip
	// falls back to the real peer.
	h.DeleteInt(transmeta.FromService)
	h.DeleteInt(transmeta.FromMethod)
	h.DeleteString(transmeta.HeaderTransRemoteAddr)
	CorrectUnaryRPCInfo(msg, conn, 0, false)
	if from.ServiceName() != "" || from.Method() != "" {
		t.Fatalf("From = %q/%q, want cleared fields", from.ServiceName(), from.Method())
	}
	if from.Address() != peer {
		t.Fatalf("From address = %v, want the connection peer", from.Address())
	}

	// A present empty value clears the same way a deleted entry does.
	h.SetInt(transmeta.FromService, "after.caller")
	CorrectUnaryRPCInfo(msg, conn, 0, false)
	h.SetInt(transmeta.FromService, "")
	CorrectUnaryRPCInfo(msg, conn, 0, false)
	if from.ServiceName() != "" {
		t.Fatalf("From service = %q, want empty", from.ServiceName())
	}

	// A final rip equal to the real peer reuses the connection's cached
	// address object instead of allocating another equal NetAddr.
	wireAddr := utils.NewNetAddr("tcp", peer.String())
	_ = rpcinfo.AsMutableEndpointInfo(from).SetAddress(wireAddr)
	h.SetString(transmeta.HeaderTransRemoteAddr, peer.String())
	CorrectUnaryRPCInfo(msg, conn, 0, false)
	if from.Address() != peer {
		t.Fatalf("From address = %v, want the cached peer object", from.Address())
	}
}

func TestCorrectUnaryRPCInfoHonorsChangeMask(t *testing.T) {
	initial := utils.NewNetAddr("tcp", "127.0.0.1:8000")
	peer := utils.NewNetAddr("tcp", "127.0.0.1:9000")
	conn := &unaryAddressConn{addr: peer}
	from := rpcinfo.NewEndpointInfo("before.caller", "From", initial, nil)
	ri := rpcinfo.NewRPCInfo(from, nil, rpcinfo.NewInvocation("", ""), rpcinfo.NewRPCConfig(), nil)
	defer rpcinfo.PutRPCInfo(ri)
	msg := NewMessageWithSharedHeaders(nil, ri, Call, Server, true)
	defer RecycleMessage(msg)
	h := Headers(msg)
	h.SetInt(transmeta.FromService, "after.caller")
	h.SetInt(transmeta.FromMethod, "After")
	h.SetString(transmeta.HeaderTransRemoteAddr, "127.0.0.1:8082")

	// A known mask without bits means the native phase committed no request
	// write, so the early fields keep their decoded values.
	CorrectUnaryRPCInfo(msg, conn, 0, true)
	if from.ServiceName() != "before.caller" || from.Method() != "From" || from.Address() != initial {
		t.Fatalf("masked no-op changed From: %s/%s/%v", from.ServiceName(), from.Method(), from.Address())
	}

	// Only the field the mask reports is read from the final block.
	CorrectUnaryRPCInfo(msg, conn, HeaderChangedFromService, true)
	if from.ServiceName() != "after.caller" {
		t.Fatalf("From service = %q, want after.caller", from.ServiceName())
	}
	if from.Method() != "From" || from.Address() != initial {
		t.Fatalf("unreported fields changed: %s/%v", from.Method(), from.Address())
	}

	CorrectUnaryRPCInfo(msg, conn, HeaderChangedFromMethod|HeaderChangedRemoteAddr, true)
	if from.Method() != "After" || from.Address().String() != "127.0.0.1:8082" {
		t.Fatalf("masked fields not applied: %s/%v", from.Method(), from.Address())
	}
}

func TestUnaryCallContextIsolatedAfterRecycle(t *testing.T) {
	type parentKey struct{}
	deadline := time.Now().Add(time.Hour)
	parentA, cancelA := context.WithDeadline(context.WithValue(context.Background(), parentKey{}, "A"), deadline)
	callA := NewUnaryCall(nil)
	ctxA := WithUnaryCall(parentA, callA)
	if got := UnaryCallFromContext(ctxA); got != callA {
		t.Fatal("context did not resolve its own call")
	}
	// An asynchronous observer of the retained context must see the original
	// parent value, deadline and cancellation, not the next request's call.
	observed := make(chan error, 1)
	go func() {
		if got := ctxA.Value(parentKey{}); got != "A" {
			observed <- fmt.Errorf("async parent value = %v, want A", got)
			return
		}
		if got, ok := ctxA.Deadline(); !ok || !got.Equal(deadline) {
			observed <- fmt.Errorf("async deadline = %v/%v, want %v", got, ok, deadline)
			return
		}
		observed <- nil
	}()
	cancelA()
	callA.Recycle()

	parentB := context.WithValue(context.Background(), parentKey{}, "B")
	callB := NewUnaryCall(nil)
	ctxB := WithUnaryCall(parentB, callB)

	// The retained A context keeps its parent chain and cancellation, and it
	// must not resolve the pooled call now used by B.
	if got := ctxA.Value(parentKey{}); got != "A" {
		t.Fatalf("retained parent value = %v, want A", got)
	}
	if !errors.Is(ctxA.Err(), context.Canceled) {
		t.Fatalf("retained Err = %v, want context.Canceled", ctxA.Err())
	}
	if got := UnaryCallFromContext(ctxA); got != nil {
		t.Fatalf("retained context resolved a call: %p", got)
	}
	if got := UnaryCallFromContext(ctxB); got != callB {
		t.Fatal("B context did not resolve its own call")
	}
	if got := ctxB.Value(parentKey{}); got != "B" {
		t.Fatalf("B parent value = %v", got)
	}
	callB.Recycle()
	if got := UnaryCallFromContext(ctxB); got != nil {
		t.Fatalf("B context resolved a call after recycle: %p", got)
	}
	if err := <-observed; err != nil {
		t.Fatal(err)
	}
}

func TestCorrectUnaryRPCInfoAddressAllocations(t *testing.T) {
	peer := utils.NewNetAddr("tcp", "127.0.0.1:9000")
	conn := &unaryAddressConn{addr: peer}
	from := rpcinfo.NewEndpointInfo("caller", "Method", utils.NewNetAddr("tcp", "127.0.0.1:9000"), nil)
	ri := rpcinfo.NewRPCInfo(from, nil, rpcinfo.NewInvocation("", ""), rpcinfo.NewRPCConfig(), nil)
	defer rpcinfo.PutRPCInfo(ri)
	msg := NewMessageWithSharedHeaders(nil, ri, Call, Server, true)
	defer RecycleMessage(msg)
	h := Headers(msg)

	// The final rip equals the real peer: reuse the connection's cached
	// address object without allocating an owned string.
	h.SetString(transmeta.HeaderTransRemoteAddr, peer.String())
	if n := testing.AllocsPerRun(100, func() {
		CorrectUnaryRPCInfo(msg, conn, HeaderChangedRemoteAddr, true)
	}); n != 0 {
		t.Fatalf("peer-equal rip allocated %v objects per call", n)
	}

	// The final rip equals the current address: keep it without allocating.
	current := utils.NewNetAddr("tcp", "127.0.0.1:8082")
	h.SetString(transmeta.HeaderTransRemoteAddr, current.String())
	_ = rpcinfo.AsMutableEndpointInfo(from).SetAddress(current)
	if n := testing.AllocsPerRun(100, func() {
		CorrectUnaryRPCInfo(msg, conn, HeaderChangedRemoteAddr, true)
	}); n != 0 {
		t.Fatalf("current-equal rip allocated %v objects per call", n)
	}
}

func TestRefreshUnaryRPCInfoClonesBorrowedRemoteAddr(t *testing.T) {
	for _, role := range []RPCRole{Client, Server} {
		name := "client"
		if role == Server {
			name = "server"
		}
		t.Run(name, func(t *testing.T) {
			initial := utils.NewNetAddr("tcp", "127.0.0.1:8000")
			peer := utils.NewNetAddr("tcp", "127.0.0.1:9000")
			conn := &unaryAddressConn{addr: peer}
			from := rpcinfo.NewEndpointInfo("before", "old-method", initial, nil)
			to := remoteinfo.NewRemoteInfo(&rpcinfo.EndpointBasicInfo{}, "")
			to.SetInstance(&unaryAddressInstance{addr: initial})
			ri := rpcinfo.NewRPCInfo(from, to, rpcinfo.NewInvocation("", ""), rpcinfo.NewRPCConfig(), nil)
			defer rpcinfo.PutRPCInfo(ri)

			msg := NewMessageWithSharedHeaders(nil, ri, Call, role, true)
			Headers(msg).SetString(transmeta.HeaderTransRemoteAddr, "10.0.0.11:8888")
			RefreshUnaryRPCInfo(msg, conn)
			endpoint := rpcinfo.EndpointInfo(to)
			if role == Server {
				endpoint = from
			}
			if got := endpoint.Address().String(); got != "10.0.0.11:8888" {
				RecycleMessage(msg)
				t.Fatalf("initial refreshed addr = %q, want 10.0.0.11:8888", got)
			}
			// Recycle and reuse the shared header block so its backing bytes are overwritten.
			RecycleMessage(msg)
			msg2 := NewMessageWithSharedHeaders(nil, ri, Call, role, true)
			defer RecycleMessage(msg2)
			Headers(msg2).SetString(transmeta.HeaderTransRemoteAddr, "192.168.99.99:7777")
			if got := endpoint.Address().String(); got != "10.0.0.11:8888" {
				t.Fatalf("refreshed addr mutated after recycle/overwrite: got %q, want 10.0.0.11:8888", got)
			}
		})
	}
}

func TestUnaryCallContextUnwrapHelpers(t *testing.T) {
	if !IsUnaryCallContextKey(internal.UnaryCallKey{}) {
		t.Fatal("IsUnaryCallContextKey returned false for internal.UnaryCallKey")
	}
	if IsUnaryCallContextKey(struct{}{}) {
		t.Fatal("IsUnaryCallContextKey returned true for unrelated key")
	}
	if p, ok := UnwrapUnaryCallParent(context.Background()); ok || p != nil {
		t.Fatalf("UnwrapUnaryCallParent(Background) = (%v, %v), want (nil, false)", p, ok)
	}
	call := NewUnaryCall(nil)
	parent := context.Background()
	uc := WithUnaryCall(parent, call)
	if p, ok := UnwrapUnaryCallParent(uc); !ok || p != parent {
		t.Fatalf("UnwrapUnaryCallParent(unaryCallContext) = (%v, %v), want (%v, true)", p, ok, parent)
	}
	if p, ok := UnwrapServerFrameworkContext(uc); !ok || p != parent {
		t.Fatalf("UnwrapServerFrameworkContext(unaryCallContext) = (%v, %v), want (%v, true)", p, ok, parent)
	}
	nilParentUC := &unaryCallContext{call: call}
	if p, ok := UnwrapUnaryCallParent(nilParentUC); ok || p != nil {
		t.Fatalf("UnwrapUnaryCallParent(nil parent) = (%v, %v), want (nil, false)", p, ok)
	}
	if p, ok := UnwrapServerFrameworkContext(nilParentUC); !ok || p != context.Background() {
		t.Fatalf("UnwrapServerFrameworkContext(nil parent) = (%v, %v), want (Background, true)", p, ok)
	}
	ac := NewAttemptContext(parent, call, 0)
	if p, ok := UnwrapUnaryCallParent(ac); ok || p != nil {
		t.Fatalf("UnwrapUnaryCallParent(AttemptContext) = (%v, %v), want (nil, false)", p, ok)
	}
	if p, ok := UnwrapServerFrameworkContext(ac); ok || p != ac {
		t.Fatalf("UnwrapServerFrameworkContext(AttemptContext) = (%v, %v), want (ac, false)", p, ok)
	}
}
