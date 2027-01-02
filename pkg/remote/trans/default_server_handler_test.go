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
	"net"
	"strings"
	"testing"

	"github.com/golang/mock/gomock"

	"github.com/cloudwego/kitex/internal/mocks"
	mockmessage "github.com/cloudwego/kitex/internal/mocks/message"
	remotemocks "github.com/cloudwego/kitex/internal/mocks/remote"
	"github.com/cloudwego/kitex/internal/mocks/stats"
	"github.com/cloudwego/kitex/internal/test"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

var (
	svcInfo     = mocks.ServiceInfo()
	svcSearcher = remotemocks.NewDefaultSvcSearcher()
)

func TestDefaultSvrTransHandler(t *testing.T) {
	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}

	tagEncode, tagDecode := 0, 0
	opt := &remote.ServerOption{
		Codec: &MockCodec{
			EncodeFunc: func(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
				tagEncode++
				test.Assert(t, out == buf)
				return nil
			},
			DecodeFunc: func(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
				tagDecode++
				test.Assert(t, in == buf)
				return nil
			},
		},
		SvcSearcher: svcSearcher,
	}

	handler, err := NewDefaultSvrTransHandler(opt, ext)
	test.Assert(t, err == nil)

	ctx := context.Background()
	conn := &mocks.Conn{}
	msg := &mockmessage.MockMessage{
		RPCInfoFunc: func() rpcinfo.RPCInfo {
			return newMockRPCInfo()
		},
	}
	ctx, err = handler.Write(ctx, conn, msg)
	test.Assert(t, ctx != nil, ctx)
	test.Assert(t, err == nil, err)
	test.Assert(t, tagEncode == 1, tagEncode)
	test.Assert(t, tagDecode == 0, tagDecode)

	ctx, err = handler.Read(ctx, conn, msg)
	test.Assert(t, ctx != nil, ctx)
	test.Assert(t, err == nil, err)
	test.Assert(t, tagEncode == 1, tagEncode)
	test.Assert(t, tagDecode == 1, tagDecode)
}

func TestSvrTransHandlerBizError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockTracer := stats.NewMockTracer(ctrl)
	mockTracer.EXPECT().Start(gomock.Any()).DoAndReturn(func(ctx context.Context) context.Context { return ctx }).AnyTimes()
	mockTracer.EXPECT().Finish(gomock.Any()).DoAndReturn(func(ctx context.Context) {
		err := rpcinfo.GetRPCInfo(ctx).Stats().Error()
		test.Assert(t, err != nil)
	}).AnyTimes()

	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}

	tracerCtl := &rpcinfo.TraceController{}
	tracerCtl.Append(mockTracer)
	opt := &remote.ServerOption{
		Codec: &MockCodec{
			EncodeFunc: func(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
				return nil
			},
			DecodeFunc: func(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
				mink := msg.RPCInfo().Invocation().(rpcinfo.InvocationSetter)
				mink.SetServiceName(mocks.MockServiceName)
				mink.SetMethodName(mocks.MockMethod)
				mink.SetMethodInfo(svcInfo.MethodInfo(context.Background(), mocks.MockMethod))
				return nil
			},
		},
		SvcSearcher: svcSearcher,
		TracerCtl:   tracerCtl,
		InitOrResetRPCInfoFunc: func(ri rpcinfo.RPCInfo, addr net.Addr) rpcinfo.RPCInfo {
			rpcinfo.AsMutableEndpointInfo(ri.From()).SetAddress(addr)
			return ri
		},
	}
	ri := rpcinfo.NewRPCInfo(rpcinfo.EmptyEndpointInfo(), rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{}),
		rpcinfo.NewInvocation("", mocks.MockMethod), nil, rpcinfo.NewRPCStats())
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	svrHandler, err := NewDefaultSvrTransHandler(opt, ext)
	pl := remote.NewTransPipeline(svrHandler)
	svrHandler.SetPipeline(pl)
	if setter, ok := svrHandler.(remote.InvokeHandleFuncSetter); ok {
		setter.SetInvokeHandleFunc(func(ctx context.Context, req, resp interface{}) (err error) {
			return kerrors.ErrBiz.WithCause(errors.New("mock"))
		})
	}
	test.Assert(t, err == nil)
	err = svrHandler.OnRead(ctx, &mocks.Conn{})
	test.Assert(t, err == nil)
}

