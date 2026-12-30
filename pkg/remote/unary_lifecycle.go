package remote

import (
	"context"
	"errors"
	"net"
	"strings"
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

// UnaryPeerChecker runs once after a successful checkout and before any
// outbound handler or encoding. Rejection must not enter the dial retry loop.
type UnaryPeerChecker interface {
	ClientCheckPeer(context.Context, *UnaryCall) error
}

type UnaryLifecycle interface {
	ClientPrepare(context.Context, *UnaryCall) error
	ClientFinish(context.Context, *UnaryCall) error
	ServerBegin(context.Context, *UnaryCall) error
	ServerResponse(context.Context, *UnaryCall) error
	ServerComplete(context.Context, *UnaryCall) error
}

type UnaryIngressPreDecode interface {
	HasPreDecode(call *UnaryCall) bool
	ServerPreDecode(ctx context.Context, call *UnaryCall) (replaceBody []byte, skipDecode bool, err error)
}

type PayloadReplacer interface {
	ReplacePayload(body []byte)
}

type UnaryPayloadHeaderPeeker interface {
	PeekUnaryRequestHeader(ctx context.Context, msg Message, in ByteBuffer) (ok bool, err error)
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

// UnaryLifecycleDefaultTimeout provides a fallback budget when the configured
// RPC timeout is nonpositive, including a locked zero. It does not overwrite the
// caller's config. A positive configured or governed timeout always wins.
type UnaryLifecycleDefaultTimeout interface {
	DefaultUnaryRPCTimeout() time.Duration
}

// UnaryTargetPreparer lets a lifecycle publish explicit targets before meta
// handlers encode the request. The regular proxy path merges callopt targets
// into the egress instance; a lifecycle skips that proxy, so it must restore
// the same dest-address header itself. The hook runs before WriteMeta on every
// attempt and must not overwrite a caller-provided target tag.
type UnaryTargetPreparer interface {
	PrepareUnaryTargets(context.Context, *UnaryCall)
}

// UnaryErrorReplyDecorator is an optional extension for lifecycles that need
// to add transport-visible headers to an exception reply built by the server
// transport. It mirrors the sidecar's ingress exception metadata (sc, mct,
// mtt, rip) without making the transport aware of mesh header names.
type UnaryErrorReplyDecorator interface {
	DecorateErrorReply(ctx context.Context, call *UnaryCall, msg Message, err error)
}

// UnaryReadErrorMapper is an optional extension that maps a read/decode error
// to the transport exception the sidecar would send. Returning nil keeps the
// default close-without-reply behavior.
type UnaryReadErrorMapper interface {
	MapReadError(ctx context.Context, call *UnaryCall, err error) *TransError
}

// UnaryFinishErrorMapper lets a lifecycle replace the original attempt error
// after ClientFinish observed the terminal outcome (for example with the bm3
// Sidecar TransError produced by EgressFinish). Returning nil keeps the
// original error (or the ClientFinish error when the original was nil).
type UnaryFinishErrorMapper interface {
	MapFinishError(ctx context.Context, call *UnaryCall, original, finishErr error) error
}

// UnaryConnectRetrier lets a lifecycle execute a transparent reconnect against
// another endpoint after a dial failure. It returns retry=true with the
// backoff delay when another attempt should be made; otherwise err is the
// terminal outcome (nil keeps the original dial error).
type UnaryConnectRetrier interface {
	RetryConnect(ctx context.Context, call *UnaryCall, err error) (retry bool, delay time.Duration, finalErr error)
}

// UnaryDeferredConnectRetrier lets a lifecycle choose the next endpoint after
// backoff. Both methods are required so older lifecycles and clients can keep
// using RetryConnect. RetryConnectDeferred replaces RetryConnect for a failed
// dial. On retry, the client waits, then calls ResumeConnect even for zero
// delay. ResumeConnect can request another wait without consuming a dial,
// return an error to stop, or return false and nil to dial the selected target.
type UnaryDeferredConnectRetrier interface {
	UnaryConnectRetrier
	RetryConnectDeferred(ctx context.Context, call *UnaryCall, err error) (retry bool, delay time.Duration, finalErr error)
	ResumeConnect(ctx context.Context, call *UnaryCall) (wait bool, delay time.Duration, err error)
}

// UnaryAttemptErrorPreference lets a lifecycle preserve a mapped Sidecar
// timeout/transport error when the attempt timer also fired while the caller's
// parent context is still live (for example an RPC-budget timeout mapped to
// 1204 instead of Kitex's generic 103).
type UnaryAttemptErrorPreference interface {
	PreferAttemptError(ctx context.Context, err error) bool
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

// UnaryMetaHandlersKind values cache whether the client's MetaHandlers and
// StreamingMetaHandlers are all non-blocking, computed once at endpoint setup
// so hot paths like InvokeRing avoid per-RPC interface assertions.
const (
	UnaryMetaHandlersUnknown uint8 = iota
	UnaryMetaHandlersNonBlocking
	UnaryMetaHandlersBlocking
)

type UnaryCall struct {
	Request, Response         Message
	RequestWire, ResponseWire UnaryWire
	State                     any
	Conn                      net.Conn
	ConnID                    uint64
	Attempt                   *AttemptContext
	Err                       error
	// ChangedFields reports which early request-header fields the native
	// ingress phase may have rewritten. It is only meaningful when
	// ChangedFieldsKnown is true; an older SO does not report the mask.
	ChangedFields      HeaderChangeMask
	ChangedFieldsKnown bool
	// GovernedRPCTimeout holds a per-call timeout discovered during
	// ClientPrepare when the configured RPC timeout is nonpositive (including
	// a locked zero). When positive, the unary client prefers it over the
	// static UnaryLifecycleDefaultTimeout fallback without mutating a locked
	// RPCConfig.
	GovernedRPCTimeout time.Duration
	// FusedBegin is set when the transport already parsed TTHeader and ran
	// ingress BEGIN natively. ServerBegin then skips the CGO begin call and
	// applies this result instead. fusedBegin backs the pointer so the pooled
	// call does not allocate per request.
	FusedBegin                      *FusedBeginState
	fusedBegin                      FusedBeginState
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
	// MetaHandlersKind carries the endpoint-level non-blocking classification
	// (UnaryMetaHandlersUnknown/NonBlocking/Blocking).
	MetaHandlersKind uint8
	// RequestWirePrepared/ResponseWirePrepared report that PrepareUnaryWire
	// already validated this side's wire for the current message. The default
	// codec skips the duplicate call in Encode when the recomputed wire is
	// identical.
	RequestWirePrepared  bool
	ResponseWirePrepared bool
	RequestWireProtocol  transport.Protocol
	ResponseWireProtocol transport.Protocol
	Started              bool
	Finished             bool
	RequestHeaderPeeked  bool
	RequestBodyReplaced  bool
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
	// ConnReuse caches conn.(UnaryConnReuse) captured on OnRead so
	// deferred completion/recycle avoids re-asserting net.Conn.
	ConnReuse       UnaryConnReuse
	ConnInlineReuse UnaryConnInlineReuse
	dialer          Dialer
	// ctxCarrier backs the context.Context returned by WithUnaryCall. It is a
	// per-request node so an old context keeps its immutable parent chain
	// after the pooled call is recycled and reused.
	ctxCarrier *unaryCallContext
}

// DeferredWriteFlusher is implemented by write buffers (such as ingressio's)
// that complete a governed unary call after the transport write finishes
// without allocating a per-request completion closure.
type DeferredWriteFlusher interface {
	FlushDeferredWrite(DeferredWriteCompleter, context.Context, net.Conn, *UnaryCall) (bool, error)
}

type unaryCallValueProvider interface {
	UnaryCallValue() *UnaryCall
}

// unaryCallContext resolves the call in O(1) and delegates everything else to
// the parent chain. The parent is fixed at construction; active is cleared on
// Recycle so an async observer cannot resolve the next request's call through
// a context retained from an earlier one.
type unaryCallContext struct {
	call   *UnaryCall
	parent context.Context
	active atomic.Bool
}

// Deadline implements context.Context.
func (u *unaryCallContext) Deadline() (time.Time, bool) {
	if u.parent == nil {
		return time.Time{}, false
	}
	return u.parent.Deadline()
}

// Done implements context.Context.
func (u *unaryCallContext) Done() <-chan struct{} {
	if u.parent == nil {
		return nil
	}
	return u.parent.Done()
}

// Err implements context.Context.
func (u *unaryCallContext) Err() error {
	if u.parent == nil {
		return nil
	}
	return u.parent.Err()
}

// Parent returns the context this carrier wraps so lifecycle layers can
// unwrap back to the caller context without losing UnaryCallFromContext.
func (u *unaryCallContext) Parent() context.Context { return u.parent }

// UnaryCallValue resolves the call in O(1) while the carrier is active.
func (u *unaryCallContext) UnaryCallValue() *UnaryCall {
	if u.active.Load() {
		return u.call
	}
	return nil
}

// Value implements context.Context: the call first, then the parent chain.
func (u *unaryCallContext) Value(key any) any {
	if _, ok := key.(internal.UnaryCallKey); ok {
		if u.active.Load() {
			return u.call
		}
		return nil
	}
	if u.parent == nil {
		return nil
	}
	return u.parent.Value(key)
}

// HeaderChangeMask is the conservative native request-header change mask.
// A set bit only means the field may have changed; readers still use the
// final shared block value.
type HeaderChangeMask uint32

const (
	HeaderChangedFromService HeaderChangeMask = 1 << iota
	HeaderChangedFromMethod
	HeaderChangedRemoteAddr
	HeaderChangedRequest
)

const earlyHeaderFields = HeaderChangedFromService | HeaderChangedFromMethod | HeaderChangedRemoteAddr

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

// SetFusedBegin stores a fused BEGIN result in the call's embedded state and
// points FusedBegin at it. The single 128-byte copy happens here; result must
// alias storage that is valid at this point (the ring request slot).
func (c *UnaryCall) SetFusedBegin(status int32, changed uint32, result *[128]byte, methodChanged bool) bool {
	if result == nil {
		return false
	}
	c.fusedBegin = FusedBeginState{
		Status:        status,
		ChangedFields: changed,
		Result:        *result,
		MethodChanged: methodChanged,
	}
	c.FusedBegin = &c.fusedBegin
	return true
}

// UnaryConnReuse is implemented by transports whose connection runs requests
// strictly serially (the ingress ring pool). The handler borrows the unary
// call and the two message wrappers from the connection instead of the global
// sync.Pools, so a steady-state request does not cross cores through a pool
// and the shared header block keeps its pins.
type UnaryConnReuse interface {
	BorrowUnaryCall(UnaryLifecycle) *UnaryCall
	ReturnUnaryCall(*UnaryCall)
	BorrowMessage(data interface{}, ri rpcinfo.RPCInfo, msgType MessageType, rpcRole RPCRole, shared bool) Message
	ReturnMessage(Message) bool
}

// UnaryConnInlineReuse is an optional extension of UnaryConnReuse for
// worker-local non-atomic reuse slots. Callers MUST invoke these methods
// ONLY on the connection's owning worker goroutine (sync OnRead defer or
// CompleteDeferredWriteInline), NEVER from an async completion dispatcher.
type UnaryConnInlineReuse interface {
	ReturnUnaryCallInline(call *UnaryCall)
	ReturnMessageInline(msg Message) bool
}

func NewUnaryCall(h UnaryLifecycle) *UnaryCall {
	return NewUnaryCallWithBegin(h, time.Time{})
}

func NewUnaryCallWithBegin(h UnaryLifecycle, begin time.Time) *UnaryCall {
	c := unaryCallPool.Get().(*UnaryCall)
	c.Lifecycle = h
	if !begin.IsZero() {
		c.Begin = begin
	} else {
		c.Begin = time.Now()
	}
	return c
}

// Reset clears the call without returning it to the global pool so a
// connection-local slot can reuse it.
func (c *UnaryCall) Reset() {
	if c.ctxCarrier != nil {
		c.ctxCarrier.active.Store(false)
		c.ctxCarrier = nil
	}
	*c = UnaryCall{}
}

// WithUnaryCall installs the call in a per-request context node. The node is
// not pooled: an observer that retains the context keeps the original parent
// chain, and the call key stops resolving once the call is recycled.
func WithUnaryCall(ctx context.Context, c *UnaryCall) context.Context {
	carrier := &unaryCallContext{call: c, parent: ctx}
	carrier.active.Store(true)
	c.ctxCarrier = carrier
	return carrier
}

func UnaryCallFromContext(ctx context.Context) *UnaryCall {
	if ctx == nil {
		return nil
	}
	if uc, ok := ctx.(*unaryCallContext); ok {
		return uc.UnaryCallValue()
	}
	if ac, ok := ctx.(*AttemptContext); ok {
		return ac.UnaryCallValue()
	}
	if fc, ok := ctx.(unaryCallValueProvider); ok {
		return fc.UnaryCallValue()
	}
	c, _ := ctx.Value(internal.UnaryCallKey{}).(*UnaryCall)
	return c
}

// IsUnaryCallContextKey reports whether key is the internal UnaryCall context key.
func IsUnaryCallContextKey(key any) bool {
	_, ok := key.(internal.UnaryCallKey)
	return ok
}

// UnwrapUnaryCallParent returns the parent context wrapped by a pure
// unaryCallContext carrier (which has no deadline or cancellation of its own).
// AttemptContext and other contexts return (nil, false).
func UnwrapUnaryCallParent(ctx context.Context) (context.Context, bool) {
	if u, ok := ctx.(*unaryCallContext); ok && u.parent != nil {
		return u.parent, true
	}
	return nil, false
}

type serverConnParentUnwrapper interface {
	UnwrapServerConnParent() (context.Context, bool)
}

// UnwrapServerFrameworkContext strips one pure-framework server context layer
// (unaryCallContext or a serverConnContext carrying only RPCInfo/ServiceSearcher)
// whose values are already snapshotted by the aggregate request context.
func UnwrapServerFrameworkContext(ctx context.Context) (context.Context, bool) {
	if u, ok := ctx.(*unaryCallContext); ok {
		if u.parent == nil {
			return context.Background(), true
		}
		return u.parent, true
	}
	if s, ok := ctx.(serverConnParentUnwrapper); ok {
		if p, ok2 := s.UnwrapServerConnParent(); ok2 {
			if p == nil {
				return context.Background(), true
			}
			return p, true
		}
	}
	return ctx, false
}

// SetMessageUnaryCall caches call on msg when msg is the standard *message so
// downstream codecs/handlers avoid context walks and interface assertions.
func SetMessageUnaryCall(msg Message, call *UnaryCall) {
	if m, ok := msg.(*message); ok {
		m.unaryCall = call
	}
}

// UnaryCallForMessage returns the cached UnaryCall on msg, falling back to
// UnaryCallFromContext when msg is nil, unpopulated, or a custom Message.
func UnaryCallForMessage(ctx context.Context, msg Message) *UnaryCall {
	if m, ok := msg.(*message); ok && m.unaryCall != nil {
		return m.unaryCall
	}
	return UnaryCallFromContext(ctx)
}

// UnaryCallActiveFlag returns the per-request active flag shared with the
// context carrier, or nil when the call is not attached to a context. The
// aggregate request context snapshots it to resolve UnaryCallFromContext in
// O(1) while preserving the recycled-call guard.
func (c *UnaryCall) UnaryCallActiveFlag() *atomic.Bool {
	if c == nil || c.ctxCarrier == nil {
		return nil
	}
	return &c.ctxCarrier.active
}

func (c *UnaryCall) Recycle() {
	// A panic or early return before OnMessage completed must drop the slot.
	c.FinishPendingReuse(false)
	c.Reset()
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
	e := c.Lifecycle.ClientFinish(ctx, c)
	if m, ok := c.Lifecycle.(UnaryFinishErrorMapper); ok {
		if mapped := m.MapFinishError(ctx, c, err, e); mapped != nil {
			return mapped
		}
	}
	if err == nil {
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
	if _, ok := c.Lifecycle.(UnaryConnectRetrier); ok && c.Attempt != nil {
		return dialUnary(c.Attempt, c.dialer, network, address, timeout)
	}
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
	if v, ok := headers.StringValueBorrowed(transmeta.HeaderTransRemoteAddr); ok && v != "" {
		if endpoint != nil {
			current := endpoint.Address()
			changed = current == nil || current.Network() != "tcp" || current.String() != v
		}
		if changed {
			addr = utils.NewNetAddr("tcp", strings.Clone(v))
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

// CorrectUnaryRPCInfo applies the final shared header values to the early
// RPCInfo fields after the native ingress phase returned successfully. The
// filter chain may rewrite FromService, FromMethod or rip in place without a
// journal entry, so a journal-size check cannot detect it. Every field is read
// from the final block and compared, which also covers an older SO that does
// not report a change mask.
//
// Only a TTHeader request that owns the shared block takes this path. A bare
// Framed request keeps the values its Thrift Base filled and uses
// RefreshUnaryRPCInfo instead.
func CorrectUnaryRPCInfo(msg Message, conn net.Conn, changed HeaderChangeMask, known bool) {
	ri := msg.RPCInfo()
	headers := Headers(msg)
	from := rpcinfo.AsMutableEndpointInfo(ri.From())
	if from == nil {
		return
	}
	if !known {
		// An older SO reports no mask; compare every early field.
		changed = earlyHeaderFields
	}
	// A deleted entry and a present empty value both clear the value that the
	// decoder prefilled from the wire header. The Byted handler later maps a
	// missing service name to its "none" default.
	if changed&HeaderChangedFromService != 0 {
		if v, ok := headers.IntValueBorrowed(transmeta.FromService); ok {
			if ri.From().ServiceName() != v {
				if owned, ok := headers.IntValue(transmeta.FromService); ok {
					_ = from.SetServiceName(owned)
				}
			}
		} else if ri.From().ServiceName() != "" {
			_ = from.SetServiceName("")
		}
	}
	if changed&HeaderChangedFromMethod != 0 {
		if v, ok := headers.IntValueBorrowed(transmeta.FromMethod); ok {
			if ri.From().Method() != v {
				if owned, ok := headers.IntValue(transmeta.FromMethod); ok {
					_ = from.SetMethod(owned)
				}
			}
		} else if ri.From().Method() != "" {
			_ = from.SetMethod("")
		}
	}
	if changed&HeaderChangedRemoteAddr == 0 {
		return
	}
	// Values returned by IntValue/StringValue are owned, so they may stay in
	// RPCInfo beyond the block's lifetime. A final value equal to the real
	// peer reuses the connection's cached address object.
	peer := conn.RemoteAddr()
	current := ri.From().Address()
	v, ok := headers.StringValueBorrowed(transmeta.HeaderTransRemoteAddr)
	if !ok || v == "" || (peer != nil && peer.String() == v) {
		if peer != nil && current != peer {
			_ = from.SetAddress(peer)
		}
		return
	}
	// Only a value that must be stored gets an owned string; the comparison
	// borrows the block.
	if current == nil || current.Network() != "tcp" || current.String() != v {
		_ = from.SetAddress(utils.NewNetAddr("tcp", strings.Clone(v)))
	}
}
