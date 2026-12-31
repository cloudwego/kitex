package client

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/kitex/internal/backward"
	"github.com/cloudwego/kitex/pkg/connpool"
	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/klog"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/remotecli"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
	"github.com/cloudwego/kitex/pkg/rpctimeout"
	"github.com/cloudwego/kitex/pkg/transmeta"
)

// unaryRingInvoker lets a lifecycle own the complete request/response path on
// the C++ egress ring (per-request bm3 governance + non-blocking socket I/O +
// in-place header/payload handling) with zero Go route/governance caching.
type unaryRingInvoker interface {
	InvokeRing(ctx context.Context, ri rpcinfo.RPCInfo, call *remote.UnaryCall, codec remote.Codec,
		metaHandlers []remote.MetaHandler, streamingMetaHandlers []remote.StreamingMetaHandler,
		shortConn bool, payloadCodec remote.PayloadCodec) (bool, error)
}

func (kc *kClient) unaryLifecycle() remote.UnaryLifecycle {
	if kc.opt.RemoteOpt == nil {
		return nil
	}
	return kc.opt.RemoteOpt.UnaryLifecycle
}

// Each active alarm belongs to one attempt. Only Stop returning true
// proves that the callback cannot observe a new owner. A fired alarm and
// its context are left for GC, even if the callback is already finished.
type unaryAttemptAlarm struct {
	clock *time.Timer
	ctx   *remote.AttemptContext
}

func (a *unaryAttemptAlarm) expire() { a.ctx.Cancel(context.DeadlineExceeded) }

var unaryAlarms = sync.Pool{New: func() any { return new(unaryAttemptAlarm) }}

var unaryPreTransportLogNextUnix atomic.Int64

func logUnaryPreTransportTimeout(ctx context.Context, ri rpcinfo.RPCInfo, elapsed, budget time.Duration) {
	now := time.Now().UnixNano()
	next := unaryPreTransportLogNextUnix.Load()
	if now < next {
		return
	}
	if !unaryPreTransportLogNextUnix.CompareAndSwap(next, now+int64(10*time.Second)) {
		return
	}
	var toService, method string
	if ri != nil && ri.To() != nil {
		toService = ri.To().ServiceName()
		method = ri.To().Method()
	}
	klog.CtxWarnf(ctx, "KITEX: unary RPC timeout exhausted before transport, to_service=%s method=%s mw_elapsed=%v rpc_timeout=%v; set MESH_LIB_RPC_CLIENT_MW_TIMEOUT=1 if preemptive middleware timeout is required",
		toService, method, elapsed, budget)
}

// The timer handle stays on the calling goroutine. A callback never
// references the handle, a pooled UnaryCall or its connection directly.
type unaryAttemptTimer struct {
	timer    *unaryAttemptAlarm
	deadline time.Time
}

func (t *unaryAttemptTimer) arm(ctx *remote.AttemptContext) {
	if t.timer == nil {
		ctx.Init()
	}
	dl, ok := ctx.TimerDeadline()
	if !ok {
		return
	}
	d := time.Until(dl)
	if d <= 0 {
		// The endpoint still owns finish and recycle on timeout.
		ctx.Cancel(context.DeadlineExceeded)
		return
	}
	if t.timer == nil {
		a := unaryAlarms.Get().(*unaryAttemptAlarm)
		a.ctx = ctx
		t.timer, t.deadline = a, dl
		if a.clock == nil {
			a.clock = time.AfterFunc(d, a.expire)
		} else {
			a.clock.Reset(d)
		}
	} else if dl.Before(t.deadline) {
		// Never reset after an expiry. A pending callback must keep its
		// original owner and a tighter deadline must not postpone cancellation.
		if !t.timer.clock.Stop() {
			ctx.Cancel(context.DeadlineExceeded)
			return
		}
		t.deadline = dl
		t.timer.clock.Reset(d)
	}
}

func (t *unaryAttemptTimer) stop() bool {
	a := t.timer
	t.timer = nil
	if a == nil {
		return true
	}
	if !a.clock.Stop() {
		return false
	}
	a.ctx = nil
	unaryAlarms.Put(a)
	return true
}

