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
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/golang/mock/gomock"

	mocksnetpoll "github.com/cloudwego/kitex/internal/mocks/netpoll"
	mocksremote "github.com/cloudwego/kitex/internal/mocks/remote"
	"github.com/cloudwego/kitex/internal/test"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/connpool"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
	"github.com/cloudwego/kitex/pkg/transmeta"
	"github.com/cloudwego/kitex/pkg/utils"
)

type nopLifecycle struct{}

func (nopLifecycle) ClientPrepare(context.Context, *remote.UnaryCall) error  { return nil }
func (nopLifecycle) ClientFinish(context.Context, *remote.UnaryCall) error   { return nil }
func (nopLifecycle) ServerBegin(context.Context, *remote.UnaryCall) error    { return nil }
func (nopLifecycle) ServerResponse(context.Context, *remote.UnaryCall) error { return nil }
func (nopLifecycle) ServerComplete(context.Context, *remote.UnaryCall) error { return nil }

// TestNewClientNoAddr test new client return err because no addr
func TestNewClientNoAddr(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// 1. prepare mock data
	ctx := context.Background()

	to := remoteinfo.NewRemoteInfo(&rpcinfo.EndpointBasicInfo{}, "")
	conf := rpcinfo.NewRPCConfig()
	ri := rpcinfo.NewRPCInfo(nil, to, rpcinfo.NewInvocation("", ""), conf, rpcinfo.NewRPCStats())

	hdlr := mocksremote.NewMockClientTransHandler(ctrl)
	connPool := connpool.NewLongPool("destService", poolCfg)
	opt := &remote.ClientOption{
		ConnPool: connPool,
		Dialer:   mocksremote.NewMockDialer(ctrl),
	}

	// 2. test
	_, err := NewClient(ctx, ri, hdlr, opt)
	test.Assert(t, err != nil, err)
	test.Assert(t, errors.Is(err, kerrors.ErrGetConnection))
}

// TestNewClient test new a client
func TestNewClient(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	addr := utils.NewNetAddr("tcp", "to")
	ri := newMockRPCInfo(addr)
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	hdlr := mocksremote.NewMockClientTransHandler(ctrl)

	conn := mocksnetpoll.NewMockConnection(ctrl)
	conn.EXPECT().RemoteAddr().Return(addr).AnyTimes()

	dialer := mocksremote.NewMockDialer(ctrl)
	dialer.EXPECT().DialTimeout(addr.Network(), addr.String(), gomock.Any()).Return(conn, nil).Times(1)

	connPool := connpool.NewLongPool("destService", poolCfg)

	opt := &remote.ClientOption{
		ConnPool: connPool,
		Dialer:   dialer,
		Option: remote.Option{
			StreamingMetaHandlers: []remote.StreamingMetaHandler{
				transmeta.ClientHTTP2Handler,
			},
		},
	}

	cli, err := NewClient(ctx, ri, hdlr, opt)
	test.Assert(t, err == nil, err)
	test.Assert(t, cli != nil, cli)
}

type unaryIdentifiedConn struct {
	net.Conn
	idCalls int
}

func (c *unaryIdentifiedConn) ConnID() uint64 {
	c.idCalls++
	return 37
}

func TestUnaryConnIDOptional(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		hasID   bool
	}{
		{"disabled", false, true},
		{"identified", true, true},
		{"custom_pool_without_id", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			addr := utils.NewNetAddr("tcp", "to")
			ri := newMockRPCInfo(addr)
			ctx := context.Background()
			call := remote.NewUnaryCall(nil)
			defer call.Recycle()
			if tc.enabled {
				ctx = remote.WithUnaryCall(ctx, call)
			}
			var conn net.Conn = mocksnetpoll.NewMockConnection(ctrl)
			identified := &unaryIdentifiedConn{Conn: conn}
			if tc.hasID {
				conn = identified
			}
			pool := mocksremote.NewMockConnPool(ctrl)
			pool.EXPECT().Get(gomock.Any(), addr.Network(), addr.String(), gomock.Any()).Return(conn, nil)
			pool.EXPECT().Put(conn).Return(nil)
			cli, err := NewClient(ctx, ri, nil, &remote.ClientOption{ConnPool: pool, Option: remote.Option{UnaryLifecycle: nopLifecycle{}}})
			if err != nil {
				t.Fatal(err)
			}
			wantID, wantCalls := uint64(0), 0
			if tc.enabled && tc.hasID {
				wantID, wantCalls = 37, 1
			}
			if call.ConnID != wantID || identified.idCalls != wantCalls {
				t.Fatalf("ConnID=%d calls=%d, want %d/%d", call.ConnID, identified.idCalls, wantID, wantCalls)
			}
			c := cli.(*client)
			c.connManager.ReleaseConn(nil, ri)
			c.connManager = nil
			cli.Recycle()
		})
	}
}

