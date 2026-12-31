package remote

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/kitex/internal"
)

// AttemptContext is the single context carried through one RPC attempt. It
// replaces the per-RPC wrapper chain (UnaryCall valueCtx, retryContext,
// timeoutContext): the deadline, cancellation state and the hot keys live in
// this struct, and unknown keys fall through to the parent context. Callers
// keep the RPCInfo layer outside of it.
type AttemptContext struct {
	context.Context

	call *UnaryCall

	// Done returns the same channel on every call. Capture it once so
	// checking a live parent never walks a chain of value contexts.
	parentDone  <-chan struct{}
	parentKnown bool
	initialized bool // Done belongs to the attempt after Init, guarded by mu

	dl time.Time
	// parentDL is the caller's original deadline. A governed ClientPrepare may
	// lengthen the RPC budget, but the attempt must never outlive the parent.
	parentDL time.Time
	ch       chan struct{}
	mu       sync.Mutex
	err      error
	// Publish err once. It is immutable after canceled becomes true.
	canceled atomic.Bool

	// cancelHook wakes a blocking transport read when the attempt is canceled.
	// It is set only after the connection exists and cleared before the
	// attempt is recycled, so a successful call never closes a reused conn.
	cancelHook func()
	cancelConn net.Conn
	// Only cancellation allocates this channel. Publish it before releasing
	// mu so ClearCancelHook also waits for a hook that has not started yet.
	hookDone   chan struct{}
	parentStop func() bool
}

// NewAttemptContext wraps the parent context for one attempt. timeout of 0
// means no local deadline beyond the parent's. Parent cancellation is
// propagated from creation, so a blocking ClientPrepare can observe it.
func NewAttemptContext(ctx context.Context, call *UnaryCall, timeout time.Duration) *AttemptContext {
	a := &AttemptContext{Context: ctx, call: call, parentDone: ctx.Done(), parentKnown: true}
	if call != nil {
		call.Attempt = a
	}
	if deadline, ok := ctx.Deadline(); ok {
		a.dl, a.parentDL = deadline, deadline
	}
	if timeout != 0 {
		dl := time.Now().Add(timeout)
		if a.dl.IsZero() || dl.Before(a.dl) {
			a.dl = dl
		}
	}
	return a
}

// SetDeadline recomputes the attempt deadline before the IO phase runs. The
// value is min(now+timeout, parentDL), so a ClientPrepare that changes the
// unlocked RPC budget can both shorten (5 s -> 3 s) and lengthen (50 ms -> 3 s)
// the attempt, while the caller's deadline always stays authoritative.
func (a *AttemptContext) SetDeadline(timeout time.Duration) {
	dl := time.Now().Add(timeout)
	if !a.parentDL.IsZero() && dl.After(a.parentDL) {
		dl = a.parentDL
	}
	a.dl = dl
}

// ClearDeadline restores the attempt deadline to the caller's original
// deadline when ClientPrepare clears an unlocked RPC timeout.
func (a *AttemptContext) ClearDeadline() {
	a.dl = a.parentDL
}

// Deadline implements context.Context.
func (a *AttemptContext) Deadline() (time.Time, bool) { return a.dl, !a.dl.IsZero() }

// TimerDeadline reports when a local alarm is needed. If the parent's
// deadline wins, its watcher delivers the cancellation and its custom cause.
// A second timer at exactly that deadline could run before the parent's.
func (a *AttemptContext) TimerDeadline() (time.Time, bool) {
	return a.dl, !a.dl.IsZero() && (a.parentDone == nil || !a.dl.Equal(a.parentDL))
}

// An attempt canceled before its first Done observer can share a closed
// channel. An observed channel stays private for the lifetime of the attempt.
var alreadyCanceled = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// Init starts the parent watch before preparation or I/O. Defer allocation
// of the child channel until a consumer actually asks to wait on it.
func (a *AttemptContext) Init() {
	a.mu.Lock()
	a.initialized = true
	a.watchParentLocked()
	a.mu.Unlock()
}

// A deadline does not prevent the caller from canceling early.
func (a *AttemptContext) watchParentLocked() {
	if a.parentStop == nil && a.err == nil && a.ParentDone() != nil {
		a.parentStop = context.AfterFunc(a.Context, func() { a.Cancel(a.Context.Err()) })
	}
}

// Done implements context.Context. Before Init it returns the parent's Done
// channel, so a blocking prepare sees caller cancellation without allocating
// an attempt channel.
func (a *AttemptContext) Done() <-chan struct{} {
	a.mu.Lock()
	if a.initialized && a.ch == nil {
		a.ch = make(chan struct{})
	}
	ch := a.ch
	a.mu.Unlock()
	if ch != nil {
		return ch
	}
	return a.ParentDone()
}

// ParentDone reports only the caller's cancellation, not this attempt's timeout.
func (a *AttemptContext) ParentDone() <-chan struct{} {
	if a.parentKnown {
		return a.parentDone
	}
	return a.Context.Done()
}

// Parent returns the context this attempt wraps. Callers that need
// context.AfterFunc should register on the parent (a std cancelCtx uses the
// no-goroutine fast path) instead of on the attempt context.
func (a *AttemptContext) Parent() context.Context { return a.Context }

func (a *AttemptContext) parentErr() error {
	if a.parentKnown {
		if a.parentDone == nil {
			return nil
		}
		select {
		case <-a.parentDone:
		default:
			return nil
		}
	}
	return a.Context.Err()
}