func TestSvrTransHandlerReadErr(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockTracer := stats.NewMockTracer(ctrl)
	mockTracer.EXPECT().Start(gomock.Any()).DoAndReturn(func(ctx context.Context) context.Context { return ctx }).AnyTimes()
	mockTracer.EXPECT().Finish(gomock.Any()).DoAndReturn(func(ctx context.Context) {
		err := rpcinfo.GetRPCInfo(ctx).Stats().Error()
		test.Assert(t, err != nil)
	}).AnyTimes()

	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}

	mockErr := errors.New("mock")
	tracerCtl := &rpcinfo.TraceController{}
	tracerCtl.Append(mockTracer)
	opt := &remote.ServerOption{
		Codec: &MockCodec{
			EncodeFunc: func(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
				return nil
			},
			DecodeFunc: func(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
				return mockErr
			},
		},
		SvcSearcher: svcSearcher,
		TracerCtl:   tracerCtl,
		InitOrResetRPCInfoFunc: func(ri rpcinfo.RPCInfo, addr net.Addr) rpcinfo.RPCInfo {
			rpcinfo.AsMutableEndpointInfo(ri.From()).SetAddress(addr)
			return ri
		},
	}
	ri := rpcinfo.NewRPCInfo(rpcinfo.EmptyEndpointInfo(), rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{}),
		rpcinfo.NewInvocation("", mocks.MockMethod), nil, rpcinfo.NewRPCStats())
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	svrHandler, err := NewDefaultSvrTransHandler(opt, ext)
	test.Assert(t, err == nil)
	pl := remote.NewTransPipeline(svrHandler)
	svrHandler.SetPipeline(pl)
	err = svrHandler.OnRead(ctx, &mocks.Conn{})
	test.Assert(t, err != nil)
	test.Assert(t, errors.Is(err, mockErr))
}

func TestSvrTransHandlerReadPanic(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockTracer := stats.NewMockTracer(ctrl)
	mockTracer.EXPECT().Start(gomock.Any()).DoAndReturn(func(ctx context.Context) context.Context { return ctx }).AnyTimes()
	mockTracer.EXPECT().Finish(gomock.Any()).DoAndReturn(func(ctx context.Context) {
		err := rpcinfo.GetRPCInfo(ctx).Stats().Error()
		test.Assert(t, err != nil)
	}).AnyTimes()

	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}

	tracerCtl := &rpcinfo.TraceController{}
	tracerCtl.Append(mockTracer)
	opt := &remote.ServerOption{
		Codec: &MockCodec{
			EncodeFunc: func(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
				return nil
			},
			DecodeFunc: func(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
				panic("mock")
			},
		},
		SvcSearcher: svcSearcher,
		TracerCtl:   tracerCtl,
		InitOrResetRPCInfoFunc: func(ri rpcinfo.RPCInfo, addr net.Addr) rpcinfo.RPCInfo {
			rpcinfo.AsMutableEndpointInfo(ri.From()).SetAddress(addr)
			return ri
		},
	}
	ri := rpcinfo.NewRPCInfo(rpcinfo.EmptyEndpointInfo(), rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{}),
		rpcinfo.NewInvocation("", ""), nil, rpcinfo.NewRPCStats())
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	svrHandler, err := NewDefaultSvrTransHandler(opt, ext)
	test.Assert(t, err == nil)
	pl := remote.NewTransPipeline(svrHandler)
	svrHandler.SetPipeline(pl)
	err = svrHandler.OnRead(ctx, &mocks.Conn{})
	test.Assert(t, err != nil)
	test.Assert(t, strings.Contains(err.Error(), "panic"))
}

func TestSvrTransHandlerOnErrorClosedConn(t *testing.T) {
	ri := newMockRPCInfo()
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)
	handler, err := NewDefaultSvrTransHandler(&remote.ServerOption{}, &MockExtension{})
	test.Assert(t, err == nil, err)

	handler.OnError(ctx, errors.New("encode failed"), &connWithActive{})

	tag, ok := ri.From().Tag(rpcinfo.RemoteClosedTag)
	test.Assert(t, ok)
	test.Assert(t, tag == "1", tag)
}