func newMockRPCInfo(addr net.Addr) rpcinfo.RPCInfo {
	from := rpcinfo.NewEndpointInfo("from", "method", nil, nil)
	to := remoteinfo.NewRemoteInfo(&rpcinfo.EndpointBasicInfo{}, "")
	to.SetInstance(discovery.NewInstance(addr.Network(), addr.String(), discovery.DefaultWeight, nil))
	conf := rpcinfo.NewRPCConfig()
	ri := rpcinfo.NewRPCInfo(from, to, rpcinfo.NewInvocation("", ""), conf, rpcinfo.NewRPCStats())

	return ri
}

func newMockOption(ctrl *gomock.Controller, addr net.Addr) *remote.ClientOption {
	conn := mocksnetpoll.NewMockConnection(ctrl)
	conn.EXPECT().RemoteAddr().Return(addr).AnyTimes()
	conn.EXPECT().IsActive().Return(true).AnyTimes()
	conn.EXPECT().Close().Return(nil).AnyTimes()

	dialer := mocksremote.NewMockDialer(ctrl)
	dialer.EXPECT().DialTimeout(gomock.Any(), gomock.Any(), gomock.Any()).Return(conn, nil).AnyTimes()

	connPool := connpool.NewLongPool("destService", poolCfg)

	opt := &remote.ClientOption{
		ConnPool: connPool,
		Dialer:   dialer,
	}

	return opt
}

// TestSend test send msg
func TestSend(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// 1. prepare mock data
	ctx := context.Background()
	addr := utils.NewNetAddr("tcp", "to")
	ri := newMockRPCInfo(addr)

	var sendMsg remote.Message
	hdlr := mocksremote.NewMockClientTransHandler(ctrl)
	hdlr.EXPECT().Write(gomock.Any(), gomock.Any(), sendMsg).Return(ctx, nil).MinTimes(1)

	opt := newMockOption(ctrl, addr)

	cli, err := NewClient(ctx, ri, hdlr, opt)
	test.Assert(t, err == nil, err)
	test.Assert(t, cli != nil, cli)

	// 2. test
	err = cli.Send(ctx, ri, sendMsg)
	test.Assert(t, err == nil, err)
}

// TestSendErr test send return err because write fail
func TestSendErr(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// 1. prepare mock data
	addr := utils.NewNetAddr("tcp", "to")
	ri := newMockRPCInfo(addr)
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	var sendMsg remote.Message
	errMsg := "mock test send err"

	hdlr := mocksremote.NewMockClientTransHandler(ctrl)
	hdlr.EXPECT().Write(gomock.Any(), gomock.Any(), sendMsg).Return(ctx, errors.New(errMsg)).MinTimes(1)

	opt := newMockOption(ctrl, addr)

	conn := mocksnetpoll.NewMockConnection(ctrl)
	conn.EXPECT().RemoteAddr().Return(addr).AnyTimes()
	conn.EXPECT().Close().Return(nil).Times(1)

	dialer := mocksremote.NewMockDialer(ctrl)
	dialer.EXPECT().DialTimeout(addr.Network(), addr.String(), gomock.Any()).Return(conn, nil).Times(1)
	opt.Dialer = dialer

	// 2. test
	cli, err := NewClient(ctx, ri, hdlr, opt)
	test.Assert(t, err == nil, err)
	test.Assert(t, cli != nil, cli)

	err = cli.Send(ctx, ri, sendMsg)
	test.Assert(t, err != nil, err)
	test.Assert(t, err.Error() == errMsg)
}