// rearm follows a deadline that changed after ClientPrepare (the governed RPC
// budget may lengthen or shorten an unlocked timeout). A fired alarm is never
// revived: the attempt is already canceled and a longer budget must not
// resurrect it.
func (t *unaryAttemptTimer) rearm(ctx *remote.AttemptContext) {
	if t.timer == nil {
		t.arm(ctx)
		return
	}
	dl, ok := ctx.TimerDeadline()
	if !ok {
		// Extending the RPC budget handed cancellation back to the parent.
		if !t.stop() {
			ctx.Cancel(context.DeadlineExceeded)
		}
		return
	}
	if dl.Equal(t.deadline) {
		return
	}
	if !t.timer.clock.Stop() {
		ctx.Cancel(context.DeadlineExceeded)
		return
	}
	if d := time.Until(dl); d > 0 {
		t.deadline = dl
		t.timer.clock.Reset(d)
		return
	}
	ctx.Cancel(context.DeadlineExceeded)
}

func (kc *kClient) unaryLifecycleEndpoint(pipe remote.ClientTransHandler) (endpoint.Endpoint, error) {
	preparer, ok := kc.opt.RemoteOpt.Codec.(interface {
		PrepareUnaryWire(context.Context, remote.Message, *remote.UnaryCall) error
	})
	if !ok {
		return nil, remote.ErrUnaryLifecycleProtocol
	}
	// Only external handlers can block across the deadline. Keep the
	// built-in metadata path free of extra receivers and map copies.
	isolateMeta := false
	for _, h := range kc.opt.MetaHandlers {
		if !transmeta.IsNonBlockingMetaHandler(h) {
			isolateMeta = true
			break
		}
	}
	metaHandlersKind := remote.UnaryMetaHandlersNonBlocking
	if isolateMeta {
		metaHandlersKind = remote.UnaryMetaHandlersBlocking
	} else {
		for _, h := range kc.opt.RemoteOpt.StreamingMetaHandlers {
			if !transmeta.IsNonBlockingMetaHandler(h) {
				metaHandlersKind = remote.UnaryMetaHandlersBlocking
				break
			}
		}
	}
	ringInvoker, hasRingInvoker := kc.opt.RemoteOpt.UnaryLifecycle.(unaryRingInvoker)
	peerChecker, _ := kc.opt.RemoteOpt.UnaryLifecycle.(remote.UnaryPeerChecker)
	usesShared := remote.UsesSharedHeaders(kc.opt.RemoteOpt.UnaryLifecycle)
	prepareOnCaller := false
	if p, ok := kc.opt.RemoteOpt.UnaryLifecycle.(remote.UnaryLifecyclePrepareOnCaller); ok {
		prepareOnCaller = p.PrepareOnCaller()
	}
	targetPreparer, _ := kc.opt.RemoteOpt.UnaryLifecycle.(remote.UnaryTargetPreparer)
	retrier, _ := kc.opt.RemoteOpt.UnaryLifecycle.(remote.UnaryConnectRetrier)
	attemptErrPref, _ := kc.opt.RemoteOpt.UnaryLifecycle.(remote.UnaryAttemptErrorPreference)
	shortConn := kc.opt.PoolCfg != nil && *kc.opt.PoolCfg == (connpool.IdleConfig{})
	// Keep the client's short pool when configured. For individual short
	// requests use the same dialer with no pool, without mutating RemoteOpt.
	// The fallback runs connection metadata hooks during preparation, just
	// like Ring. Do not run them a second time when opening a connection.
	fallbackOpt := *kc.opt.RemoteOpt
	fallbackOpt.StreamingMetaHandlers = nil
	shortOpt := fallbackOpt
	if !shortConn {
		shortOpt.ConnPool = nil
	}
	canInvokeRing := hasRingInvoker && !fallbackOpt.HostTransport
	if canInvokeRing {
		metaBoundCount := 0
		if len(kc.opt.MetaHandlers) > 0 {
			metaBoundCount = 1
		}
		if len(kc.opt.RemoteOpt.Inbounds) < metaBoundCount || len(kc.opt.RemoteOpt.Outbounds) < metaBoundCount {
			canInvokeRing = false
		} else {
			for _, ib := range kc.opt.RemoteOpt.Inbounds[metaBoundCount:] {
				if any(ib) != any(kc.opt.RemoteOpt.UnaryLifecycle) {
					canInvokeRing = false
					break
				}
			}
			if canInvokeRing {
				for _, ob := range kc.opt.RemoteOpt.Outbounds[metaBoundCount:] {
					if any(ob) != any(kc.opt.RemoteOpt.UnaryLifecycle) {
						canInvokeRing = false
						break
					}
				}
			}
		}
	}
	prepare := func(ctx context.Context, call *remote.UnaryCall) (context.Context, error) {
		var err error
		baseCtx := ctx
		// A lifecycle skips the regular egress proxy, so it must publish the
		// explicit targets itself before the TTHeader handler writes header 11.
		if targetPreparer != nil {
			targetPreparer.PrepareUnaryTargets(ctx, call)
		}
		streamCtx := ctx
		for _, h := range kc.opt.RemoteOpt.StreamingMetaHandlers {
			streamCtx, err = h.OnConnectStream(streamCtx)
			if err != nil {
				return ctx, err
			}
		}
		for _, h := range kc.opt.MetaHandlers {
			ctx, err = h.WriteMeta(ctx, call.Request)
			if err != nil {
				return ctx, err
			}
		}
		// A custom WriteMeta may return a short-deadline or canceled child
		// context with err=nil. Keep the values it added, but anchor the I/O
		// budget and cancellation on the attempt lifetime so a derived
		// deadline can neither force a 103 re-delivery nor reject the send
		// with 119. The common no-derivation path stays allocation free.
		ctx = remote.WithUnaryMetaValues(baseCtx, ctx)
		call.MetaPrepared = true
		if err = preparer.PrepareUnaryWire(ctx, call.Request, call); err != nil {
			return ctx, err
		}
		call.Started = true
		if err = call.Lifecycle.ClientPrepare(ctx, call); err != nil {
			call.FailureStage = remote.UnaryFailurePrepare
			return ctx, err
		}
		return ctx, nil
	}
	fallback, _ := kc.opt.RemoteOpt.UnaryLifecycle.(remote.UnaryLifecycleDefaultTimeout)
	rpcTimeout := func(ri rpcinfo.RPCInfo, call *remote.UnaryCall) time.Duration {
		configured := ri.Config().RPCTimeout()
		if configured > 0 {
			return configured
		}
		if call != nil && call.GovernedRPCTimeout > 0 {
			return call.GovernedRPCTimeout
		}
		if fallback != nil {
			if d := fallback.DefaultUnaryRPCTimeout(); d > 0 {
				return d
			}
		}
		return configured
	}
	run := func(ctx context.Context, request, response any) (err error) {
		call := request.(*remote.UnaryCall)
		ri := call.Request.RPCInfo()
		var cli remotecli.Client
		stage := remote.UnaryFailureConnect
		defer func() {
			if p := recover(); p != nil {
				// A panic is a local client failure that already delivered the
				// request: keep it non-retryable instead of letting the default
				// error handler wrap it as a retryable network error (119).
				err = kerrors.NewUnaryHandlerError(rpcinfo.ClientPanicToErr(ctx, p, ri, false))
				call.FailureStage = stage
			}
			if err != nil && call.FailureStage == remote.UnaryFailureNone {
				call.FailureStage = stage
			}
			err = call.FinishClient(ctx, err)
			if cli != nil {
				cli.Recycle()
			}
			remote.RecycleMessage(call.Request)
			remote.RecycleMessage(call.Response)
			call.Recycle()
		}()
		if attempt := call.Attempt; attempt != nil {
			if err = attempt.Err(); err != nil {
				call.FailureStage = remote.UnaryFailurePrepare
				return err
			}
		}
		preparedInRun := !call.MetaPrepared
		if preparedInRun {
			ctx, err = prepare(ctx, call)
			if err != nil {
				return err
			}
			if attempt := call.Attempt; attempt != nil {
				if err = attempt.Err(); err != nil {
					call.FailureStage = remote.UnaryFailurePrepare
					return err
				}
			}
			if timeout := rpcTimeout(ri, call); timeout > 0 && time.Since(call.Begin) >= timeout {
				call.FailureStage = remote.UnaryFailurePrepare
				return kerrors.ErrRPCTimeout.WithCause(context.DeadlineExceeded)
			}
		}
		for {
			if retrier != nil {
				if err = checkUnaryConnect(ctx, call); err != nil {
					return err
				}
			}
			if call.ShortConnection {
				cli, err = remotecli.NewClient(ctx, ri, pipe, &shortOpt)
			} else {
				cli, err = remotecli.NewClient(ctx, ri, pipe, &fallbackOpt)
			}
			if err == nil {
				break
			}
			if retrier == nil {
				return err
			}
			if err = retryUnaryConnect(ctx, call, retrier, err); err != nil {
				return err
			}
		}
		if actx := call.Attempt; actx != nil {
			var govTimer unaryAttemptTimer
			if preparedInRun && call.GovernedRPCTimeout > 0 && ri.Config().RPCTimeout() <= 0 {
				if dst, ok := response.(*atomic.Int64); ok && dst != nil {
					dst.Store(int64(call.GovernedRPCTimeout))
				}
				rem := call.GovernedRPCTimeout - time.Since(call.Begin)
				if rem <= 0 {
					if retrier != nil {
						resetUnaryConnect(call)
					}
					call.FailureStage = remote.UnaryFailurePrepare
					return kerrors.ErrRPCTimeout.WithCause(context.DeadlineExceeded)
				}
				actx.SetDeadline(rem)
				govTimer.arm(actx)
				defer govTimer.stop()
			}
			// Preparation and dialing may have exhausted the attempt
			// budget, even when the parent has no cancellation hook.
			if err = actx.CheckBeforeSend(time.Now()); err != nil {
				if retrier != nil {
					resetUnaryConnect(call)
				}
				return err
			}
			// The transport treats a configured zero as no read timeout.
			// Wake a blocked read on a lifecycle fallback deadline as well
			// as on parent cancellation, without touching a pooled call.
			_, hasDeadline := actx.Deadline()
			defaultDeadline := (fallback != nil || call.GovernedRPCTimeout > 0) && hasDeadline && ri.Config().RPCTimeout() <= 0
			if call.Conn != nil && (actx.ParentDone() != nil || defaultDeadline) {
				actx.SetCancelConn(call.Conn)
			}
		}
		if peerChecker != nil {
			stage = remote.UnaryFailurePrepare
			if err = peerChecker.ClientCheckPeer(ctx, call); err != nil {
				return err
			}
		}
		stage = remote.UnaryFailureSend
		if err = cli.Send(ctx, ri, call.Request); err != nil {
			return err
		}
		stage = remote.UnaryFailureReceive
		return cli.Recv(ctx, ri, call.Response)
	}
	return func(ctx context.Context, request, response any) (err error) {
		ri := rpcinfo.GetRPCInfo(ctx)
		if err = remote.CheckUnaryLifecycleRole(ri, remote.Client); err != nil {
			return err
		}
		attemptBegin := rpcinfo.AttemptBegin(ri)
		if ctx.Err() != nil {
			start := attemptBegin
			if start.IsZero() {
				start = time.Now()
			}
			return makeTimeoutErr(ctx, start, ri.Config().RPCTimeout())
		}
		attemptTimedOut := false
		if isolateMeta {
			ctx = backward.Fork(ctx)
			defer func(attempt context.Context) {
				if !attemptTimedOut && !isUnaryTimeout(err) {
					backward.Publish(attempt)
				}
			}(ctx)
		}
		call := remote.NewUnaryCallWithBegin(kc.opt.RemoteOpt.UnaryLifecycle, attemptBegin)
		call.ShortConnection = shortConn
		// The attempt epilogue recycles the pooled call, so keep the start
		// stamp for the terminal timeout attribution below.
		callBegin := call.Begin
		// Capture the explicit targets before this attempt can rewrite
		// ri.To(): callopt.WithHostPort sets the instance on the fresh
		// per-attempt RPCInfo, and a response rip must never become a target.
		call.FixedTargets = kc.opt.Targets
		if to := remoteinfo.AsRemoteInfo(ri.To()); to != nil {
			if inst := to.GetInstance(); inst != nil {
				if addr := inst.Address(); addr != nil && addr.Network() != "mesh_proxy" && addr.Network() != "combine" {
					call.ExplicitHostPort = addr.String()
				}
			}
		}
		// Keep the caller's original context: makeTimeoutErr must attribute a
		// preparation failure to the real parent (123/124) or to the RPC's own
		// budget (103), never to a derived attempt/WriteMeta deadline.
		origCtx := ctx
		call.Request = remote.NewMessageWithSharedHeaders(request, ri, remote.Call, remote.Client, usesShared)
		call.Response = remote.NewMessageWithSharedHeaders(response, ri, remote.Reply, remote.Client, usesShared)
		if !usesShared {
			remote.MarkProxylessMessage(call.Request)
			remote.MarkProxylessMessage(call.Response)
		}
		call.Request.SetPayloadCodec(kc.opt.RemoteOpt.PayloadCodec)
		handedOff := false
		var actx *remote.AttemptContext
		defer func() {
			if !handedOff {
				if p := recover(); p != nil {
					// The lifecycle runs inside the IO error handler, so a bare
					// panic error would become a retryable 119. A panic is a
					// local, already-delivered failure and must stay internal.
					err = kerrors.NewUnaryHandlerError(rpcinfo.ClientPanicToErr(ctx, p, ri, false))
					call.FailureStage = remote.UnaryFailurePrepare
				}
				err = call.FinishClient(ctx, err)
				remote.RecycleMessage(call.Request)
				remote.RecycleMessage(call.Response)
				call.Recycle()
			}
			if actx != nil {
				actx.Close()
			}
		}()
		if canInvokeRing {
			call.MetaHandlersKind = metaHandlersKind
			ringCtx := remote.WithUnaryCall(origCtx, call)
			ctx = ringCtx
			if handled, rerr := ringInvoker.InvokeRing(ringCtx, ri, call, kc.opt.RemoteOpt.Codec,
				kc.opt.MetaHandlers, kc.opt.RemoteOpt.StreamingMetaHandlers,
				shortConn, kc.opt.RemoteOpt.PayloadCodec); handled {
				return rerr
			}
		}
		actx = remote.NewAttemptContext(origCtx, call, 0)
		ctx = actx
		cfg := rpcinfo.AsMutableRPCConfig(ri.Config())
		prepareHere := prepareOnCaller || cfg == nil || !cfg.IsRPCTimeoutLocked()

		var timer unaryAttemptTimer
		defer timer.stop()
		if prepareOnCaller {
			// The workerless path arms the IO deadline after prepare. Arm the
			// same attempt context before prepare so a context-aware
			// ClientPrepare is cancelled by the attempt deadline too.
			budget := rpcTimeout(ri, call)
			if budget > 0 {
				timeout := budget - time.Since(call.Begin)
				if timeout <= 0 {
					call.FailureStage = remote.UnaryFailurePrepare
					logUnaryPreTransportTimeout(origCtx, ri, time.Since(callBegin), budget)
					return makeTimeoutErr(origCtx, callBegin, budget)
				}
				actx.SetDeadline(timeout)
				timer.arm(actx)
			}
		}
		if prepareHere {
			ctx, err = prepare(ctx, call)
			if err != nil {
				if origCtx.Err() != nil || actx.Err() != nil {
					// The parent really canceled/expired or the attempt budget
					// ran out while preparing. Attribute it on the original
					// context: 123 (parent cancel) / 124 (parent deadline) /
					// 103 (RPC budget). A handler's self-made timeout/cancel
					// with a live parent and unspent budget stays a local 119.
					return makeTimeoutErr(origCtx, callBegin, rpcTimeout(ri, call))
				}
				return err
			}
		}
		// Snapshot the effective timeout before handing off to run/RunTask: the
		// worker or runWithoutWorker recycles call on completion.
		effectiveTimeout := rpcTimeout(ri, call)
		timeout := effectiveTimeout
		if timeout > 0 {
			timeout -= time.Since(call.Begin)
			if timeout <= 0 {
				call.FailureStage = remote.UnaryFailurePrepare
				logUnaryPreTransportTimeout(origCtx, ri, time.Since(callBegin), effectiveTimeout)
				return makeTimeoutErr(origCtx, callBegin, effectiveTimeout)
			}
		}
		handedOff = true
		if timeout > 0 {
			actx.SetDeadline(timeout)
		} else {
			actx.ClearDeadline()
		}
		if prepareOnCaller {
			// ClientPrepare may have changed the unlocked RPC budget; move the
			// attempt timer to the effective deadline (shrink or extend).
			timer.rearm(actx)
		}
		var runGovBudget atomic.Int64
		if timeout <= 0 && ctx.Done() == nil {
			err = run(ctx, call, &runGovBudget)
			if actx.Err() != nil && origCtx.Err() == nil {
				attemptTimedOut = true
				if err != nil && attemptErrPref != nil && attemptErrPref.PreferAttemptError(origCtx, err) {
					return err
				}
				return makeTimeoutErr(origCtx, callBegin, time.Duration(runGovBudget.Load()))
			}
			return err
		}
		// A locked RPC timeout keeps preparation inside the timeout worker: a
		// blocking prepare would otherwise pin the calling goroutine past the
		// deadline. The unlocked path prepared on this goroutine already, so
		// the remaining IO is cancellable and runs here without a worker.
		// A lifecycle that opts into UnaryLifecyclePrepareOnCaller also
		// prepared here; its ClientPrepare must observe ctx.Done(), and the
		// deadline is armed before prepare above.
		attemptCanceled := false
		if call.MetaPrepared {
			timer.arm(actx)
			// Use the outcome sampled before cleanup. A parent deadline can
			// already be visible through Err while its watcher is still pending.
			attemptCanceled, err = runWithoutWorker(ctx, actx, call, nil, run)
		} else {
			actx.Init()
			_, attemptCanceled, err = attemptWorkerPool.RunTask(ctx, timeout, call, &runGovBudget, run)
			if attemptCanceled {
				// RunTask cancels its child context. Wake any blocked I/O on
				// the attempt before Close clears its connection hook.
				actx.Cancel(err)
			} else if actx.Err() != nil && origCtx.Err() == nil {
				attemptCanceled = true
			}
		}
		if attemptCanceled {
			attemptTimedOut = true
			if effectiveTimeout <= 0 {
				if gov := time.Duration(runGovBudget.Load()); gov > 0 {
					effectiveTimeout = gov
				}
			}
			// The attempt really expired or the parent canceled it. Reuse the
			// rpcTimeoutMW mapping on the original parent so the caller sees
			// 123/124/103 instead of a flat 103 for every outcome. A lifecycle
			// that mapped the attempt outcome to its own Sidecar timeout code
			// keeps it while the caller's parent is still live and not a
			// business deadline.
			if err != nil && origCtx.Err() == nil {
				if attemptErrPref != nil && attemptErrPref.PreferAttemptError(origCtx, err) {
					business := false
					if ddl, ok := origCtx.Deadline(); ok {
						business = isBusinessTimeout(callBegin, effectiveTimeout, ddl,
							rpctimeout.LoadBusinessTimeoutThreshold())
					}
					if !business {
						return err
					}
				}
			}
			return makeTimeoutErr(origCtx, callBegin, effectiveTimeout)
		}
		return err
	}, nil
}