// Err implements context.Context: the attempt's own cancellation first, then
// the parent's.
func (a *AttemptContext) Err() error {
	if a.canceled.Load() {
		return a.err
	}
	return a.parentErr()
}

// CheckBeforeSend also checks the wall clock. A synchronous dial or encode
// can use up the budget before the attempt timer gets a chance to run.
func (a *AttemptContext) CheckBeforeSend(now time.Time) error {
	if err := a.Err(); err != nil {
		return err
	}
	if !a.dl.IsZero() && !now.Before(a.dl) {
		a.Cancel(context.DeadlineExceeded)
		return a.Err()
	}
	return nil
}

// SetCancelHook registers a function that wakes a blocking transport read.
// It runs at most once. If the attempt was already canceled, the hook runs
// immediately so a cancel between connection setup and registration is not
// lost.
func (a *AttemptContext) SetCancelHook(fn func()) {
	a.setCancel(fn, nil, false)
}

// SetCancelConn avoids allocating a closure per connection.
func (a *AttemptContext) SetCancelConn(conn net.Conn) {
	a.setCancel(nil, conn, true)
}

func (a *AttemptContext) setCancel(fn func(), conn net.Conn, setConn bool) {
	a.mu.Lock()
	if a.err != nil {
		a.runCancelLocked(fn, conn)
		return
	}
	if setConn {
		a.cancelConn = conn
	} else {
		a.cancelHook = fn
	}
	a.watchParentLocked()
	a.mu.Unlock()
	if err := a.parentErr(); err != nil {
		a.Cancel(err)
	}
}

// runCancelLocked releases mu before invoking user code. A registration after
// cancellation runs synchronously and joins any previously dispatched hook.
func (a *AttemptContext) runCancelLocked(fn func(), conn net.Conn) {
	if fn == nil && conn == nil {
		a.mu.Unlock()
		return
	}
	prev, done := a.hookDone, make(chan struct{})
	a.hookDone = done
	a.mu.Unlock()
	defer close(done)
	if prev != nil {
		<-prev
	}
	if fn != nil {
		fn()
	}
	if conn != nil {
		_ = conn.Close()
	}
}

// ClearCancelHook drains callbacks before a connection returns to the pool.
func (a *AttemptContext) ClearCancelHook() {
	a.mu.Lock()
	a.cancelHook, a.cancelConn = nil, nil
	done := a.hookDone
	a.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Close stops the parent watch and clears the hook. It is called once the
// attempt has finished.
func (a *AttemptContext) Close() {
	a.mu.Lock()
	a.cancelHook, a.cancelConn = nil, nil
	done := a.hookDone
	stop := a.parentStop
	a.parentStop = nil
	a.mu.Unlock()
	if done != nil {
		<-done
	}
	if stop != nil {
		stop()
	}
}

// Cancel finalizes the attempt with err; later calls are ignored.
func (a *AttemptContext) Cancel(err error) {
	a.mu.Lock()
	if err != nil && a.err == nil {
		a.err = err
		a.canceled.Store(true)
		if a.ch == nil {
			a.ch = alreadyCanceled
		} else {
			close(a.ch)
		}
		hook := a.cancelHook
		conn := a.cancelConn
		a.cancelHook = nil
		a.cancelConn = nil
		a.runCancelLocked(hook, conn)
		return
	}
	a.mu.Unlock()
}

// attemptValuesCtx keeps values produced by WriteMeta while the lifetime
// (deadline/Done/Err) comes from the attempt context, so a derived short
// deadline or a canceled child context never leaks into the I/O phase.
type attemptValuesCtx struct {
	context.Context
	values context.Context
}

func (c attemptValuesCtx) Value(key any) any {
	return UnaryMetaValue(c.values, c.Context, key)
}

// WithUnaryMetaValues keeps the values of derived while the lifetime comes
// from base. A nil or identical context returns base, and a context that only
// added values (the common case) is returned as is, so both paths allocate
// nothing; only a changed Done channel or deadline needs the wrapper.
func WithUnaryMetaValues(base, derived context.Context) context.Context {
	if derived == nil || derived == base {
		return base
	}
	derivedDL, hasDerivedDL := derived.Deadline()
	baseDL, hasBaseDL := base.Deadline()
	if derived.Done() == base.Done() && hasDerivedDL == hasBaseDL && derivedDL.Equal(baseDL) {
		return derived
	}
	return attemptValuesCtx{Context: base, values: derived}
}

// UnaryMetaValue reads WriteMeta values while keeping the cancellation cause
// of the actual attempt. A nil value may intentionally shadow the parent's
// value. Only inherit state filtered out by WithoutCancel, not ordinary keys.
func UnaryMetaValue(values, lifetime context.Context, key any) any {
	if v := context.WithoutCancel(values).Value(key); v != nil {
		return v
	}
	if v := lifetime.Value(key); v != nil && context.WithoutCancel(lifetime).Value(key) == nil {
		return v
	}
	return nil
}

// UnaryCallValue resolves the attempt's call without walking the context
// value chain.
func (a *AttemptContext) UnaryCallValue() *UnaryCall { return a.call }

// Value implements context.Context: the attempt's UnaryCall first, then the
// parent chain.
func (a *AttemptContext) Value(key any) any {
	if _, ok := key.(internal.UnaryCallKey); ok {
		return a.call
	}
	return a.Context.Value(key)
}