// TestRecv test recv msg
func TestRecv(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx := context.Background()

	addr := utils.NewNetAddr("tcp", "to")
	ri := newMockRPCInfo(addr)

	var resp interface{}
	msg := remote.NewMessage(resp, ri, remote.Call, remote.Client)

	hdlr := mocksremote.NewMockClientTransHandler(ctrl)
	hdlr.EXPECT().Read(gomock.Any(), gomock.Any(), msg).Return(ctx, nil).MinTimes(1)
	hdlr.EXPECT().OnMessage(gomock.Any(), gomock.Any(), gomock.Any()).Return(ctx, nil).AnyTimes()

	opt := newMockOption(ctrl, addr)

	cli, err := NewClient(ctx, ri, hdlr, opt)
	test.Assert(t, err == nil, err)
	test.Assert(t, cli != nil, cli)

	err = cli.Recv(ctx, ri, msg)
	test.Assert(t, err == nil, err)

	readErr := errors.New("read failed")
	onMessageErr := errors.New("on message failed")

	hdlr = mocksremote.NewMockClientTransHandler(ctrl)
	hdlr.EXPECT().Read(gomock.Any(), gomock.Any(), gomock.Any()).Return(ctx, readErr).AnyTimes()
	hdlr.EXPECT().OnMessage(gomock.Any(), gomock.Any(), gomock.Any()).Return(ctx, onMessageErr).AnyTimes()

	cli, err = NewClient(ctx, ri, hdlr, opt)
	test.Assert(t, err == nil, err)
	test.Assert(t, cli != nil, cli)

	err = cli.Recv(ctx, ri, msg)
	test.Assert(t, err == readErr, err)
}

type slotRecorder struct {
	decisions []bool
}

func (s *slotRecorder) Finish(reuse bool) { s.decisions = append(s.decisions, reuse) }

func TestRecvFinishesSlotOnce(t *testing.T) {
	for _, mode := range []string{"ok", "reset", "error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			ri := newMockRPCInfo(utils.NewNetAddr("tcp", "to"))
			msg := remote.NewMessage(nil, ri, remote.Reply, remote.Client)
			defer remote.RecycleMessage(msg)
			call := remote.NewUnaryCall(nil)
			ctx := remote.WithUnaryCall(context.Background(), call)
			slot := &slotRecorder{}
			call.PendingReuse = slot
			handler := mocksremote.NewMockClientTransHandler(ctrl)
			handler.EXPECT().Read(ctx, nil, msg).Return(ctx, nil)
			handler.EXPECT().OnMessage(ctx, nil, msg).DoAndReturn(func(ctx context.Context, _, _ remote.Message) (context.Context, error) {
				if len(slot.decisions) != 0 {
					t.Fatal("slot released before OnMessage")
				}
				switch mode {
				case "panic":
					panic("handler")
				case "error":
					return ctx, errors.New("handler")
				case "reset":
					remoteinfo.AsRemoteInfo(ri.To()).ForceSetTag(rpcinfo.ConnResetTag, "1")
				}
				return ctx, nil
			})
			func() {
				defer call.Recycle()
				defer func() {
					if p := recover(); (mode == "panic" && p != "handler") || (mode != "panic" && p != nil) {
						t.Fatalf("unexpected panic result: %v", p)
					}
				}()
				c := client{transHdlr: handler, hasLifecycle: true}
				err := c.Recv(ctx, ri, msg)
				if (err != nil) != (mode == "error") {
					t.Fatalf("Recv: %v", err)
				}
			}()
			if len(slot.decisions) != 1 || slot.decisions[0] != (mode == "ok") {
				t.Fatalf("slot release decisions: %v", slot.decisions)
			}
		})
	}
}

// TestRecvOneWay test recv own way msg
func TestRecvOneWay(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx := context.Background()

	addr := utils.NewNetAddr("tcp", "to")
	ri := newMockRPCInfo(addr)

	hdlr := mocksremote.NewMockClientTransHandler(ctrl)

	opt := newMockOption(ctrl, addr)
	opt.ConnPool = nil

	conn := mocksnetpoll.NewMockConnection(ctrl)
	conn.EXPECT().RemoteAddr().Return(addr).AnyTimes()
	conn.EXPECT().Close().Return(nil).MinTimes(1)
	dialer := mocksremote.NewMockDialer(ctrl)
	dialer.EXPECT().DialTimeout(gomock.Any(), gomock.Any(), gomock.Any()).Return(conn, nil).AnyTimes()
	opt.Dialer = dialer

	cli, err := NewClient(ctx, ri, hdlr, opt)
	test.Assert(t, err == nil, err)
	test.Assert(t, cli != nil, cli)

	err = cli.Recv(ctx, ri, nil)
	test.Assert(t, err == nil, err)
}