// A consumed dial no longer describes the terminal outcome. In particular,
// cancellation during backoff must not report another connect failure or
// charge the previous dial's timestamps to an endpoint we never contacted.
func resetUnaryConnect(call *remote.UnaryCall) {
	call.Conn, call.ConnID, call.Reused = nil, 0, false
	call.ConnectStart, call.ConnectEnd = time.Time{}, time.Time{}
	call.FailureStage = remote.UnaryFailurePrepare
}

func checkUnaryConnect(ctx context.Context, call *remote.UnaryCall) error {
	err := ctx.Err()
	if err == nil && call.Attempt != nil {
		err = call.Attempt.CheckBeforeSend(time.Now())
	}
	if err != nil {
		resetUnaryConnect(call)
	}
	return err
}

func retryUnaryConnect(ctx context.Context, call *remote.UnaryCall, retrier remote.UnaryConnectRetrier, dialErr error) error {
	// The attempt deadline can race a dial timeout. A request cancellation
	// must not consume another retry or penalize an endpoint.
	if err := checkUnaryConnect(ctx, call); err != nil {
		return err
	}
	deferred, _ := retrier.(remote.UnaryDeferredConnectRetrier)
	var (
		retry bool
		delay time.Duration
		err   error
	)
	if deferred != nil {
		retry, delay, err = deferred.RetryConnectDeferred(ctx, call, dialErr)
	} else {
		retry, delay, err = retrier.RetryConnect(ctx, call, dialErr)
		// Legacy retriers may return the consumed dial error with retry=true.
		if retry {
			err = nil
		}
	}
	if canceled := checkUnaryConnect(ctx, call); canceled != nil {
		return canceled
	}
	if err != nil {
		return err
	}
	if !retry {
		return dialErr
	}
	resetUnaryConnect(call)
	for {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
		if err = checkUnaryConnect(ctx, call); err != nil {
			return err
		}
		if deferred == nil {
			break
		}
		retry, delay, err = deferred.ResumeConnect(ctx, call)
		if canceled := checkUnaryConnect(ctx, call); canceled != nil {
			return canceled
		}
		if err != nil {
			return err
		}
		if !retry {
			break
		}
	}
	call.FailureStage = remote.UnaryFailureNone
	return nil
}
