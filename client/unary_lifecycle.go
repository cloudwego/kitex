package client

import (
	"context"
	"time"

	"github.com/cloudwego/kitex/pkg/connpool"
	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/remotecli"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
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

func (kc *kClient) unaryLifecycleEndpoint(pipe remote.ClientTransHandler) (endpoint.Endpoint, error) {
	preparer, ok := kc.opt.RemoteOpt.Codec.(interface {
		PrepareUnaryWire(context.Context, remote.Message, *remote.UnaryCall) error
	})
	if !ok {
		return nil, remote.ErrUnaryLifecycleProtocol
	}
	ringInvoker, hasRingInvoker := kc.opt.RemoteOpt.UnaryLifecycle.(unaryRingInvoker)
	canInvokeRing := hasRingInvoker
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
		for _, h := range kc.opt.MetaHandlers {
			ctx, err = h.WriteMeta(ctx, call.Request)
			if err != nil {
				return ctx, err
			}
		}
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
	run := func(ctx context.Context, request, response any) (err error) {
		call := request.(*remote.UnaryCall)
		ri := call.Request.RPCInfo()
		var cli remotecli.Client
		stage := remote.UnaryFailureConnect
		defer func() {
			if p := recover(); p != nil {
				err = rpcinfo.ClientPanicToErr(ctx, p, ri, false)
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
		if !call.MetaPrepared {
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
			if timeout := ri.Config().RPCTimeout(); timeout > 0 && time.Since(call.Begin) >= timeout {
				call.FailureStage = remote.UnaryFailurePrepare
				return kerrors.ErrRPCTimeout.WithCause(context.DeadlineExceeded)
			}
		}
		cli, err = remotecli.NewClient(ctx, ri, pipe, kc.opt.RemoteOpt)
		if err != nil {
			return err
		}
		if actx := call.Attempt; actx != nil && call.Conn != nil && actx.ParentDone() != nil {
			// Only an upper-level cancel needs the hook. A bare Background
			// context has no Done channel; the attempt timer is already
			// covered by the netpoll read timeout, so skip the hook cost.
			// Capture the connection, not the pooled UnaryCall, so a late
			// cancel cannot touch a recycled call.
			actx.SetCancelConn(call.Conn)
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
		call := remote.NewUnaryCall(kc.opt.RemoteOpt.UnaryLifecycle)
		actx := remote.NewAttemptContext(ctx, call, 0)
		defer actx.Close()
		ctx = actx
		call.Request = remote.NewMessageWithSharedHeaders(request, ri, remote.Call, remote.Client, remote.UsesSharedHeaders(kc.opt.RemoteOpt.UnaryLifecycle))
		call.Response = remote.NewMessageWithSharedHeaders(response, ri, remote.Reply, remote.Client, remote.UsesSharedHeaders(kc.opt.RemoteOpt.UnaryLifecycle))
		call.Request.SetPayloadCodec(kc.opt.RemoteOpt.PayloadCodec)
		handedOff := false
		defer func() {
			if !handedOff {
				if p := recover(); p != nil {
					err = rpcinfo.ClientPanicToErr(ctx, p, ri, false)
					call.FailureStage = remote.UnaryFailurePrepare
				}
				err = call.FinishClient(ctx, err)
				remote.RecycleMessage(call.Request)
				remote.RecycleMessage(call.Response)
				call.Recycle()
			}
		}()
		prepareOnCaller := false
		if p, ok := kc.opt.RemoteOpt.UnaryLifecycle.(remote.UnaryLifecyclePrepareOnCaller); ok {
			prepareOnCaller = p.PrepareOnCaller()
		}
		if canInvokeRing {
			shortConn := kc.opt.PoolCfg != nil && *kc.opt.PoolCfg == (connpool.IdleConfig{})
			if handled, rerr := ringInvoker.InvokeRing(ctx, ri, call, kc.opt.RemoteOpt.Codec,
				kc.opt.MetaHandlers, kc.opt.RemoteOpt.StreamingMetaHandlers,
				shortConn, kc.opt.RemoteOpt.PayloadCodec); handled {
				return rerr
			}
		}
		cfg := rpcinfo.AsMutableRPCConfig(ri.Config())
		prepareHere := prepareOnCaller || cfg == nil || !cfg.IsRPCTimeoutLocked()

		var prepareTimer *time.Timer
		if prepareOnCaller {
			// The workerless path arms the IO deadline after prepare. Arm the
			// same attempt context before prepare so a context-aware
			// ClientPrepare is cancelled by the attempt deadline too.
			timeout := ri.Config().RPCTimeout()
			if timeout > 0 {
				timeout -= time.Since(call.Begin)
				if timeout <= 0 {
					call.FailureStage = remote.UnaryFailurePrepare
					return kerrors.ErrRPCTimeout.WithCause(context.DeadlineExceeded)
				}
				actx.Init()
				actx.SetDeadline(timeout)
				prepareTimer = time.AfterFunc(timeout, func() { actx.Cancel(context.DeadlineExceeded) })
			}
		}
		if prepareHere {
			ctx, err = prepare(ctx, call)
			if prepareTimer != nil {
				prepareTimer.Stop()
			}
			if err != nil {
				return err
			}
		}
		timeout := ri.Config().RPCTimeout()
		if timeout > 0 {
			timeout -= time.Since(call.Begin)
			if timeout <= 0 {
				call.FailureStage = remote.UnaryFailurePrepare
				return kerrors.ErrRPCTimeout.WithCause(context.DeadlineExceeded)
			}
		}
		handedOff = true
		if timeout > 0 {
			actx.SetDeadline(timeout)
		}
		if ctx.Done() == nil && timeout <= 0 {
			return run(ctx, call, nil)
		}
		// A locked RPC timeout keeps preparation inside the timeout worker: a
		// blocking prepare would otherwise pin the calling goroutine past the
		// deadline. The unlocked path prepared on this goroutine already, so
		// the remaining IO is cancellable and runs here without a worker.
		// A lifecycle that opts into UnaryLifecyclePrepareOnCaller also
		// prepared here; its ClientPrepare must observe ctx.Done(), and the
		// deadline is armed before prepare above.
		var workerCtx context.Context
		if call.MetaPrepared {
			workerCtx, err = runWithoutWorker(ctx, actx, call, nil, run)
		} else {
			workerCtx, err = workerPool.RunTask(ctx, timeout, call, nil, run)
		}
		if err != nil && err == workerCtx.Err() {
			return kerrors.ErrRPCTimeout.WithCause(err)
		}
		return err
	}, nil
}
