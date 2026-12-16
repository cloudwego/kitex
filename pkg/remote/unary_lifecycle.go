package remote

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/internal"
	"github.com/cloudwego/kitex/pkg/remote/transmeta"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/pkg/utils"
	"github.com/cloudwego/kitex/transport"
)

var ErrUnaryLifecycleProtocol = errors.New("unary lifecycle requires TTHeader Thrift unary and the default codec")

// UsesSharedHeaders reports whether a configured unary lifecycle requires the native block.
func UsesSharedHeaders(h UnaryLifecycle) bool {
	s, ok := h.(interface{ UsesSharedHeaders() bool })
	return ok && s.UsesSharedHeaders()
}

// IsUnaryThrift reports whether the ordinary client uses Thrift call/reply
// semantics. gRPC has a separate metadata and stream lifecycle.
func IsUnaryThrift(ri rpcinfo.RPCInfo) bool {
	return ri != nil && ri.Config() != nil && ri.Config().PayloadCodec() == serviceinfo.Thrift &&
		ri.Config().TransportProtocol()&(transport.GRPC|transport.TTHeaderStreaming) == 0
}

// IsThriftApplicationException distinguishes a fully decoded exception from
// a bad envelope, a payload decode failure or an interrupted read.
func IsThriftApplicationException(resp Message, err error) bool {
	if err == nil || resp == nil || resp.MessageType() != Exception {
		return false
	}
	var app *thrift.ApplicationException
	return errors.As(err, &app)
}

type UnaryLifecycle interface {
	ClientPrepare(context.Context, *UnaryCall) error
	ClientFinish(context.Context, *UnaryCall) error
	ServerBegin(context.Context, *UnaryCall) error
	ServerResponse(context.Context, *UnaryCall) error
	ServerComplete(context.Context, *UnaryCall) error
}

// UnaryLifecyclePrepareOnCaller is an optional extension for lifecycles whose
// ClientPrepare is safe to run on the calling goroutine even when the RPC
// timeout is locked. Implementations must keep ClientPrepare context-aware:
// any work that can block must observe ctx.Done(), so the attempt deadline can
// cancel it. In exchange, the client runs preparation on the caller and uses
// the workerless timeout path instead of handing the whole attempt to the
// timeout worker.
type UnaryLifecyclePrepareOnCaller interface {
	PrepareOnCaller() bool
}

// UnaryTargetPreparer lets a lifecycle publish explicit targets before meta
// handlers encode the request. The regular proxy path merges callopt targets
// into the egress instance; a lifecycle skips that proxy, so it must restore
// the same dest-address header itself. The hook runs before WriteMeta on every
// attempt and must not overwrite a caller-provided target tag.
type UnaryTargetPreparer interface {
	PrepareUnaryTargets(context.Context, *UnaryCall)
}

type UnaryFailureStage uint8

const (
	UnaryFailureNone UnaryFailureStage = iota
	UnaryFailurePrepare
	UnaryFailureConnect
	UnaryFailureSend
	UnaryFailureReceive
	UnaryFailureBusiness
)

type UnaryCall struct {
	Request, Response               Message
	RequestWire, ResponseWire       UnaryWire
	State                           any
	Conn                            net.Conn
	ConnID                          uint64
	Attempt                         *AttemptContext
	Err                             error
	FailureStage                    UnaryFailureStage
	Begin, ConnectStart, ConnectEnd time.Time
	WriteStart, WriteEnd, ReadEnd   time.Time
	HandlerStart, HandlerEnd        time.Time
	Reused                          bool
	// ShortConnection is set by the client or ClientPrepare for this attempt.
	// A short request must neither borrow nor return an idle connection.
	ShortConnection bool
	// KeepOnError is provisional until the metadata callbacks finish.
	KeepOnError  bool
	MetaPrepared bool
	Started      bool
	Finished     bool
	// WriteDeferred means the transport owns the write result and completes
	// the lifecycle after the send resolves. The request epilogue must not
	// complete, recycle or reset this call.
	WriteDeferred bool
	// DeclaredProtocol is the client transport protocol from the original
	// config. ClientPrepare may change the effective wire protocol; the
	// response lifecycle check must use the declared protocol instead.
	DeclaredProtocol transport.Protocol
	// FixedTargets is the client-level explicit target list
	// (client.WithHostPorts). ExplicitHostPort is the per-call target
	// (callopt.WithHostPort) captured before any attempt rewrites ri.To().
	// Both are read-only during an attempt; the lifecycle publishes them as
	// the dest-address tag before meta handlers run.
	FixedTargets     string
	ExplicitHostPort string
	// PendingReuse holds a transport slot that ClientFinish found reusable.
	// Only OnMessage can confirm it after applying response metadata.
	PendingReuse interface{ Finish(reuse bool) }
	Lifecycle    UnaryLifecycle
	dialer       Dialer
}

type UnaryWire struct {
	Framed      bool
	SeqID       int32
	ProtocolID  uint16
	Flags       uint16
	MessageType uint32
}

var unaryCallPool = sync.Pool{New: func() any { return new(UnaryCall) }}

var unaryConnID uint64

func NextUnaryConnID() uint64 {
	return atomic.AddUint64(&unaryConnID, 1)
}

func NewUnaryCall(h UnaryLifecycle) *UnaryCall {
	c := unaryCallPool.Get().(*UnaryCall)
	c.Lifecycle = h
	c.Begin = time.Now()
	return c
}

func WithUnaryCall(ctx context.Context, c *UnaryCall) context.Context {
	return context.WithValue(ctx, internal.UnaryCallKey{}, c)
}

func UnaryCallFromContext(ctx context.Context) *UnaryCall {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(internal.UnaryCallKey{}).(*UnaryCall)
	return c
}

