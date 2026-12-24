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

package remotecli

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
)

// Client implementation may be different between mux and non-mux clients.
type Client interface {
	// RPCInfo as param just avoid to get it from ctx
	Send(ctx context.Context, ri rpcinfo.RPCInfo, req remote.Message) (err error)
	Recv(ctx context.Context, ri rpcinfo.RPCInfo, resp remote.Message) (err error)
	Recycle()
}

var clientPool = &sync.Pool{
	New: func() interface{} {
		return new(client)
	},
}

type client struct {
	transHdlr    remote.TransHandler
	connManager  *ConnWrapper
	conn         net.Conn
	unary        bool
	hasLifecycle bool
	writeCtx     context.Context
}

// NewClient creates a new Client using the given params.
func NewClient(ctx context.Context, ri rpcinfo.RPCInfo, handler remote.TransHandler, opt *remote.ClientOption) (Client, error) {
	cm := NewConnWrapper(opt.ConnPool)
	var err error
	// used by streaming unary
	for _, shdlr := range opt.StreamingMetaHandlers {
		ctx, err = shdlr.OnConnectStream(ctx)
		if err != nil {
			cm.zero()
			connWrapperPool.Put(cm)
			return nil, err
		}
	}
	dialer := opt.Dialer
	hasLifecycle := opt.UnaryLifecycle != nil
	var call *remote.UnaryCall
	if hasLifecycle {
		call = remote.UnaryCallFromContext(ctx)
	}
	if call != nil {
		call.ConnectStart = time.Now()
		dialer = call.Dialer(dialer)
	}
	rawConn, err := cm.GetConn(ctx, dialer, ri)
	if call != nil {
		call.ConnectEnd, call.Conn = time.Now(), rawConn
		if err != nil {
			call.FailureStage = remote.UnaryFailureConnect
		} else if identified, ok := cm.conn.(interface{ ConnID() uint64 }); ok {
			call.ConnID = identified.ConnID()
		} else if opt.ConnPool == nil {
			call.ConnID = remote.NextUnaryConnID()
		}
	}
	if err != nil {
		cm.zero()
		connWrapperPool.Put(cm)
		if errors.Is(err, kerrors.ErrGetConnection) {
			return nil, err
		}
		return nil, kerrors.ErrGetConnection.WithCause(err)
	}
	cli := clientPool.Get().(*client)
	cli.init(handler, cm, rawConn)
	cli.unary = call != nil
	cli.hasLifecycle = hasLifecycle
	return cli, nil
}

func (c *client) Recycle() {
	if c.unary && c.connManager != nil {
		c.connManager.ReleaseConn(errors.New("client recycled before IO completed"), nil)
	}
	c.transHdlr = nil
	c.connManager = nil
	c.conn = nil
	c.unary = false
	c.hasLifecycle = false
	c.writeCtx = nil
	clientPool.Put(c)
}

func (c *client) init(handler remote.TransHandler, cm *ConnWrapper, conn net.Conn) {
	c.transHdlr = handler
	c.connManager = cm
	c.conn = conn
}

// Send is blocked.
func (c *client) Send(ctx context.Context, ri rpcinfo.RPCInfo, req remote.Message) (err error) {
	written, err := c.transHdlr.Write(ctx, c.conn, req)
	if err == nil && c.hasLifecycle && remote.UnaryCallFromContext(ctx) == nil && remote.IsUnaryThrift(ri) {
		// Unary lifecycle Send and Recv are separate calls. Carry the values
		// from WriteMeta across that boundary without adopting its timeout.
		c.writeCtx = written
	}
	if err != nil {
		if c.hasLifecycle {
			if call := remote.UnaryCallFromContext(ctx); call != nil {
				call.FailureStage = remote.UnaryFailureSend
				if call.Attempt != nil {
					if ctxErr := call.Attempt.Err(); ctxErr != nil {
						err = ctxErr
					}
				}
				err = call.FinishClient(ctx, err)
				if call.Attempt != nil {
					call.Attempt.ClearCancelHook()
				}
			}
		}
		c.connManager.ReleaseConn(err, ri)
		c.connManager = nil
	}
	return err
}

