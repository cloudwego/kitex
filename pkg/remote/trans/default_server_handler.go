/*
 * Copyright 2021 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package trans

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime/debug"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/klog"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/trans/internal/logbackoff"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/stats"
	"github.com/cloudwego/kitex/transport"
)

// NewDefaultSvrTransHandler to provide default impl of svrTransHandler, it can be reused in netpoll, shm-ipc, framework-sdk extensions
func NewDefaultSvrTransHandler(opt *remote.ServerOption, ext Extension) (remote.ServerTransHandler, error) {
	if opt.UnaryLifecycle != nil {
		if _, ok := opt.Codec.(interface {
			PrepareUnaryWire(context.Context, remote.Message, *remote.UnaryCall) error
		}); !ok {
			return nil, remote.ErrUnaryLifecycleProtocol
		}
	}
	svrHdlr := &svrTransHandler{
		opt:           opt,
		sharedHeaders: remote.UsesSharedHeaders(opt.UnaryLifecycle),
		hasLifecycle:  opt.UnaryLifecycle != nil,
		codec:         opt.Codec,
		svcSearcher:   opt.SvcSearcher,
		ext:           ext,
	}
	svrHdlr.metaDecoder, _ = opt.Codec.(remote.MetaDecoder)
	svrHdlr.headerPeeker, _ = opt.Codec.(remote.UnaryPayloadHeaderPeeker)
	if pd, ok := opt.UnaryLifecycle.(remote.UnaryIngressPreDecode); ok {
		// Lifecycles with no active pre-decode hooks can opt out at handler setup
		// so no-plugin services skip per-request UnaryCall lookup and dispatch.
		if checker, hasCheck := pd.(interface{ HasPreDecodeEnabled() bool }); !hasCheck || checker.HasPreDecodeEnabled() {
			svrHdlr.preDecoder = pd
		}
	}
	svrHdlr.wirePreparer, _ = opt.Codec.(interface {
		PrepareUnaryWire(context.Context, remote.Message, *remote.UnaryCall) error
	})
	if svrHdlr.opt.TracerCtl == nil {
		// init TraceCtl when it is nil, or it will lead some unit tests panic
		svrHdlr.opt.TracerCtl = &rpcinfo.TraceController{}
	}
	return svrHdlr, nil
}

type svrTransHandler struct {
	opt           *remote.ServerOption
	sharedHeaders bool
	hasLifecycle  bool
	svcSearcher   remote.ServiceSearcher
	inkHdlFunc    endpoint.Endpoint
	codec         remote.Codec
	metaDecoder   remote.MetaDecoder
	headerPeeker  remote.UnaryPayloadHeaderPeeker
	preDecoder    remote.UnaryIngressPreDecode
	wirePreparer  interface {
		PrepareUnaryWire(context.Context, remote.Message, *remote.UnaryCall) error
	}
	transPipe          *remote.TransPipeline
	ext                Extension
	inGracefulShutdown uint32
	remoteClosedWarn   logbackoff.Exponential
}

type unaryConnKey struct{}

type unaryConnState struct {
	id   uint64
	used bool
}

// unaryConnIDSetter is implemented by connections (the ingressio conn) that
// carry the unary lifecycle id themselves instead of a context value.
type unaryConnIDSetter interface {
	SetUnaryConnID(uint64)
}

type unaryConnIDSource interface {
	NextUnaryConn() (uint64, bool)
}

type unaryConnFast interface {
	remote.UnaryConnReuse
	unaryConnIDSource
}

type ifaceWords struct {
	typ  unsafe.Pointer
	data unsafe.Pointer
}

func sameNetConn(a, b net.Conn) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	wa := *(*ifaceWords)(unsafe.Pointer(&a))
	wb := *(*ifaceWords)(unsafe.Pointer(&b))
	return wa.typ == wb.typ && wa.data == wb.data
}

type serverConnCache struct {
	conn          net.Conn
	reuse         remote.UnaryConnReuse
	inlineReuse   remote.UnaryConnInlineReuse
	connIDSource  unaryConnIDSource
	deferredReset remote.DeferredRPCInfoReset
}

type serverConnContext struct {
	context.Context
	ri          rpcinfo.RPCInfo
	svcSearcher remote.ServiceSearcher
	unaryState  *unaryConnState
	cache       atomic.Pointer[serverConnCache]
}

func (c *serverConnContext) Value(key any) any {
	if rpcinfo.IsRPCInfoContextKey(key) {
		return c.ri
	}
	if remote.IsServiceSearcherContextKey(key) {
		return c.svcSearcher
	}
	if _, ok := key.(unaryConnKey); ok && c.unaryState != nil {
		return c.unaryState
	}
	return c.Context.Value(key)
}

// UnwrapServerConnParent returns the underlying connection context when this
// serverConnContext carries no extra keys beyond RPCInfo and ServiceSearcher
// (unaryState == nil, the ingressio fast path).
func (c *serverConnContext) UnwrapServerConnParent() (context.Context, bool) {
	if c.unaryState != nil {
		return nil, false
	}
	return c.Context, true
}

type legacyDeferredWriteFlusher interface {
	FlushDeferred(func(error)) (bool, error)
}

// Write implements the remote.ServerTransHandler interface.
func (t *svrTransHandler) Write(ctx context.Context, conn net.Conn, sendMsg remote.Message) (nctx context.Context, err error) {
	var bufWriter remote.ByteBuffer
	failureStage := remote.UnaryFailureSend
	ri := sendMsg.RPCInfo()
	var call *remote.UnaryCall
	if t.hasLifecycle {
		call = remote.UnaryCallForMessage(ctx, sendMsg)
	}
	rpcinfo.Record(ctx, ri, stats.WriteStart, nil)
	defer func() {
		var finishNow time.Time
		if call != nil {
			if err != nil {
				call.FailureStage = failureStage
			}
			if !call.WriteDeferred {
				finishNow = time.Now()
				if !call.WriteStart.IsZero() {
					call.WriteEnd = finishNow
				}
				err = call.CompleteServer(ctx, err)
			} else if !call.WriteStart.IsZero() {
				finishNow = call.WriteStart
			} else {
				finishNow = time.Now()
			}
		}
		t.ext.ReleaseBuffer(bufWriter, err)
		if call != nil {
			rpcinfo.RecordAt(ctx, ri, stats.WriteFinish, err, finishNow)
		} else {
			rpcinfo.Record(ctx, ri, stats.WriteFinish, err)
		}
	}()

	if methodInfo := ri.Invocation().MethodInfo(); methodInfo != nil && methodInfo.OneWay() {
		return ctx, nil
	}

	bufWriter = t.ext.NewWriteByteBuffer(ctx, conn, sendMsg)
	if call != nil {
		call.Response = sendMsg
		if t.wirePreparer == nil {
			return ctx, remote.ErrUnaryLifecycleProtocol
		}
		if err = t.wirePreparer.PrepareUnaryWire(ctx, sendMsg, call); err != nil {
			return ctx, err
		}
		if call.Started {
			if err = call.Lifecycle.ServerResponse(ctx, call); err != nil {
				failureStage = remote.UnaryFailurePrepare
				return ctx, err
			}
		}
	}
	err = t.codec.Encode(ctx, sendMsg, bufWriter)
	if err != nil {
		return ctx, err
	}
	if call != nil {
		call.WriteStart = time.Now()
		// A governed write reports the real send result. The batch transport
		// owns the write and completes the lifecycle after its epilogue, so
		// this path flushes exactly once. Prefer the closure-free form that
		// stores the handler state on the connection; keep the callback form
		// for transports that only implement it.
		if flusher, ok := bufWriter.(remote.DeferredWriteFlusher); ok {
			deferred, flushErr := flusher.FlushDeferredWrite(t, ctx, conn, call)
			call.WriteDeferred = deferred
			return ctx, flushErr
		}
		if flusher, ok := bufWriter.(legacyDeferredWriteFlusher); ok {
			deferred, flushErr := flusher.FlushDeferred(func(writeErr error) {
				t.completeDeferredWriteMode(ctx, conn, call, writeErr, false)
			})
			call.WriteDeferred = deferred
			return ctx, flushErr
		}
	}
	return ctx, bufWriter.Flush()
}

// CompleteDeferredWrite implements remote.DeferredWriteCompleter. The ingress
// transport stores the handler, context, connection and call at flush time, so
// the normal path does not build a per-request closure.
func (t *svrTransHandler) CompleteDeferredWrite(ctx context.Context, conn net.Conn, call *remote.UnaryCall, writeErr error) {
	t.completeDeferredWriteMode(ctx, conn, call, writeErr, false)
}

// CompleteDeferredWriteInline is used by serial transports whose completion
// already runs on the connection's worker: the RPCInfo reset executes on that
// worker immediately instead of being handed to the deferred slot.
func (t *svrTransHandler) CompleteDeferredWriteInline(ctx context.Context, conn net.Conn, call *remote.UnaryCall, writeErr error) {
	t.completeDeferredWriteMode(ctx, conn, call, writeErr, true)
}

// completeDeferredWrite finishes a governed request after the transport has
// reported the real write result. The request epilogue left the call and its
// messages for this function to complete and recycle.
func (t *svrTransHandler) completeDeferredWriteMode(ctx context.Context, conn net.Conn, call *remote.UnaryCall, writeErr error, inlineReset bool) {
	ri := call.Response.RPCInfo()
	req, resp, reuse, inlineReuse := call.Request, call.Response, call.ConnReuse, call.ConnInlineReuse
	call.WriteEnd = time.Now()
	if writeErr != nil {
		call.FailureStage = remote.UnaryFailureSend
		call.Err = writeErr
	}
	completeErr := call.CompleteServer(ctx, writeErr)
	if inlineReset {
		t.recycleMessageInline(inlineReuse, reuse, conn, req)
		t.recycleMessageInline(inlineReuse, reuse, conn, resp)
		resetStatsAndRPCInfo(ri, conn.RemoteAddr(), t.opt.InitOrResetRPCInfoFunc)
		t.recycleCallInline(inlineReuse, reuse, conn, call)
	} else {
		t.recycleMessageWithReuse(reuse, conn, req)
		t.recycleMessageWithReuse(reuse, conn, resp)
		t.resetRequestRPCInfo(conn, ri, conn.RemoteAddr())
		t.recycleCallWithReuse(reuse, conn, call)
	}
	if completeErr != nil && writeErr == nil {
		// The synchronous path returns this error to the transport.
		_ = conn.Close()
	}
}

// newMessage borrows the composite shared-message allocation from a serial
// connection when the transport supports it. The connection-local slot keeps
// the header block and its pins across requests instead of round-tripping
// through the global sync.Pool.
func (t *svrTransHandler) newMessageWithReuse(reuse remote.UnaryConnReuse, conn net.Conn, data interface{}, ri rpcinfo.RPCInfo, mt remote.MessageType, role remote.RPCRole, shared bool) remote.Message {
	var msg remote.Message
	if shared && reuse != nil {
		if msg = reuse.BorrowMessage(data, ri, mt, role, shared); msg != nil {
			return msg
		}
	}
	msg = remote.NewMessageWithSharedHeaders(data, ri, mt, role, shared)
	if t.hasLifecycle && !shared {
		remote.MarkProxylessMessage(msg)
	}
	return msg
}

func (t *svrTransHandler) newMessage(conn net.Conn, data interface{}, ri rpcinfo.RPCInfo, mt remote.MessageType, role remote.RPCRole, shared bool) remote.Message {
	var reuse remote.UnaryConnReuse
	if shared && t.hasLifecycle {
		reuse, _ = conn.(remote.UnaryConnReuse)
	}
	return t.newMessageWithReuse(reuse, conn, data, ri, mt, role, shared)
}

// recycleMessage returns the wrapper to the connection-local slot, falling
// back to the global pool when the connection cannot take it.
func (t *svrTransHandler) recycleMessageWithReuse(reuse remote.UnaryConnReuse, conn net.Conn, msg remote.Message) {
	if msg == nil {
		return
	}
	if t.hasLifecycle && reuse != nil && reuse.ReturnMessage(msg) {
		return
	}
	msg.Recycle()
}

func (t *svrTransHandler) recycleMessage(conn net.Conn, msg remote.Message) {
	var reuse remote.UnaryConnReuse
	if t.hasLifecycle {
		reuse, _ = conn.(remote.UnaryConnReuse)
	}
	t.recycleMessageWithReuse(reuse, conn, msg)
}

// recycleCall returns the unary call to the connection-local slot, falling
// back to the global pool.
func (t *svrTransHandler) recycleCallWithReuse(reuse remote.UnaryConnReuse, conn net.Conn, call *remote.UnaryCall) {
	if call == nil {
		return
	}
	if t.hasLifecycle && reuse != nil {
		reuse.ReturnUnaryCall(call)
		return
	}
	call.Recycle()
}

func (t *svrTransHandler) recycleMessageInline(inlineReuse remote.UnaryConnInlineReuse, reuse remote.UnaryConnReuse, conn net.Conn, msg remote.Message) {
	if msg == nil {
		return
	}
	if t.hasLifecycle && inlineReuse != nil && inlineReuse.ReturnMessageInline(msg) {
		return
	}
	t.recycleMessageWithReuse(reuse, conn, msg)
}

func (t *svrTransHandler) recycleCallInline(inlineReuse remote.UnaryConnInlineReuse, reuse remote.UnaryConnReuse, conn net.Conn, call *remote.UnaryCall) {
	if call == nil {
		return
	}
	if t.hasLifecycle && inlineReuse != nil {
		inlineReuse.ReturnUnaryCallInline(call)
		return
	}
	t.recycleCallWithReuse(reuse, conn, call)
}

func (t *svrTransHandler) recycleCall(conn net.Conn, call *remote.UnaryCall) {
	var reuse remote.UnaryConnReuse
	if t.hasLifecycle {
		reuse, _ = conn.(remote.UnaryConnReuse)
	}
	t.recycleCallWithReuse(reuse, conn, call)
}

// Read implements the remote.ServerTransHandler interface.
func (t *svrTransHandler) Read(ctx context.Context, conn net.Conn, recvMsg remote.Message) (nctx context.Context, err error) {
	var bufReader remote.ByteBuffer
	var readEnd time.Time
	ri := recvMsg.RPCInfo()
	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			panicErr := kerrors.ErrPanic.WithCauseAndStack(fmt.Errorf("[happened in Read] %s", r), stack)
			rpcinfo.AsMutableRPCStats(ri.Stats()).SetPanicked(panicErr)
			err = remote.NewTransError(remote.ProtocolError, panicErr)
			nctx = ctx
		}
		t.ext.ReleaseBuffer(bufReader, err)
		if !readEnd.IsZero() {
			rpcinfo.RecordAt(ctx, ri, stats.ReadFinish, err, readEnd)
		} else {
			rpcinfo.Record(ctx, ri, stats.ReadFinish, err)
		}
	}()
	rpcinfo.Record(ctx, ri, stats.ReadStart, nil)

	var preDecoded bool
	bufReader = t.ext.NewReadByteBuffer(ctx, conn, recvMsg)
	if codec := t.metaDecoder; codec != nil {
		if err = codec.DecodeMeta(ctx, recvMsg, bufReader); err == nil {
			if t.opt.Profiler != nil && t.opt.ProfilerTransInfoTagging != nil && remote.Headers(recvMsg).Available() {
				var tags []string
				ctx, tags = t.opt.ProfilerTransInfoTagging(ctx, recvMsg)
				ctx = t.opt.Profiler.Tag(ctx, tags...)
			}
			if t.preDecoder != nil && t.headerPeeker != nil {
				if call := remote.UnaryCallForMessage(ctx, recvMsg); call != nil && t.preDecoder.HasPreDecode(call) {
					if replacer, ok := bufReader.(remote.PayloadReplacer); ok {
						var peeked bool
						peeked, err = t.headerPeeker.PeekUnaryRequestHeader(ctx, recvMsg, bufReader)
						if err == nil && peeked {
							if err = remote.CheckUnaryLifecycle(ri); err == nil {
								if ms := rpcinfo.AsMutableRPCStats(ri.Stats()); ms != nil {
									ms.SetRecvSize(uint64(bufReader.ReadLen() + recvMsg.PayloadLen()))
								}
								readEnd = time.Now()
								call.ReadEnd = readEnd
								call.Started = true
								call.FailureStage = remote.UnaryFailurePrepare
								var replaceBody []byte
								var skipDecode bool
								var berr error
								replaceBody, skipDecode, berr = t.preDecoder.ServerPreDecode(ctx, call)
								preDecoded = true
								if berr != nil {
									call.Err = berr
									return ctx, nil
								}
								call.FailureStage = remote.UnaryFailureNone
								if !t.sharedHeaders || ri.Config().TransportProtocol()&transport.TTHeader == 0 {
									remote.RefreshUnaryRPCInfo(recvMsg, conn)
								} else if call.FusedBegin == nil {
									remote.CorrectUnaryRPCInfo(recvMsg, conn, call.ChangedFields, call.ChangedFieldsKnown)
								}
								if replaceBody != nil {
									replacer.ReplacePayload(replaceBody)
									recvMsg.SetPayloadLen(len(replaceBody))
									call.RequestBodyReplaced = true
								}
								if skipDecode {
									return ctx, nil
								}
							}
						}
					}
				}
			}
			if err == nil {
				err = codec.DecodePayload(ctx, recvMsg, bufReader)
				if preDecoded {
					readEnd = time.Now()
					if call := remote.UnaryCallForMessage(ctx, recvMsg); call != nil {
						call.ReadEnd = readEnd
					}
				}
			}
		}
	} else {
		err = t.codec.Decode(ctx, recvMsg, bufReader)
	}
	if err != nil {
		if preDecoded {
			if call := remote.UnaryCallForMessage(ctx, recvMsg); call != nil {
				call.FailureStage = remote.UnaryFailurePrepare
				call.Err = err
				if call.RequestBodyReplaced {
					return ctx, nil
				}
			}
		}
		recvMsg.Tags()[remote.ReadFailed] = true
		return ctx, err
	}
	if t.hasLifecycle && !preDecoded {
		if call := remote.UnaryCallForMessage(ctx, recvMsg); call != nil {
			if err = remote.CheckUnaryLifecycle(ri); err != nil {
				return ctx, err
			}
			readEnd = time.Now()
			call.ReadEnd = readEnd
			call.Started = true
			call.FailureStage = remote.UnaryFailurePrepare
			call.Err = call.Lifecycle.ServerBegin(ctx, call)
			if call.Err == nil {
				call.FailureStage = remote.UnaryFailureNone
			}
			// fillBasicInfoOfTTHeader already filled FromService/FromMethod from
			// the wire header. A native in-place rewrite leaves the journal empty,
			// so the final shared block is the only authority for those early
			// fields. Raw Thrift ingress keeps the values its Thrift Base filled,
			// and an error reply or log keeps the pre-begin values.
			if !t.sharedHeaders || ri.Config().TransportProtocol()&transport.TTHeader == 0 {
				remote.RefreshUnaryRPCInfo(recvMsg, conn)
			} else if call.Err == nil && call.FusedBegin == nil {
				// The fused decoder built RPCInfo from the final governed block,
				// so the second correction pass would only re-read the same values.
				remote.CorrectUnaryRPCInfo(recvMsg, conn, call.ChangedFields, call.ChangedFieldsKnown)
			}
		}
	}
	return ctx, nil
}

func (t *svrTransHandler) newCtxWithRPCInfo(ctx context.Context, conn net.Conn) (context.Context, rpcinfo.RPCInfo) {
	var ri rpcinfo.RPCInfo
	if rpcinfo.PoolEnabled() { // reuse per-connection rpcinfo
		if sc, ok := ctx.(*serverConnContext); ok {
			ri = sc.ri
		} else {
			ri = rpcinfo.GetRPCInfo(ctx)
		}
		// delayed reinitialize for faster response
	} else {
		// new rpcinfo if reuse is disabled
		ri = t.opt.InitOrResetRPCInfoFunc(nil, conn.RemoteAddr())
		ctx = rpcinfo.NewCtxWithRPCInfo(ctx, ri)
	}
	if atomic.LoadUint32(&t.inGracefulShutdown) == 1 {
		// If server is in graceful shutdown status, mark connection reset flag to all responses to let client close the connections.
		if ei := rpcinfo.AsTaggable(ri.To()); ei != nil {
			ei.SetTag(rpcinfo.ConnResetTag, "1")
		}
	}
	return ctx, ri
}

// OnRead implements the remote.ServerTransHandler interface.
// The connection should be closed after returning error.
func (t *svrTransHandler) OnRead(ctx context.Context, conn net.Conn) (err error) {
	var sc *serverConnContext
	if t.hasLifecycle {
		sc, _ = ctx.(*serverConnContext)
	}
	ctx, ri := t.newCtxWithRPCInfo(ctx, conn)
	t.ext.SetReadTimeout(ctx, conn, ri.Config(), remote.Server)
	var recvMsg remote.Message
	var sendMsg remote.Message
	var call *remote.UnaryCall
	var reuse remote.UnaryConnReuse
	var inlineReuse remote.UnaryConnInlineReuse
	var deferredReset remote.DeferredRPCInfoReset
	if t.hasLifecycle {
		var cache *serverConnCache
		if sc != nil {
			if c := sc.cache.Load(); c != nil && sameNetConn(c.conn, conn) {
				cache = c
			}
		}
		var connIDSource unaryConnIDSource
		if cache != nil {
			reuse = cache.reuse
			inlineReuse = cache.inlineReuse
			deferredReset = cache.deferredReset
			connIDSource = cache.connIDSource
		} else {
			if fast, ok := conn.(unaryConnFast); ok {
				reuse = fast
				connIDSource = fast
			} else {
				reuse, _ = conn.(remote.UnaryConnReuse)
				connIDSource, _ = conn.(unaryConnIDSource)
			}
			inlineReuse, _ = conn.(remote.UnaryConnInlineReuse)
			deferredReset, _ = conn.(remote.DeferredRPCInfoReset)
		}
		if reuse != nil {
			call = reuse.BorrowUnaryCall(t.opt.UnaryLifecycle)
		} else {
			call = remote.NewUnaryCall(t.opt.UnaryLifecycle)
		}
		call.Conn = conn
		call.ConnReuse = reuse
		call.ConnInlineReuse = inlineReuse
		if connIDSource != nil {
			call.ConnID, call.Reused = connIDSource.NextUnaryConn()
		} else if cache != nil && sc.unaryState != nil {
			call.ConnID, call.Reused = sc.unaryState.id, sc.unaryState.used
			sc.unaryState.used = true
		} else if state, ok := ctx.Value(unaryConnKey{}).(*unaryConnState); ok {
			call.ConnID, call.Reused = state.id, state.used
			state.used = true
		}
		ctx = remote.WithUnaryCall(ctx, call)
	}
	closeConnOutsideIfErr := true
	defer func() {
		var panicErr error
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			if conn != nil {
				ri := rpcinfo.GetRPCInfo(ctx)
				rService, rAddr := getRemoteInfo(ri, conn)
				klog.CtxErrorf(ctx, "KITEX: panic happened, remoteAddress=%s, remoteService=%s, error=%v\nstack=%s", rAddr, rService, r, stack)
			} else {
				klog.CtxErrorf(ctx, "KITEX: panic happened, error=%v\nstack=%s", r, stack)
			}
			panicErr = kerrors.ErrPanic.WithCauseAndStack(fmt.Errorf("[happened in OnRead] %v", r), stack)
			if err == nil {
				err = panicErr
			}
		}
		if call != nil {
			if err != nil && call.FailureStage == remote.UnaryFailureNone {
				call.FailureStage = remote.UnaryFailureSend
			}
			if call.FailureStage == remote.UnaryFailureSend && call.Err != nil {
				err = call.Err
			}
			if !call.WriteDeferred {
				err = call.CompleteServer(ctx, err)
			}
		}
		// A business failure that already wrote its exception reply (for
		// example a response FFI Reject) leaves err nil while call.Err is set.
		// Report it to the tracer without changing CompleteServer's state.
		tracerErr := err
		if tracerErr == nil && call != nil && call.Err != nil {
			tracerErr = call.Err
		}
		t.finishTracer(ctx, ri, tracerErr, conn, panicErr)
		t.finishProfiler(ctx)
		if call != nil && call.WriteDeferred {
			// An exception reply can take over the call's response slot.
			if sendMsg != call.Response {
				t.recycleMessageWithReuse(reuse, conn, sendMsg)
			}
		} else {
			t.recycleMessageInline(inlineReuse, reuse, conn, recvMsg)
			t.recycleMessageInline(inlineReuse, reuse, conn, sendMsg)
			t.resetRequestRPCInfoWith(deferredReset, ri, conn.RemoteAddr())
			if call != nil {
				t.recycleCallInline(inlineReuse, reuse, conn, call)
			}
		}
		if err != nil && !closeConnOutsideIfErr {
			// when error is not nil, outside will close conn,
			// set err to nil to indicate that this kind of error does not require closing the connection
			err = nil
		}
	}()
	ctx = t.startTracer(ctx, ri)
	ctx = t.startProfiler(ctx)
	recvMsg = t.newMessageWithReuse(reuse, conn, nil, ri, remote.Call, remote.Server, t.sharedHeaders)
	if call != nil {
		call.Request = recvMsg
		remote.SetMessageUnaryCall(recvMsg, call)
	}
	recvMsg.SetPayloadCodec(t.opt.PayloadCodec)
	ctx, err = t.transPipe.Read(ctx, conn, recvMsg)
	if err != nil {
		t.writeErrorReplyIfNeeded(ctx, recvMsg, conn, err, ri, true, true)
		// t.OnError(ctx, err, conn) will be executed at outer function when transServer close the conn
		return err
	}
	if call != nil && call.Err != nil {
		err = remote.NewTransError(remote.InternalError, call.Err)
		closeConnOutsideIfErr = t.writeErrorReplyIfNeeded(ctx, recvMsg, conn, err, ri, true, false)
		return err
	}

	// heartbeat processing
	// recvMsg.MessageType would be set to remote.Heartbeat in previous Read procedure
	// if specified codec support heartbeat
	if recvMsg.MessageType() == remote.Heartbeat {
		sendMsg = t.newMessageWithReuse(reuse, conn, nil, ri, remote.Heartbeat, remote.Server, t.sharedHeaders)
	} else {
		// reply processing
		methodInfo := ri.Invocation().MethodInfo()
		if methodInfo.OneWay() {
			sendMsg = t.newMessageWithReuse(reuse, conn, nil, ri, remote.Reply, remote.Server, t.sharedHeaders)
		} else {
			sendMsg = t.newMessageWithReuse(reuse, conn, methodInfo.NewResult(), ri, remote.Reply, remote.Server, t.sharedHeaders)
		}

		ctx, err = t.transPipe.OnMessage(ctx, recvMsg, sendMsg)
		if err != nil {
			if call != nil {
				call.Err, call.FailureStage = err, remote.UnaryFailureBusiness
			}
			// error cannot be wrapped to print here, so it must exec before NewTransError
			t.OnError(ctx, err, conn)
			err = remote.NewTransError(remote.InternalError, err)
			if closeConn := t.writeErrorReplyIfNeeded(ctx, recvMsg, conn, err, ri, false, false); closeConn {
				return err
			}
			// connection don't need to be closed when the error is return by the server handler
			closeConnOutsideIfErr = false
			return
		}
	}

	sendMsg.SetPayloadCodec(t.opt.PayloadCodec)
	if call != nil {
		remote.SetMessageUnaryCall(sendMsg, call)
	}
	if ctx, err = t.transPipe.Write(ctx, conn, sendMsg); err != nil {
		// t.OnError(ctx, err, conn) will be executed at outer function when transServer close the conn
		return err
	}
	return
}

// OnMessage implements the remote.ServerTransHandler interface.
// msg is the decoded instance, such as Arg and Result.
func (t *svrTransHandler) OnMessage(ctx context.Context, args, result remote.Message) (context.Context, error) {
	if t.hasLifecycle {
		if call := remote.UnaryCallForMessage(ctx, args); call != nil {
			call.HandlerStart = time.Now()
			defer func() { call.HandlerEnd = time.Now() }()
		}
	}
	err := t.inkHdlFunc(ctx, args.Data(), result.Data())
	return ctx, err
}

// OnActive implements the remote.ServerTransHandler interface.
func (t *svrTransHandler) OnActive(ctx context.Context, conn net.Conn) (context.Context, error) {
	sc := &serverConnContext{
		Context:     ctx,
		svcSearcher: t.svcSearcher,
	}
	if t.hasLifecycle {
		cache := &serverConnCache{conn: conn}
		if fast, ok := conn.(unaryConnFast); ok {
			cache.reuse = fast
			cache.connIDSource = fast
		} else {
			cache.reuse, _ = conn.(remote.UnaryConnReuse)
			cache.connIDSource, _ = conn.(unaryConnIDSource)
		}
		cache.inlineReuse, _ = conn.(remote.UnaryConnInlineReuse)
		cache.deferredReset, _ = conn.(remote.DeferredRPCInfoReset)
		sc.cache.Store(cache)
		if setter, ok := conn.(unaryConnIDSetter); ok {
			setter.SetUnaryConnID(remote.NextUnaryConnID())
		} else {
			sc.unaryState = &unaryConnState{id: remote.NextUnaryConnID()}
		}
	}
	// init rpcinfo
	sc.ri = t.opt.InitOrResetRPCInfoFunc(nil, conn.RemoteAddr())
	return sc, nil
}

// OnInactive implements the remote.ServerTransHandler interface.
func (t *svrTransHandler) OnInactive(ctx context.Context, conn net.Conn) {
	// recycle rpcinfo
	if sc, ok := ctx.(*serverConnContext); ok {
		if sc.cache.Load() != nil {
			sc.cache.Store(nil)
		}
		rpcinfo.PutRPCInfo(sc.ri)
		return
	}
	rpcinfo.PutRPCInfo(rpcinfo.GetRPCInfo(ctx))
}

// OnError implements the remote.ServerTransHandler interface.
func (t *svrTransHandler) OnError(ctx context.Context, err error, conn net.Conn) {
	ri := rpcinfo.GetRPCInfo(ctx)
	rService, rAddr := getRemoteInfo(ri, conn)
	if remoteClosedErr := IsRemoteClosedErr(t.ext, err, conn); remoteClosedErr != nil {
		// it should not regard error which cause by remote connection closed as server error
		if count, elapsed, allow := t.remoteClosedWarn.Observe(time.Now()); allow {
			klog.CtxWarnf(ctx, "KITEX: processing request error caused by remote connection closed, source=%s, remoteService=%s, remoteAddr=%v, error=%s, count=%d, period=%s", remoteClosedErr.Source, rService, rAddr, remoteClosedErr.Cause, count, elapsed)
		}
		if ri == nil {
			return
		}
		remote := rpcinfo.AsMutableEndpointInfo(ri.From())
		remote.SetTag(rpcinfo.RemoteClosedTag, "1")
	} else {
		var de *kerrors.DetailedError
		if ok := errors.As(err, &de); ok && de.Stack() != "" {
			klog.CtxErrorf(ctx, "KITEX: processing request error, remoteService=%s, remoteAddr=%v, error=%s\nstack=%s", rService, rAddr, err.Error(), de.Stack())
		} else {
			klog.CtxErrorf(ctx, "KITEX: processing request error, remoteService=%s, remoteAddr=%v, error=%s", rService, rAddr, err.Error())
		}
	}
}

// SetInvokeHandleFunc implements the remote.InvokeHandleFuncSetter interface.
func (t *svrTransHandler) SetInvokeHandleFunc(inkHdlFunc endpoint.Endpoint) {
	t.inkHdlFunc = inkHdlFunc
}

// SetPipeline implements the remote.ServerTransHandler interface.
func (t *svrTransHandler) SetPipeline(p *remote.TransPipeline) {
	t.transPipe = p
}

func (t *svrTransHandler) writeErrorReplyIfNeeded(
	ctx context.Context, recvMsg remote.Message, conn net.Conn, err error, ri rpcinfo.RPCInfo, doOnMessage, connReset bool,
) (shouldCloseConn bool) {
	if cn, ok := conn.(remote.IsActive); ok && !cn.IsActive() {
		// conn is closed, no need reply
		return
	}
	if methodInfo := ri.Invocation().MethodInfo(); methodInfo != nil && methodInfo.OneWay() {
		return
	}

	transErr, isTransErr := err.(*remote.TransError)
	if !isTransErr || transErr.TypeID() == remote.ProtocolError {
		if t.hasLifecycle && doOnMessage {
			if mapper, ok := t.opt.UnaryLifecycle.(remote.UnaryReadErrorMapper); ok {
				if call := remote.UnaryCallForMessage(ctx, recvMsg); call != nil {
					if mapped := mapper.MapReadError(ctx, call, err); mapped != nil {
						transErr = mapped
					}
				}
			}
		}
		if transErr == nil {
			return
		}
	}
	errMsg := t.newMessage(conn, transErr, ri, remote.Exception, remote.Server, t.sharedHeaders)
	var errCall *remote.UnaryCall
	if t.hasLifecycle {
		errCall = remote.UnaryCallForMessage(ctx, recvMsg)
		if errCall != nil {
			remote.SetMessageUnaryCall(errMsg, errCall)
		}
	}
	if t.hasLifecycle && ri.Invocation().MethodName() == "" {
		// The request failed before a method name was available. Mark the
		// reply so the Thrift codec can encode it like the sidecar's default
		// unframed binary exception.
		errMsg.Tags()[remote.EarlyException] = true
	}
	errMsg.SetPayloadCodec(t.opt.PayloadCodec)
	if t.hasLifecycle && errCall != nil {
		if decorator, ok := t.opt.UnaryLifecycle.(remote.UnaryErrorReplyDecorator); ok {
			decorator.DecorateErrorReply(ctx, errCall, errMsg, transErr)
		}
	}
	if doOnMessage {
		// if error happen before normal OnMessage, exec it to transfer header trans info into rpcinfo
		t.transPipe.OnMessage(ctx, recvMsg, errMsg)
	}
	if connReset {
		// if connection needs to be closed, set ConnResetTag to response header
		// to ensure the client won't reuse the connection.
		if ei := rpcinfo.AsTaggable(ri.To()); ei != nil {
			ei.SetTag(rpcinfo.ConnResetTag, "1")
		}
	}
	ctx, writeErr := t.transPipe.Write(ctx, conn, errMsg)
	if errCall == nil || !errCall.WriteDeferred {
		if errCall != nil && errCall.Response == errMsg {
			errCall.Response = nil
		}
		t.recycleMessage(conn, errMsg)
	}
	if writeErr != nil {
		// Keep the original read/decode error on the call: the reply failure is
		// logged here, while the request epilogue must report why the request
		// failed to parse.
		klog.CtxErrorf(ctx, "KITEX: write error reply failed, remote=%s, error=%s", conn.RemoteAddr(), writeErr.Error())
		return true
	}
	return
}

func (t *svrTransHandler) startTracer(ctx context.Context, ri rpcinfo.RPCInfo) context.Context {
	c := t.opt.TracerCtl.DoStart(ctx, ri)
	return c
}

func (t *svrTransHandler) finishTracer(ctx context.Context, ri rpcinfo.RPCInfo, err error, conn net.Conn, panicErr interface{}) {
	rpcStats := rpcinfo.AsMutableRPCStats(ri.Stats())
	if rpcStats == nil {
		return
	}
	if panicErr != nil {
		rpcStats.SetPanicked(panicErr)
	}
	if remoteClosedErr := IsRemoteClosedErr(t.ext, err, conn); remoteClosedErr != nil &&
		remoteClosedErr.Source == RemoteClosedByExtension {
		// it should not regard the error which caused by remote connection closed as server error
		err = nil
	}
	t.opt.TracerCtl.DoFinish(ctx, ri, err)
}

// resetStatsAndRPCInfo clears the per-request stats and reinitializes the
// pooled RPCInfo. It is a plain package function so the non-deferred path does
// not allocate a capturing closure.
func resetStatsAndRPCInfo(ri rpcinfo.RPCInfo, addr net.Addr, initFn func(rpcinfo.RPCInfo, net.Addr) rpcinfo.RPCInfo) {
	if ri == nil {
		return
	}
	if rpcStats := rpcinfo.AsMutableRPCStats(ri.Stats()); rpcStats != nil {
		level := ri.Stats().Level()
		rpcStats.Reset()
		rpcStats.SetLevel(level)
	}
	if rpcinfo.PoolEnabled() && initFn != nil {
		initFn(ri, addr)
	}
}

// Deferred lifecycles still need the request's byte counts and stats after
// tracing has finished. Clear them when the request state is released.
//
// A serial transport (the ingress ring pool) implements
// remote.DeferredRPCInfoReset: the completion dispatcher only stores the reset
// inputs and the connection's worker runs them before the next frame.
// Resetting the per-connection RPCInfo from the dispatcher raced the next
// request and caused "concurrent map writes" in endpointInfo.
func (t *svrTransHandler) resetRequestRPCInfoWith(deferred remote.DeferredRPCInfoReset, ri rpcinfo.RPCInfo, addr net.Addr) {
	if t.hasLifecycle && deferred != nil {
		deferred.DeferRPCInfoReset(ri, addr, t.opt.InitOrResetRPCInfoFunc)
		return
	}
	resetStatsAndRPCInfo(ri, addr, t.opt.InitOrResetRPCInfoFunc)
}

func (t *svrTransHandler) resetRequestRPCInfo(conn net.Conn, ri rpcinfo.RPCInfo, addr net.Addr) {
	if t.hasLifecycle {
		if deferred, ok := conn.(remote.DeferredRPCInfoReset); ok {
			deferred.DeferRPCInfoReset(ri, addr, t.opt.InitOrResetRPCInfoFunc)
			return
		}
	}
	resetStatsAndRPCInfo(ri, addr, t.opt.InitOrResetRPCInfoFunc)
}

func (t *svrTransHandler) startProfiler(ctx context.Context) context.Context {
	if t.opt.Profiler == nil {
		return ctx
	}
	return t.opt.Profiler.Prepare(ctx)
}

func (t *svrTransHandler) finishProfiler(ctx context.Context) {
	if t.opt.Profiler == nil {
		return
	}
	t.opt.Profiler.Untag(ctx)
}

func (t *svrTransHandler) GracefulShutdown(ctx context.Context) error {
	atomic.StoreUint32(&t.inGracefulShutdown, 1)
	if t.hasLifecycle {
		if n, ok := t.opt.UnaryLifecycle.(interface{ GracefulShutdown(context.Context) error }); ok {
			return n.GracefulShutdown(ctx)
		}
	}
	return nil
}

func getRemoteInfo(ri rpcinfo.RPCInfo, conn net.Conn) (string, net.Addr) {
	rAddr := conn.RemoteAddr()
	if ri == nil {
		return "", rAddr
	}
	if rAddr != nil && rAddr.Network() == "unix" {
		if ri.From().Address() != nil {
			rAddr = ri.From().Address()
		}
	}
	return ri.From().ServiceName(), rAddr
}