func TestSvrTransHandlerFinishTracerByConnectionState(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	flattenedErr := errors.New("flattened encode error")
	mockTracer := stats.NewMockTracer(ctrl)
	mockTracer.EXPECT().Finish(gomock.Any()).Do(func(ctx context.Context) {
		test.Assert(t, errors.Is(rpcinfo.GetRPCInfo(ctx).Stats().Error(), flattenedErr))
	})
	tracerCtl := &rpcinfo.TraceController{}
	tracerCtl.Append(mockTracer)

	rawHandler, err := NewDefaultSvrTransHandler(&remote.ServerOption{TracerCtl: tracerCtl}, &MockExtension{})
	test.Assert(t, err == nil, err)
	handler := rawHandler.(*svrTransHandler)
	ri := newMockRPCInfo()
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	handler.finishTracer(ctx, ri, flattenedErr, &connWithActive{}, nil)
}

func TestSvrTransHandlerFinishTracerByExtension(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	remoteClosedErr := errors.New("remote closed")
	mockTracer := stats.NewMockTracer(ctrl)
	mockTracer.EXPECT().Finish(gomock.Any()).Do(func(ctx context.Context) {
		test.Assert(t, rpcinfo.GetRPCInfo(ctx).Stats().Error() == nil)
	})
	tracerCtl := &rpcinfo.TraceController{}
	tracerCtl.Append(mockTracer)

	rawHandler, err := NewDefaultSvrTransHandler(
		&remote.ServerOption{TracerCtl: tracerCtl},
		&MockExtension{IsRemoteClosedErrFunc: func(err error) bool {
			return errors.Is(err, remoteClosedErr)
		}},
	)
	test.Assert(t, err == nil, err)
	handler := rawHandler.(*svrTransHandler)
	ri := newMockRPCInfo()
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	handler.finishTracer(ctx, ri, remoteClosedErr, &connWithActive{active: true}, nil)
}

func TestSvrTransHandlerOnReadHeartbeat(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockTracer := stats.NewMockTracer(ctrl)
	mockTracer.EXPECT().Start(gomock.Any()).DoAndReturn(func(ctx context.Context) context.Context { return ctx }).AnyTimes()
	mockTracer.EXPECT().Finish(gomock.Any()).DoAndReturn(func(ctx context.Context) {
		err := rpcinfo.GetRPCInfo(ctx).Stats().Error()
		test.Assert(t, err == nil)
	}).AnyTimes()

	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}

	tracerCtl := &rpcinfo.TraceController{}
	tracerCtl.Append(mockTracer)
	opt := &remote.ServerOption{
		Codec: &MockCodec{
			EncodeFunc: func(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
				if msg.MessageType() != remote.Heartbeat {
					return errors.New("response is not of MessageType Heartbeat")
				}
				return nil
			},
			DecodeFunc: func(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
				msg.SetMessageType(remote.Heartbeat)
				return nil
			},
		},
		SvcSearcher: svcSearcher,
		TracerCtl:   tracerCtl,
		InitOrResetRPCInfoFunc: func(ri rpcinfo.RPCInfo, addr net.Addr) rpcinfo.RPCInfo {
			rpcinfo.AsMutableEndpointInfo(ri.From()).SetAddress(addr)
			return ri
		},
	}
	ri := rpcinfo.NewRPCInfo(rpcinfo.EmptyEndpointInfo(), rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{}),
		rpcinfo.NewInvocation("", mocks.MockMethod), nil, rpcinfo.NewRPCStats())
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	svrHandler, err := NewDefaultSvrTransHandler(opt, ext)
	test.Assert(t, err == nil)
	pl := remote.NewTransPipeline(svrHandler)
	svrHandler.SetPipeline(pl)
	err = svrHandler.OnRead(ctx, &mocks.Conn{})
	test.Assert(t, err == nil)
}

type deferredResetConn struct {
	net.Conn
	calls int
}

func (c *deferredResetConn) DeferRPCInfoReset(ri rpcinfo.RPCInfo, addr net.Addr, initFn func(rpcinfo.RPCInfo, net.Addr) rpcinfo.RPCInfo) {
	c.calls++
}