func (c *UnaryCall) Recycle() {
	// A panic or early return before OnMessage completed must drop the slot.
	c.FinishPendingReuse(false)
	*c = UnaryCall{}
	unaryCallPool.Put(c)
}

// FinishPendingReuse releases the slot exactly once, including during unwind.
func (c *UnaryCall) FinishPendingReuse(reuse bool) {
	if slot := c.PendingReuse; slot != nil {
		c.PendingReuse = nil
		slot.Finish(reuse)
	}
}

func (c *UnaryCall) FinishClient(ctx context.Context, err error) error {
	if !c.Started || c.Finished {
		return err
	}
	c.Finished, c.Err = true, err
	if e := c.Lifecycle.ClientFinish(ctx, c); err == nil {
		err = e
	}
	return err
}

func (c *UnaryCall) CompleteServer(ctx context.Context, err error) error {
	if !c.Started || c.Finished {
		return err
	}
	c.Finished = true
	if err != nil {
		c.Err = err
	}
	if e := c.Lifecycle.ServerComplete(ctx, c); err == nil {
		err = e
	}
	return err
}

func (c *UnaryCall) Dialer(d Dialer) Dialer {
	c.dialer = d
	c.Reused = true
	return c
}

func (c *UnaryCall) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	c.Reused = false
	return c.dialer.DialTimeout(network, address, timeout)
}

// CheckUnaryLifecycle validates the server-side lifecycle protocol. Servers
// accept the raw Thrift wires; see CheckUnaryLifecycleRole.
func CheckUnaryLifecycle(ri rpcinfo.RPCInfo) error {
	return CheckUnaryLifecycleRole(ri, Server)
}

// CheckUnaryLifecycleRole validates the protocol for the given message role.
// Server lifecycle accepts the raw Thrift wires (bare Framed and Buffered) so
// MeshLib ingress matches the sidecar. Client lifecycle accepts bare Framed so
// a Framed client can be wired to MeshLib egress; an explicit PurePayload
// client stays rejected because its declared wire has no header to drain.
func CheckUnaryLifecycleRole(ri rpcinfo.RPCInfo, role RPCRole) error {
	return CheckUnaryLifecycleRoleProtocol(ri, ri.Config().TransportProtocol(), role)
}

// CheckUnaryLifecycleRoleProtocol validates the given protocol for the message
// role. Callers that changed the effective wire protocol can pass the client's
// declared protocol here so the response decode keeps the original gate.
func CheckUnaryLifecycleRoleProtocol(ri rpcinfo.RPCInfo, tp transport.Protocol, role RPCRole) error {
	cfg := ri.Config()
	if tp == transport.TTHeaderFramed && cfg.PayloadCodec() == serviceinfo.Thrift {
		// Fast path for the default MeshLib lifecycle protocol.
		m := ri.Invocation().MethodInfo()
		if m == nil || (!m.OneWay() && m.StreamingMode() == serviceinfo.StreamingNone) {
			return nil
		}
		return ErrUnaryLifecycleProtocol
	}
	if err := CheckUnaryLifecycleConfig(cfg.PayloadCodec(), tp, role); err != nil {
		return err
	}
	m := ri.Invocation().MethodInfo()
	if m != nil && (m.OneWay() || m.StreamingMode() != serviceinfo.StreamingNone) {
		return ErrUnaryLifecycleProtocol
	}
	return nil
}

// CheckUnaryLifecycleConfig validates the client construction-time protocol
// surface: Thrift payload and a lifecycle-capable transport for the role.
func CheckUnaryLifecycleConfig(payloadCodec serviceinfo.PayloadCodec, tp transport.Protocol, role RPCRole) error {
	if payloadCodec != serviceinfo.Thrift || !unaryLifecycleTransportAllowed(tp, role) {
		return ErrUnaryLifecycleProtocol
	}
	return nil
}

func unaryLifecycleTransportAllowed(tp transport.Protocol, role RPCRole) bool {
	if tp == transport.TTHeader || tp == transport.TTHeaderFramed {
		return true
	}
	if role == Client {
		return tp == transport.Framed
	}
	// MeshLib ingress matches the sidecar: raw Framed and Buffered Thrift
	// requests reach the native lifecycle without a TTHeader.
	return tp == transport.Framed || tp == transport.PurePayload
}

func RefreshUnaryRPCInfo(msg Message, conn net.Conn) {
	ri := msg.RPCInfo()
	headers := Headers(msg)
	endpoint := ri.To()
	if msg.RPCRole() == Server {
		endpoint = ri.From()
	}
	addr := conn.RemoteAddr()
	changed := true
	if v := headers.String(transmeta.HeaderTransRemoteAddr); v != "" {
		if endpoint != nil {
			current := endpoint.Address()
			changed = current == nil || current.Network() != "tcp" || current.String() != v
		}
		if changed {
			addr = utils.NewNetAddr("tcp", v)
		}
	}
	if msg.RPCRole() == Server {
		if from := rpcinfo.AsMutableEndpointInfo(ri.From()); from != nil {
			if changed {
				from.SetAddress(addr)
			}
			// Raw Thrift ingress carries no TTHeader. The base meta handler
			// already filled From from the Thrift Base; keep it instead of
			// clearing it with the absent header values.
			if v := headers.Int(transmeta.FromService); v != "" {
				from.SetServiceName(v)
			}
			if v := headers.Int(transmeta.FromMethod); v != "" {
				from.SetMethod(v)
			}
		}
	} else if changed {
		if to := remoteinfo.AsRemoteInfo(ri.To()); to != nil {
			to.SetRemoteAddr(addr)
		}
	}
}