// Recv is blocked.
func (c *client) Recv(ctx context.Context, ri rpcinfo.RPCInfo, resp remote.Message) (err error) {
	releaseRI := ri
	// resp is nil means oneway
	if resp != nil {
		if c.writeCtx != nil {
			ctx = remote.WithUnaryMetaValues(ctx, c.writeCtx)
		}
		ctx, err = c.transHdlr.Read(ctx, c.conn, resp)
		var call *remote.UnaryCall
		if c.hasLifecycle {
			call = remote.UnaryCallFromContext(ctx)
		}
		if call != nil {
			err = call.FinishClient(ctx, err)
		}
		// Only the unary lifecycle changes reply metadata/retry handling.
		// Ordinary Thrift clients (including SHMIPC) keep the upstream path.
		if call != nil {
			reuse := false
			if err == nil {
				_, err = c.transHdlr.OnMessage(ctx, nil, resp)
				if err != nil {
					// A BizStatusError is the framework's standard business
					// outcome: publish it on the invocation and let the client
					// deliver it as-is instead of a retryable wrapper (119).
					// An already parsed server biz-status stays authoritative;
					// only the explicit SetBizStatusErr setter may override it.
					if bizErr, ok := kerrors.FromBizStatusError(err); ok {
						if setter, ok := ri.Invocation().(rpcinfo.InvocationSetter); ok {
							if ri.Invocation().BizStatusErr() == nil {
								setter.SetBizStatusErr(bizErr)
							}
							err = nil
						}
					}
				}
				if err != nil {
					// The frame decoded successfully. A response-metadata
					// failure must stay a business-stage error: a raw error
					// here would be classified as a retryable network receive
					// failure (119) and could re-deliver the request. Only a
					// genuinely finished attempt explains the failure; a
					// handler-owned cancel/deadline stays internal.
					var attemptErr error
					if call != nil && call.Attempt != nil {
						attemptErr = call.Attempt.Err()
					}
					if attemptErr != nil {
						err = attemptErr
					} else {
						err = internalMetaError(err)
					}
				}
				reuse = err == nil
			} else if remote.IsThriftApplicationException(resp, err) {
				// A legal TApplicationException is a decoded business failure:
				// run OnMessage exactly once so its response metadata is
				// delivered, but keep the original exception as the outcome.
				_, metaErr := c.transHdlr.OnMessage(ctx, nil, resp)
				reuse = metaErr == nil
				if !reuse {
					_, reuse = kerrors.FromBizStatusError(metaErr)
					if !reuse {
						// Disallow ConnKeepTag on a failed metadata callback.
						releaseRI = nil
					}
				}
			}
			if call != nil && (call.PendingReuse != nil || call.KeepOnError) {
				_, reset := ri.To().Tag(rpcinfo.ConnResetTag)
				keep := reuse && !reset && (call.Attempt == nil || call.Attempt.Err() == nil)
				if keep && call.KeepOnError {
					if to := remoteinfo.AsRemoteInfo(ri.To()); to != nil {
						to.ForceSetTag(rpcinfo.ConnKeepTag, "1")
					}
				}
				call.FinishPendingReuse(keep)
			}
		} else {
			c.transHdlr.OnMessage(ctx, nil, resp)
		}
	} else {
		// Wait for the request to be flushed out before closing the connection.
		// 500us is an acceptable duration to keep a minimal loss rate at best effort.
		time.Sleep(time.Millisecond / 2)
	}

	if c.hasLifecycle {
		if call := remote.UnaryCallFromContext(ctx); call != nil && call.Attempt != nil {
			// The hook must be gone before the connection returns to the pool.
			// ClearCancelHook waits for an in-flight hook, so a concurrent parent
			// cancel cannot close a connection that is already reusable.
			call.Attempt.ClearCancelHook()
		}
	}
	if c.connManager != nil {
		c.connManager.ReleaseConn(err, releaseRI)
		c.connManager = nil
	}
	return err
}

func internalMetaError(err error) error {
	return kerrors.NewUnaryHandlerError(err)
}
