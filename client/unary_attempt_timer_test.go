package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cloudwego/kitex/pkg/remote"
)

func TestUnaryLifecycleSingleTimer(t *testing.T) {
	ctx := remote.NewAttemptContext(context.Background(), nil, time.Minute)
	defer ctx.Close()
	var timer unaryAttemptTimer
	defer timer.stop()
	timer.arm(ctx)
	first, deadline, done := timer.timer, timer.deadline, ctx.Done()
	if first == nil || done == nil {
		t.Fatal("prepare was not armed")
	}
	ctx.SetDeadline(time.Hour)
	timer.arm(ctx)
	if timer.timer != first || !timer.deadline.Equal(deadline) || ctx.Done() != done {
		t.Fatal("prepare deadline or channel was replaced")
	}
	ctx.SetDeadline(15 * time.Millisecond)
	timer.arm(ctx)
	if timer.timer != first || !timer.deadline.Before(deadline) {
		t.Fatal("did not reuse timer for the tighter deadline")
	}
	select {
	case <-done:
		if ctx.Err() != context.DeadlineExceeded {
			t.Fatal(ctx.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("shorter I/O deadline was ignored")
	}
}

func TestUnaryLifecycleTimerExpiredBeforeIO(t *testing.T) {
	ctx := remote.NewAttemptContext(context.Background(), nil, time.Hour)
	defer ctx.Close()
	var timer unaryAttemptTimer
	defer timer.stop()
	timer.arm(ctx)
	ctx.SetDeadline(-time.Second)
	timer.arm(ctx)
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatal("expired attempt left runnable")
	}
}

func TestUnaryLifecycleTimerParent(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := remote.NewAttemptContext(parent, nil, 0)
	defer ctx.Close()
	var timer unaryAttemptTimer
	defer timer.stop()
	timer.arm(ctx)
	if timer.timer != nil {
		t.Fatal("unexpected local deadline")
	}
	ctx.SetDeadline(time.Minute)
	timer.arm(ctx)
	cancel()
	select {
	case <-ctx.Done():
		if ctx.Err() != context.Canceled {
			t.Fatal(ctx.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("lost parent cancel")
	}
}

type derivedCtxKey struct{}

func TestUnaryAttemptParentCause(t *testing.T) {
	stop := errors.New("parent deadline")
	parent, cancel := context.WithTimeoutCause(context.Background(), 80*time.Millisecond, stop)
	defer cancel()
	a := remote.NewAttemptContext(parent, nil, 40*time.Millisecond)
	defer a.Close()
	var timer unaryAttemptTimer
	defer timer.stop()
	timer.arm(a)
	a.SetDeadline(time.Second)
	timer.rearm(a)
	if timer.timer != nil {
		t.Fatal("a duplicate attempt timer could mask the parent cause")
	}
	child, cancelChild := context.WithCancelCause(a)
	cancelChild(errors.New("write only"))
	ctx := remote.WithUnaryMetaValues(a, context.WithValue(child, derivedCtxKey{}, "kept"))
	select {
	case <-ctx.Done():
		if ctx.Err() != context.DeadlineExceeded || context.Cause(ctx) != stop || ctx.Value(derivedCtxKey{}) != "kept" {
			t.Fatalf("err=%v cause=%v value=%v", ctx.Err(), context.Cause(ctx), ctx.Value(derivedCtxKey{}))
		}
	case <-time.After(time.Second):
		t.Fatal("lost the parent deadline")
	}
}

// TestDetachDerivedLifetime pins the lifetime contract: values added by
// WriteMeta survive, but a derived deadline/cancel never reaches the I/O phase.
func TestDetachDerivedLifetime(t *testing.T) {
	t.Run("nil shadows parent without hiding cause", func(t *testing.T) {
		base, cancel := context.WithCancelCause(context.WithValue(context.Background(), derivedCtxKey{}, "old"))
		defer cancel(nil)
		child, stop := context.WithCancel(base)
		stop()
		cause := errors.New("parent")
		cancel(cause)
		for _, values := range []context.Context{child, context.WithoutCancel(child)} {
			got := remote.WithUnaryMetaValues(base, context.WithValue(values, derivedCtxKey{}, nil))
			if got.Value(derivedCtxKey{}) != nil || context.Cause(got) != cause {
				t.Fatalf("value=%v cause=%v", got.Value(derivedCtxKey{}), context.Cause(got))
			}
		}
	})

	t.Run("nil derived returns the base", func(t *testing.T) {
		base, cancel := context.WithCancel(context.Background())
		defer cancel()
		if got := remote.WithUnaryMetaValues(base, nil); got != base {
			t.Fatalf("nil derived = %v, want the base context", got)
		}
	})

	t.Run("same context returns the base", func(t *testing.T) {
		base, cancel := context.WithCancel(context.Background())
		defer cancel()
		if got := remote.WithUnaryMetaValues(base, base); got != base {
			t.Fatalf("same context = %v, want the base context", got)
		}
	})

	t.Run("pure values keep the derived context", func(t *testing.T) {
		base, cancel := context.WithCancel(context.Background())
		defer cancel()
		derived := context.WithValue(base, derivedCtxKey{}, "kept")
		got := remote.WithUnaryMetaValues(base, derived)
		if got != derived {
			t.Fatalf("pure WithValue was wrapped: %T", got)
		}
		if v := got.Value(derivedCtxKey{}); v != "kept" {
			t.Fatalf("value = %v, want kept", v)
		}
		if got.Done() != base.Done() {
			t.Fatal("pure WithValue changed the Done channel")
		}
	})

	t.Run("derived deadline keeps values on the base lifetime", func(t *testing.T) {
		base, baseCancel := context.WithTimeout(context.Background(), time.Second)
		defer baseCancel()
		child, childCancel := context.WithTimeout(base, 10*time.Millisecond)
		defer childCancel()
		child = context.WithValue(child, derivedCtxKey{}, "kept")

		got := remote.WithUnaryMetaValues(base, child)
		if got == child {
			t.Fatal("derived context still owns the attempt lifetime")
		}
		if v := got.Value(derivedCtxKey{}); v != "kept" {
			t.Fatalf("value = %v, want kept", v)
		}
		if got.Done() != base.Done() {
			t.Fatal("derived deadline leaked its Done channel")
		}
		dl, ok := got.Deadline()
		if !ok {
			t.Fatal("base deadline lost")
		}
		baseDL, _ := base.Deadline()
		if !dl.Equal(baseDL) {
			t.Fatalf("deadline = %v, want %v", dl, baseDL)
		}

		// Wait past the child deadline: the detached context must stay live.
		time.Sleep(20 * time.Millisecond)
		if err := got.Err(); err != nil {
			t.Fatalf("detached context expired with the child: %v", err)
		}

		baseCancel()
		<-got.Done()
		if !errors.Is(got.Err(), context.Canceled) {
			t.Fatalf("detached Err = %v, want the base cancel", got.Err())
		}
	})

	t.Run("canceled child keeps the base lifetime", func(t *testing.T) {
		base, baseCancel := context.WithCancel(context.Background())
		child, childCancel := context.WithCancel(base)
		childCancel()
		child = context.WithValue(child, derivedCtxKey{}, "kept")

		got := remote.WithUnaryMetaValues(base, child)
		if err := got.Err(); err != nil {
			t.Fatalf("detached context inherited the child cancel: %v", err)
		}
		if v := got.Value(derivedCtxKey{}); v != "kept" {
			t.Fatalf("value = %v, want kept", v)
		}
		baseCancel()
		<-got.Done()
		if !errors.Is(got.Err(), context.Canceled) {
			t.Fatalf("detached Err = %v, want the base cancel", got.Err())
		}
	})

	t.Run("past child deadline keeps the base lifetime", func(t *testing.T) {
		base, baseCancel := context.WithTimeout(context.Background(), time.Second)
		defer baseCancel()
		child, childCancel := context.WithDeadline(base, time.Now().Add(-time.Second))
		childCancel()

		got := remote.WithUnaryMetaValues(base, child)
		if err := got.Err(); err != nil {
			t.Fatalf("detached context inherited the past deadline: %v", err)
		}
	})

	t.Run("no deadlines anywhere", func(t *testing.T) {
		base := context.Background()
		child, childCancel := context.WithCancel(base)
		childCancel()
		got := remote.WithUnaryMetaValues(base, child)
		if err := got.Err(); err != nil {
			t.Fatalf("detached context inherited the child cancel: %v", err)
		}
		if got.Done() != nil {
			t.Fatal("detached context invented a Done channel")
		}
	})
}

// TestDetachDerivedLifetimeAllocs pins the zero-allocation common path: the
// built-in handlers return either the same context or a pure WithValue child,
// and neither may allocate per request.
func TestDetachDerivedLifetimeAllocs(t *testing.T) {
	base := context.Background()
	value := context.WithValue(base, derivedCtxKey{}, "kept")
	if got := testing.AllocsPerRun(100, func() {
		if remote.WithUnaryMetaValues(base, base) != base {
			t.Fatal("same context changed")
		}
	}); got != 0 {
		t.Fatalf("same-context path allocates %v per call", got)
	}
	if got := testing.AllocsPerRun(100, func() {
		if remote.WithUnaryMetaValues(base, value) != value {
			t.Fatal("pure WithValue was wrapped")
		}
	}); got != 0 {
		t.Fatalf("pure-WithValue path allocates %v per call", got)
	}
}
