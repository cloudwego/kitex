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
	"net"
	"time"

	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/klog"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/stats"
)

// NewDefaultCliTransHandler to provide default impl of cliTransHandler, it can be reused in netpoll, shm-ipc, framework-sdk extensions
func NewDefaultCliTransHandler(opt *remote.ClientOption, ext Extension) (remote.ClientTransHandler, error) {
	return &cliTransHandler{
		opt:          opt,
		codec:        opt.Codec,
		ext:          ext,
		hasLifecycle: opt.UnaryLifecycle != nil,
	}, nil
}

type cliTransHandler struct {
	opt          *remote.ClientOption
	codec        remote.Codec
	transPipe    *remote.TransPipeline
	ext          Extension
	hasLifecycle bool
}

// Write implements the remote.ClientTransHandler interface.
func (t *cliTransHandler) Write(ctx context.Context, conn net.Conn, sendMsg remote.Message) (nctx context.Context, err error) {
	var bufWriter remote.ByteBuffer
	rpcinfo.Record(ctx, sendMsg.RPCInfo(), stats.WriteStart, nil)
	defer func() {
		var call *remote.UnaryCall
		if t.hasLifecycle {
			call = remote.UnaryCallFromContext(ctx)
		}
		var finishNow time.Time
		ri := sendMsg.RPCInfo()
		if call != nil {
			finishNow = time.Now()
		}
		if call != nil && !call.WriteStart.IsZero() {
			call.WriteEnd = finishNow
		}
		t.ext.ReleaseBuffer(bufWriter, err)
		if call != nil {
			rpcinfo.RecordAt(ctx, ri, stats.WriteFinish, err, finishNow)
		} else {
			rpcinfo.Record(ctx, ri, stats.WriteFinish, err)
		}
	}()

	bufWriter = t.ext.NewWriteByteBuffer(ctx, conn, sendMsg)
	sendMsg.SetPayloadCodec(t.opt.PayloadCodec)
	err = t.codec.Encode(ctx, sendMsg, bufWriter)
	if err != nil {
		return ctx, err
	}
	if t.hasLifecycle {
		if call := remote.UnaryCallFromContext(ctx); call != nil {
			now := time.Now()
			if call.Attempt != nil {
				if err = call.Attempt.CheckBeforeSend(now); err != nil {
					return ctx, err
				}
			}
			call.WriteStart = now
		}
	}
	return ctx, bufWriter.Flush()
}

// Read implements the remote.ClientTransHandler interface.
func (t *cliTransHandler) Read(ctx context.Context, conn net.Conn, recvMsg remote.Message) (nctx context.Context, err error) {
	var bufReader remote.ByteBuffer
	rpcinfo.Record(ctx, recvMsg.RPCInfo(), stats.ReadStart, nil)
	defer func() {
		var call *remote.UnaryCall
		if t.hasLifecycle {
			call = remote.UnaryCallFromContext(ctx)
		}
		var finishNow time.Time
		ri := recvMsg.RPCInfo()
		if call != nil {
			finishNow = time.Now()
		}
		if call != nil {
			if p := recover(); p != nil {
				// A panic inside the response path already consumed the reply;
				// report it as internal so the default error handler cannot
				// classify it as a retryable network failure (119).
				err = kerrors.NewUnaryHandlerError(rpcinfo.ClientPanicToErr(ctx, p, ri, false))
				nctx = ctx
			}
			call.ReadEnd = finishNow
			// A deadline/cancel that fired during the blocking read is the
			// attempt outcome; the self-close read error is only its symptom.
			// Keep finish and caller on the same error.
			if call.Attempt != nil {
				if ctxErr := call.Attempt.Err(); ctxErr != nil {
					err = ctxErr
				}
			}
			if err != nil {
				call.FailureStage = remote.UnaryFailureReceive
				if remote.IsThriftApplicationException(recvMsg, err) {
					call.FailureStage = remote.UnaryFailureBusiness
				}
			}
			err = call.FinishClient(ctx, err)
			if err == nil || remote.IsThriftApplicationException(recvMsg, err) {
				remote.RefreshUnaryRPCInfo(recvMsg, conn)
			}
		}
		t.ext.ReleaseBuffer(bufReader, err)
		if call != nil {
			rpcinfo.RecordAt(ctx, ri, stats.ReadFinish, err, finishNow)
		} else {
			rpcinfo.Record(ctx, ri, stats.ReadFinish, err)
		}
	}()

	t.ext.SetReadTimeout(ctx, conn, recvMsg.RPCInfo().Config(), recvMsg.RPCRole())
	bufReader = t.ext.NewReadByteBuffer(ctx, conn, recvMsg)
	recvMsg.SetPayloadCodec(t.opt.PayloadCodec)
	err = t.codec.Decode(ctx, recvMsg, bufReader)
	if err != nil {
		if t.ext.IsTimeoutErr(err) {
			err = kerrors.ErrRPCTimeout.WithCause(err)
		}
		return ctx, err
	}

	return ctx, nil
}

// OnMessage implements the remote.ClientTransHandler interface.
func (t *cliTransHandler) OnMessage(ctx context.Context, args, result remote.Message) (context.Context, error) {
	// do nothing
	return ctx, nil
}

// OnInactive implements the remote.ClientTransHandler interface.
func (t *cliTransHandler) OnInactive(ctx context.Context, conn net.Conn) {
	// ineffective now and do nothing
}

// OnError implements the remote.ClientTransHandler interface.
func (t *cliTransHandler) OnError(ctx context.Context, err error, conn net.Conn) {
	if pe, ok := err.(*kerrors.DetailedError); ok {
		klog.CtxErrorf(ctx, "KITEX: send request error, remote=%s, error=%s\nstack=%s", conn.RemoteAddr(), err.Error(), pe.Stack())
	} else {
		klog.CtxErrorf(ctx, "KITEX: send request error, remote=%s, error=%s", conn.RemoteAddr(), err.Error())
	}
}

// SetPipeline implements the remote.ClientTransHandler interface.
func (t *cliTransHandler) SetPipeline(p *remote.TransPipeline) {
	t.transPipe = p
}