// TestResetRequestRPCInfoZeroAlloc asserts that handing the reset to a serial
// transport's connection does not allocate a capturing closure per request.
func TestResetRequestRPCInfoZeroAlloc(t *testing.T) {
	opt := &remote.ServerOption{
		InitOrResetRPCInfoFunc: func(ri rpcinfo.RPCInfo, addr net.Addr) rpcinfo.RPCInfo {
			return ri
		},
	}
	handler, err := NewDefaultSvrTransHandler(opt, &MockExtension{})
	test.Assert(t, err == nil)
	sh := handler.(*svrTransHandler)
	sh.hasLifecycle = true
	ri := rpcinfo.NewRPCInfo(rpcinfo.EmptyEndpointInfo(), rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{}),
		rpcinfo.NewInvocation("", mocks.MockMethod), nil, rpcinfo.NewRPCStats())
	conn := &deferredResetConn{}
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	allocs := testing.AllocsPerRun(1000, func() {
		sh.resetRequestRPCInfo(conn, ri, addr)
	})
	if allocs != 0 {
		t.Fatalf("resetRequestRPCInfo allocs = %v, want 0", allocs)
	}
	if conn.calls == 0 {
		t.Fatal("deferred reset was never handed to the connection")
	}
}

func TestDefaultSvrTransHandlerNilStats(t *testing.T) {
	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return buf },
		NewReadByteBufferFunc:  func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return buf },
	}
	opt := &remote.ServerOption{
		Codec: &MockCodec{
			EncodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error { return nil },
			DecodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error { return nil },
		},
		SvcSearcher: svcSearcher,
	}
	handler, err := NewDefaultSvrTransHandler(opt, ext)
	test.Assert(t, err == nil)

	ri := rpcinfo.NewRPCInfo(
		rpcinfo.EmptyEndpointInfo(),
		rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{Method: mocks.MockMethod}),
		rpcinfo.NewInvocation("", mocks.MockMethod),
		rpcinfo.NewRPCConfig(),
		nil,
	)
	msg := &mockmessage.MockMessage{RPCInfoFunc: func() rpcinfo.RPCInfo { return ri }}
	ctx, err := handler.Write(context.Background(), &mocks.Conn{}, msg)
	test.Assert(t, err == nil, err)
	_, err = handler.Read(ctx, &mocks.Conn{}, msg)
	test.Assert(t, err == nil, err)
}

func TestDefaultSvrTransHandlerUncomparableConn(t *testing.T) {
	ri := rpcinfo.NewRPCInfo(
		rpcinfo.EmptyEndpointInfo(),
		rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{Method: mocks.MockMethod}),
		rpcinfo.NewInvocation("", mocks.MockMethod),
		rpcinfo.NewRPCConfig(),
		rpcinfo.NewRPCStats(),
	)
	opt := &remote.ServerOption{
		InitOrResetRPCInfoFunc: func(rpcinfo.RPCInfo, net.Addr) rpcinfo.RPCInfo { return ri },
		SvcSearcher:            svcSearcher,
		Codec: &MockCodec{
			EncodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error { return nil },
			DecodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error { return nil },
		},
	}
	ext := &MockExtension{
		NewReadByteBufferFunc:  func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return remote.NewReaderWriterBuffer(64) },
		NewWriteByteBufferFunc: func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return remote.NewReaderWriterBuffer(64) },
		SetReadTimeoutFunc:     func(context.Context, net.Conn, rpcinfo.RPCConfig, remote.RPCRole) {},
	}
	handler, err := NewDefaultSvrTransHandler(opt, ext)
	test.Assert(t, err == nil, err)

	valConn := mocks.Conn{}
	ctx, err := handler.OnActive(context.Background(), valConn)
	test.Assert(t, err == nil, err)
	sth := handler.(*svrTransHandler)
	_, gotRI := sth.newCtxWithRPCInfo(ctx, valConn)
	test.Assert(t, gotRI == ri)
	handler.OnInactive(ctx, valConn)
}

type dummyUnaryLifecycle struct{ remote.UnaryLifecycle }

