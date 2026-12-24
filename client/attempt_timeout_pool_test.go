package client

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAttemptTaskParentDeadlineKeepsCause(t *testing.T) {
	cause := errors.New("parent deadline")
	parent, cancel := context.WithTimeoutCause(context.Background(), 30*time.Millisecond, cause)
	defer cancel()
	deadline, _ := parent.Deadline()
	seen := make(chan error, 1)
	task := newAttemptTimeoutTask(parent, time.Second, nil, nil, func(ctx context.Context, _, _ any) error {
		<-ctx.Done()
		seen <- context.Cause(ctx)
		return ctx.Err()
	})
	if dl, ok := task.ctx.Deadline(); !ok || !dl.Equal(deadline) || !task.timerDeadline.After(dl) {
		t.Fatalf("parent=%v reported=%v alarm=%v", deadline, dl, task.timerDeadline)
	}
	go task.Run()
	_, canceled, err := task.Wait()
	if got := <-seen; got != cause || err != context.DeadlineExceeded || !canceled {
		t.Fatalf("cause=%v canceled=%v err=%v", got, canceled, err)
	}
}

func TestAttemptTaskRPCTimeoutIndependent(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ctx, alarm := newAttemptTimeoutContext(parent, time.Second)
	if dl, ok := ctx.Deadline(); !ok || !dl.Equal(alarm) || time.Until(dl) > time.Second {
		t.Fatalf("reported=%v alarm=%v", dl, alarm)
	}
	negCtx, negAlarm := newAttemptTimeoutContext(parent, -time.Second)
	if !negAlarm.IsZero() {
		t.Fatalf("negative timeout armed alarm=%v, want zero", negAlarm)
	}
	if dl, ok := negCtx.Deadline(); !ok || time.Until(dl) < 30*time.Second {
		t.Fatalf("negative timeout corrupted deadline=%v ok=%v", dl, ok)
	}
}

func TestAttemptWorkerCompletionSemantics(t *testing.T) {
	for _, budget := range []time.Duration{0, time.Second} {
		for _, response := range []error{nil, errors.New("read metadata"), errors.New("application exception")} {
			parent, cancel := context.WithCancel(context.Background())
			task := newAttemptTimeoutTask(parent, budget, nil, nil, func(ctx context.Context, _, _ any) error {
				cancel()
				return response
			})
			go task.Run()
			<-task.ctx.Done()
			ctx, canceled, err := task.Wait()
			if err != context.Canceled || ctx.Err() != context.Canceled || !canceled {
				t.Fatalf("budget=%v, response=%v, canceled=%v, err=%v, ctx.Err=%v", budget, response, canceled, err, ctx.Err())
			}
		}
	}
	for _, parentExpires := range []bool{true, false} {
		parent := context.Background()
		if parentExpires {
			var cancel context.CancelFunc
			parent, cancel = context.WithDeadline(parent, time.Now().Add(-time.Second))
			defer cancel()
		}
		task := newAttemptTimeoutTask(parent, time.Second, nil, nil, noop)
		if !parentExpires {
			task.timerDeadline = time.Now().Add(-time.Second)
		}
		go task.Run()
		<-task.ctx.Done()
		ctx, canceled, err := task.Wait()
		if err != context.DeadlineExceeded || ctx.Err() != context.DeadlineExceeded || !canceled {
			t.Fatalf("parent expires=%v, canceled=%v, err=%v ctx.Err=%v", parentExpires, canceled, err, ctx.Err())
		}
	}
	for _, response := range []error{nil, errors.New("completed"), context.Canceled} {
		parent, cancel := context.WithCancel(context.Background())
		task := newAttemptTimeoutTask(parent, time.Second, nil, nil, func(context.Context, any, any) error { return response })
		go task.Run()
		<-task.ctx.Done()
		cancel()
		_, canceled, err := task.Wait()
		if err != response || canceled {
			t.Fatalf("completion changed from %v to %v (canceled=%v) after normal completion", response, err, canceled)
		}
	}
}