// TestRecycle test recycle
func TestRecycle(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx := context.Background()

	addr := utils.NewNetAddr("tcp", "to")
	ri := newMockRPCInfo(addr)

	hdlr := mocksremote.NewMockClientTransHandler(ctrl)

	opt := newMockOption(ctrl, addr)

	cli, err := NewClient(ctx, ri, hdlr, opt)
	test.Assert(t, err == nil, err)
	test.Assert(t, cli != nil, cli)

	cli.Recycle()
	afterCli, ok := cli.(*client)
	test.Assert(t, ok)
	test.Assert(t, afterCli.transHdlr == nil)
	test.Assert(t, afterCli.conn == nil)
	test.Assert(t, afterCli.connManager == nil)
}

// TestRecvOnMessageClassification pins the OnMessage error mapping: a
// fully decoded response whose metadata phase fails with an ordinary error or a
// handler-owned cancel/deadline becomes a non-retryable internal exception, a
// BizStatusError is published on the invocation and returned as a success, and
// only a genuinely finished attempt passes its context error through.
func TestRecvOnMessageClassification(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	addr := utils.NewNetAddr("tcp", "to")
	bizErr := kerrors.NewBizStatusError(731, "business failure")

	run := func(t *testing.T, attemptErr, onMessageErr error, presetBiz kerrors.BizStatusErrorIface) (error, rpcinfo.RPCInfo) {
		t.Helper()
		ri := newMockRPCInfo(addr)
		if presetBiz != nil {
			if setter, ok := ri.Invocation().(rpcinfo.InvocationSetter); ok {
				setter.SetBizStatusErr(presetBiz)
			}
		}
		msg := remote.NewMessage(nil, ri, remote.Reply, remote.Client)
		defer remote.RecycleMessage(msg)
		call := remote.NewUnaryCall(nil)
		defer call.Recycle()
		if attemptErr != nil {
			actx := remote.NewAttemptContext(context.Background(), call, 0)
			actx.Cancel(attemptErr)
			defer actx.Close()
		}
		ctx := remote.WithUnaryCall(context.Background(), call)

		hdlr := mocksremote.NewMockClientTransHandler(ctrl)
		hdlr.EXPECT().Read(gomock.Any(), gomock.Any(), msg).Return(ctx, nil)
		hdlr.EXPECT().OnMessage(gomock.Any(), gomock.Any(), msg).Return(ctx, onMessageErr)

		opt := newMockOption(ctrl, addr)
		opt.UnaryLifecycle = nopLifecycle{}
		cli, err := NewClient(ctx, ri, hdlr, opt)
		if err != nil {
			t.Fatal(err)
		}
		err = cli.Recv(ctx, ri, msg)
		cli.Recycle()
		return err, ri
	}

	internal := func(t *testing.T, name string, err error) {
		t.Helper()
		if !errors.Is(err, kerrors.ErrInternalException) {
			t.Fatalf("%s: Recv error = %v, want internal", name, err)
		}
		if errors.Is(err, kerrors.ErrRPCTimeout) || errors.Is(err, kerrors.ErrCanceledByBusiness) {
			t.Fatalf("%s: Recv error = %v, must not look like a timeout", name, err)
		}
	}

	t.Run("ordinary", func(t *testing.T) {
		err, _ := run(t, nil, errors.New("metadata failed"), nil)
		internal(t, "ordinary", err)
	})
	t.Run("biz", func(t *testing.T) {
		err, ri := run(t, nil, bizErr, nil)
		if err != nil {
			t.Fatalf("BizStatusError must be delivered via the invocation, got %v", err)
		}
		if got := ri.Invocation().BizStatusErr(); got != bizErr {
			t.Fatalf("invocation biz status = %v, want %v", got, bizErr)
		}
	})
	t.Run("biz does not override the server status", func(t *testing.T) {
		err, ri := run(t, nil, kerrors.NewBizStatusError(733, "handler"), bizErr)
		if err != nil {
			t.Fatalf("BizStatusError must be delivered via the invocation, got %v", err)
		}
		if got := ri.Invocation().BizStatusErr(); got != bizErr {
			t.Fatalf("invocation biz status = %v, want the server %v", got, bizErr)
		}
	})
	t.Run("handler canceled", func(t *testing.T) {
		err, _ := run(t, nil, context.Canceled, nil)
		internal(t, "handler canceled", err)
	})
	t.Run("handler deadline", func(t *testing.T) {
		err, _ := run(t, nil, context.DeadlineExceeded, nil)
		internal(t, "handler deadline", err)
	})
	t.Run("handler rpc timeout", func(t *testing.T) {
		err, _ := run(t, nil, kerrors.ErrRPCTimeout.WithCause(context.DeadlineExceeded), nil)
		internal(t, "handler rpc timeout", err)
	})
	t.Run("handler retry error", func(t *testing.T) {
		err, _ := run(t, nil, kerrors.ErrRetry.WithCause(errors.New("inner retry")), nil)
		internal(t, "handler retry error", err)
		if errors.Is(err, kerrors.ErrRetry) {
			t.Fatalf("inner ErrRetry leaked through the internal wrapper: %v", err)
		}
	})
	t.Run("handler nested retry error", func(t *testing.T) {
		err, _ := run(t, nil, fmt.Errorf("wrap: %w", kerrors.ErrRetry), nil)
		internal(t, "handler nested retry error", err)
		if errors.Is(err, kerrors.ErrRetry) {
			t.Fatalf("nested ErrRetry leaked through the internal wrapper: %v", err)
		}
	})
	t.Run("attempt canceled", func(t *testing.T) {
		err, _ := run(t, context.Canceled, context.Canceled, nil)
		if !errors.Is(err, context.Canceled) || errors.Is(err, kerrors.ErrInternalException) {
			t.Fatalf("attempt cancel = %v, want the real context.Canceled", err)
		}
	})
	t.Run("attempt deadline", func(t *testing.T) {
		err, _ := run(t, context.DeadlineExceeded, context.DeadlineExceeded, nil)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, kerrors.ErrInternalException) {
			t.Fatalf("attempt deadline = %v, want the real context.DeadlineExceeded", err)
		}
	})
}