func TestDefaultSvrTransHandlerServerConnContextNoConnPin(t *testing.T) {
	newHandler := func(lc remote.UnaryLifecycle, ri rpcinfo.RPCInfo) (*svrTransHandler, *remote.ServerOption) {
		opt := &remote.ServerOption{
			InitOrResetRPCInfoFunc: func(rpcinfo.RPCInfo, net.Addr) rpcinfo.RPCInfo {
				return ri
			},
			SvcSearcher: svcSearcher,
			Codec: &MockCodec{
				EncodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error { return nil },
				DecodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error { return nil },
			},
		}
		ext := &MockExtension{
			NewReadByteBufferFunc:  func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return remote.NewReaderWriterBuffer(64) },
			NewWriteByteBufferFunc: func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return remote.NewReaderWriterBuffer(64) },
			SetReadTimeoutFunc:     func(context.Context, net.Conn, rpcinfo.RPCConfig, remote.RPCRole) {},
		}
		h, err := NewDefaultSvrTransHandler(opt, ext)
		test.Assert(t, err == nil, err)
		pl := remote.NewTransPipeline(h)
		h.SetPipeline(pl)
		sth := h.(*svrTransHandler)
		if lc != nil {
			sth.opt.Option.UnaryLifecycle = lc
			sth.hasLifecycle = true
		}
		return sth, opt
	}

	newRI := func() rpcinfo.RPCInfo {
		return rpcinfo.NewRPCInfo(
			rpcinfo.EmptyEndpointInfo(),
			rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{Method: mocks.MockMethod}),
			rpcinfo.NewInvocation("", mocks.MockMethod),
			rpcinfo.NewRPCConfig(),
			rpcinfo.NewRPCStats(),
		)
	}

	t.Run("non_proxyless_never_caches_conn", func(t *testing.T) {
		ri := newRI()
		sth, _ := newHandler(nil, ri)
		conn := &deferredResetConn{Conn: &mocks.Conn{}}
		ctx, err := sth.OnActive(context.Background(), conn)
		test.Assert(t, err == nil, err)
		sc, ok := ctx.(*serverConnContext)
		test.Assert(t, ok)
		test.Assert(t, sc.cache.Load() == nil)
		_, gotRI := sth.newCtxWithRPCInfo(ctx, conn)
		test.Assert(t, gotRI == ri)
		sth.OnInactive(ctx, conn)
		test.Assert(t, sc.cache.Load() == nil)
	})

	t.Run("proxyless_clears_conn_cache_on_inactive", func(t *testing.T) {
		ri := newRI()
		sth, _ := newHandler(&dummyUnaryLifecycle{}, ri)
		conn := &deferredResetConn{Conn: &mocks.Conn{}}
		ctx, err := sth.OnActive(context.Background(), conn)
		test.Assert(t, err == nil, err)
		sc, ok := ctx.(*serverConnContext)
		test.Assert(t, ok)
		test.Assert(t, sc.cache.Load() != nil)

		bgCtx := context.WithValue(ctx, struct{}{}, 1)
		test.Assert(t, rpcinfo.GetRPCInfo(bgCtx) == ri)
		test.Assert(t, remote.GetServiceSearcher(bgCtx) == svcSearcher)

		sth.OnInactive(ctx, conn)
		test.Assert(t, sc.cache.Load() == nil)
		test.Assert(t, rpcinfo.GetRPCInfo(bgCtx) == ri)
		test.Assert(t, remote.GetServiceSearcher(bgCtx) == svcSearcher)
	})

	t.Run("proxyless_uncomparable_conn_and_mismatch", func(t *testing.T) {
		ri := newRI()
		sth, _ := newHandler(&dummyUnaryLifecycle{}, ri)
		valConn := mocks.Conn{}
		otherConn := &mocks.Conn{}
		ctx, err := sth.OnActive(context.Background(), valConn)
		test.Assert(t, err == nil, err)
		sc, ok := ctx.(*serverConnContext)
		test.Assert(t, ok)
		c := sc.cache.Load()
		test.Assert(t, c != nil)
		test.Assert(t, sameNetConn(c.conn, c.conn))
		test.Assert(t, !sameNetConn(c.conn, otherConn))
		_, gotRI := sth.newCtxWithRPCInfo(ctx, otherConn)
		test.Assert(t, gotRI == ri)
		sth.OnInactive(ctx, otherConn)
		test.Assert(t, sc.cache.Load() == nil)
	})

	t.Run("unwrap_server_conn_context_respects_unary_state", func(t *testing.T) {
		parent := context.WithValue(context.Background(), struct{}{}, "conn")
		scNoState := &serverConnContext{Context: parent}
		next, ok := remote.UnwrapServerFrameworkContext(scNoState)
		test.Assert(t, ok && next == parent)

		scWithState := &serverConnContext{Context: parent, unaryState: &unaryConnState{id: 1}}
		next, ok = remote.UnwrapServerFrameworkContext(scWithState)
		test.Assert(t, !ok && next == scWithState)
	})
}
