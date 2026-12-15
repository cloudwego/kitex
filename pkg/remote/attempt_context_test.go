package remote

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

func TestAttemptContextParentCancelPropagates(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	call := NewUnaryCall(nil)
	actx := NewAttemptContext(parent, call, 0)
	defer actx.Close()
	defer call.Recycle()

	done := actx.Done()
	if done == nil {
		t.Fatal("parent Done channel not visible before Init")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("parent cancel did not close Done")
	}
	if !errors.Is(actx.Err(), context.Canceled) {
		t.Fatalf("Err=%v", actx.Err())
	}
}

func TestAttemptContextCancelBeforeHookRunsImmediately(t *testing.T) {
	actx := NewAttemptContext(context.Background(), nil, 0)
	defer actx.Close()

	actx.Cancel(context.Canceled)
	ran := 0
	actx.SetCancelHook(func() { ran++ })
	if ran != 1 {
		t.Fatalf("hook ran %d times after cancel", ran)
	}
}

func TestAttemptContextClearWaitsForInFlightHook(t *testing.T) {
	actx := NewAttemptContext(context.Background(), nil, 0)
	defer actx.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	actx.SetCancelHook(func() {
		close(started)
		<-release
	})
	go actx.Cancel(context.Canceled)
	<-started

	cleared := make(chan struct{})
	go func() {
		actx.ClearCancelHook()
		close(cleared)
	}()
	select {
	case <-cleared:
		t.Fatal("ClearCancelHook returned while the hook was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-cleared:
	case <-time.After(time.Second):
		t.Fatal("ClearCancelHook did not return after the hook finished")
	}
}

type finishCounter struct{ finishes int }

func (f *finishCounter) ClientPrepare(context.Context, *UnaryCall) error  { return nil }
func (f *finishCounter) ClientFinish(context.Context, *UnaryCall) error   { f.finishes++; return nil }
func (f *finishCounter) ServerBegin(context.Context, *UnaryCall) error    { return nil }
func (f *finishCounter) ServerResponse(context.Context, *UnaryCall) error { return nil }
func (f *finishCounter) ServerComplete(context.Context, *UnaryCall) error { return nil }

func TestUnaryCallFinishesOnce(t *testing.T) {
	lc := &finishCounter{}
	call := NewUnaryCall(lc)
	call.Started = true
	actx := NewAttemptContext(context.Background(), call, 0)
	defer actx.Close()
	defer call.Recycle()

	call.FinishClient(context.Background(), nil)
	call.FinishClient(context.Background(), nil)
	if lc.finishes != 1 {
		t.Fatalf("ClientFinish called %d times", lc.finishes)
	}
}

func TestClientCallContextInheritsCancellation(t *testing.T) {
	parent, cancel := context.WithCancelCause(context.Background())
	inbound := WithUnaryCall(parent, &UnaryCall{})
	ri := rpcinfo.NewRPCInfo(nil, nil, nil, nil, nil)
	child := rpcinfo.NewCtxWithClientRPCInfo(inbound, ri)
	if rpcinfo.GetRPCInfo(child) != ri || UnaryCallFromContext(child) != nil ||
		UnaryCallFromContext(inbound) == nil || child.Done() != parent.Done() {
		t.Fatal("incorrect call scope")
	}
	cause := errors.New("caller canceled")
	cancel(cause)
	if child.Err() != context.Canceled || context.Cause(child) != cause {
		t.Fatal("caller cancellation was lost")
	}
}

func BenchmarkClientCallContext(b *testing.B) {
	parent := WithUnaryCall(context.Background(), &UnaryCall{})
	ri := rpcinfo.NewRPCInfo(nil, nil, nil, nil, nil)
	for _, tc := range []struct {
		name string
		bind func(context.Context, rpcinfo.RPCInfo) context.Context
	}{
		{"original", rpcinfo.NewCtxWithRPCInfo},
		{"scoped", rpcinfo.NewCtxWithClientRPCInfo},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ctx := tc.bind(parent, ri)
				_ = rpcinfo.GetRPCInfo(ctx)
				_ = UnaryCallFromContext(ctx)
			}
		})
	}
}

func TestAttemptContextCancelBeforeParentDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Second} {
		parent, cancel := context.WithTimeout(context.Background(), time.Minute)
		a := NewAttemptContext(parent, nil, timeout)
		a.Init()
		done := a.Done()
		called := make(chan struct{})
		a.SetCancelHook(func() { close(called) })
		cancel()
		select {
		case <-called:
		case <-time.After(time.Second):
			t.Fatal("cancel hook was not called")
		}
		select {
		case <-done:
		default:
			t.Fatal("attempt was not canceled")
		}
		if a.Err() != context.Canceled {
			t.Fatal(a.Err())
		}
		a.Close()
	}
}