type metaTimeoutErr struct{}

func (metaTimeoutErr) Error() string   { return "meta synthetic timeout" }
func (metaTimeoutErr) Timeout() bool   { return true }
func (metaTimeoutErr) Temporary() bool { return true }

// TestInternalMetaErrorContextChain pins the context chain: a custom ReadMeta returning a
// context/deadline or Timeout() bool error is wrapped as an internal failure
// whose cause chain no longer matches the original context sentinels, so a
// custom ErrorRetryWithCtx cannot re-deliver a request the server answered.
func TestInternalMetaErrorContextChain(t *testing.T) {
	cases := []struct {
		name string
		in   error
	}{
		{"connection", kerrors.ErrGetConnection},
		{"wrapped connection", fmt.Errorf("meta: %w", kerrors.ErrGetConnection)},
		{"wrapped EOF", fmt.Errorf("meta: %w", io.EOF)},
		{"unexpected EOF", io.ErrUnexpectedEOF},
		{"closed connection", net.ErrClosed},
		{"deadline", context.DeadlineExceeded},
		{"wrapped deadline", fmt.Errorf("meta: %w", context.DeadlineExceeded)},
		{"canceled", context.Canceled},
		{"wrapped canceled", fmt.Errorf("meta: %w", context.Canceled)},
		{"timeout method", metaTimeoutErr{}},
		{"wrapped timeout method", fmt.Errorf("meta: %w", metaTimeoutErr{})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := internalMetaError(tc.in)
			if !errors.Is(err, kerrors.ErrInternalException) {
				t.Fatalf("%v mapped to %v, want internal", tc.in, err)
			}
			if os.IsTimeout(err) {
				t.Fatalf("%v still matches os.IsTimeout", tc.in)
			}
			var ne net.Error
			if errors.As(err, &ne) {
				t.Fatalf("%v still exposes a net.Error", tc.in)
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				t.Fatalf("%v still matches a context sentinel", tc.in)
			}
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("%v still matches a transport sentinel", tc.in)
			}
			if kerrors.IsTimeoutError(err) {
				t.Fatalf("%v still looks like a retryable timeout", tc.in)
			}
			if errors.Is(err, tc.in) {
				t.Fatalf("%v kept its original cause in the chain", tc.in)
			}
			if !strings.Contains(err.Error(), tc.in.Error()) {
				t.Fatalf("%v lost its diagnostic text: %v", tc.in, err)
			}
		})
	}

	// A plain handler error keeps its cause (existing behavior) and stays
	// non-retryable.
	plain := errors.New("read meta failed")
	err := internalMetaError(plain)
	if !errors.Is(err, kerrors.ErrInternalException) {
		t.Fatalf("plain error mapped to %v, want internal", err)
	}
	if !errors.Is(err, plain) {
		t.Fatal("plain handler error lost its cause")
	}
}
