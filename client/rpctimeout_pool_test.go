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

package client

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/kitex/internal/test"
)

func TestTimeoutPool(t *testing.T) {
	ctx := context.Background()
	maxIdle := 2
	maxIdleTime := 100 * time.Millisecond
	p := newTimeoutPool(maxIdle, maxIdleTime)
	var (
		sum  int32
		wg   sync.WaitGroup
		size int32 = 100
	)
	test.Assert(t, p.Size() == 0)
	for i := int32(0); i < size; i++ {
		wg.Add(1)
		go func() {
			ctx, err := p.RunTask(ctx, time.Second,
				nil, nil, func(ctx context.Context, req, resp interface{}) error {
					defer wg.Done()
					atomic.AddInt32(&sum, 1)
					return nil
				})
			test.Assert(t, err == nil && ctx.Err() == context.Canceled, err, ctx.Err())
		}()
	}
	wg.Wait()
	test.Assert(t, atomic.LoadInt32(&sum) == size)
	test.Assert(t, p.Size() != 0)
	time.Sleep(2 * maxIdleTime)
	test.Assert(t, p.Size() == 0, p.Size())
}

func noop(ctx context.Context, req, resp interface{}) error { return nil }

func BenchmarkTimeoutPool(b *testing.B) {
	maxIdleWorkers := runtime.GOMAXPROCS(0)
	ctx := context.Background()
	p := newTimeoutPool(maxIdleWorkers, 10*time.Millisecond)
	b.RunParallel(func(b *testing.PB) {
		for b.Next() {
			p.RunTask(ctx, time.Second, nil, nil, noop)
			for int(p.Size()) > maxIdleWorkers {
				runtime.Gosched()
			}
		}
	})
}

func TestTask(t *testing.T) {
	t.Run("parent deadline keeps its cause", func(t *testing.T) {
		cause := errors.New("parent deadline")
		parent, cancel := context.WithTimeoutCause(context.Background(), 30*time.Millisecond, cause)
		defer cancel()
		deadline, _ := parent.Deadline()
		seen := make(chan error, 1)
		task := newTimeoutTask(parent, time.Second, nil, nil, func(ctx context.Context, _, _ any) error {
			<-ctx.Done()
			seen <- context.Cause(ctx)
			return ctx.Err()
		})
		if dl, ok := task.ctx.Deadline(); !ok || !dl.Equal(deadline) || !task.timerDeadline.After(dl) {
			t.Fatalf("parent=%v reported=%v alarm=%v", deadline, dl, task.timerDeadline)
		}
		go task.Run()
		_, err := task.Wait()
		if got := <-seen; got != cause || err != context.DeadlineExceeded {
			t.Fatalf("cause=%v err=%v", got, err)
		}
	})

	t.Run("RPC budget remains independent", func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ctx, alarm := newTimeoutContext(parent, time.Second)
		if dl, ok := ctx.Deadline(); !ok || !dl.Equal(alarm) || time.Until(dl) > time.Second {
			t.Fatalf("reported=%v alarm=%v", dl, alarm)
		}
	})

	t.Run("ReturnErr", func(t *testing.T) {
		returnErr := errors.New("ep error")
		ctx := context.Background()
		timeout := 20 * time.Millisecond
		p := newTimeoutTask(ctx, timeout, nil, nil,
			func(ctx context.Context, _, _ any) error {
				time.Sleep(timeout / 2)
				return returnErr
			})

		go p.Run()
		ctx, err := p.Wait()
		test.Assert(t, returnErr == err, err)
		test.Assert(t, ctx.Err() == context.Canceled, ctx.Err())
	})

	t.Run("Timeout", func(t *testing.T) {
		ctx := context.Background()
		timeout := 50 * time.Millisecond
		dl := time.Now().Add(timeout)
		var returned atomic.Value
		p := newTimeoutTask(ctx, timeout, nil, nil, func(ctx context.Context, _, _ any) error {
			d, ok := ctx.Deadline()
			test.Assert(t, ok)
			test.Assert(t, d.Sub(dl) < timeout/4)
			<-ctx.Done()
			returned.Store(true)
			time.Sleep(timeout / 4)
			return errors.New("ep error")
		})

		t0 := time.Now()
		go p.Run()
		ctx, err := p.Wait()
		t1 := time.Now()
		test.Assert(t, errors.Is(err, context.DeadlineExceeded), err)
		test.Assert(t, errors.Is(ctx.Err(), context.DeadlineExceeded), ctx.Err())
		test.Assert(t, t1.Sub(t0)-timeout < timeout/4)
		time.Sleep(timeout / 2)
		test.Assert(t, returned.Load() != nil)
	})

	t.Run("ParentCtxDone", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		p := newTimeoutTask(ctx, 0, nil, nil,
			func(ctx context.Context, _, _ any) error {
				cancel()
				time.Sleep(10 * time.Millisecond)
				return nil
			})

		go p.Run()
		ctx, err := p.Wait()
		test.Assert(t, err == context.Canceled, err)
		test.Assert(t, errors.Is(ctx.Err(), context.Canceled), ctx.Err())
	})

	t.Run("Panic", func(t *testing.T) {
		ctx := context.Background()
		timeout := 20 * time.Millisecond
		p := newTimeoutTask(ctx, timeout, nil, nil,
			func(ctx context.Context, _, _ any) error {
				panic("testpanic")
			})

		go p.Run()
		ctx, err := p.Wait()
		test.Assert(t, err != nil && strings.Contains(err.Error(), "testpanic"), err)
		test.Assert(t, ctx.Err() == context.Canceled, ctx.Err())
	})
}

func TestWorkerCompletionObservesCancellation(t *testing.T) {
	for _, budget := range []time.Duration{0, time.Second} {
		for _, response := range []error{nil, errors.New("read metadata"), errors.New("application exception")} {
			parent, cancel := context.WithCancel(context.Background())
			task := newTimeoutTask(parent, budget, nil, nil, func(ctx context.Context, _, _ any) error {
				cancel()
				return response
			})
			// Both the worker and the parent have signaled before Wait selects.
			go task.Run()
			<-task.ctx.Done()
			ctx, err := task.Wait()
			if err != context.Canceled || ctx.Err() != context.Canceled {
				t.Fatalf("budget=%v, response=%v, err=%v, ctx.Err=%v", budget, response, err, ctx.Err())
			}
		}
	}
}

func TestWorkerCompletionObservesDeadline(t *testing.T) {
	for _, parentExpires := range []bool{true, false} {
		parent := context.Background()
		if parentExpires {
			var cancel context.CancelFunc
			parent, cancel = context.WithDeadline(parent, time.Now().Add(-time.Second))
			defer cancel()
		}
		task := newTimeoutTask(parent, time.Second, nil, nil, noop)
		if !parentExpires {
			task.timerDeadline = time.Now().Add(-time.Second)
		}
		go task.Run()
		<-task.ctx.Done()
		ctx, err := task.Wait()
		if err != context.DeadlineExceeded || ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("parent expires=%v, err=%v ctx.Err=%v", parentExpires, err, ctx.Err())
		}
	}
}

func TestWorkerCompletionBeforeParentCancellation(t *testing.T) {
	for _, response := range []error{nil, errors.New("completed")} {
		parent, cancel := context.WithCancel(context.Background())
		task := newTimeoutTask(parent, time.Second, nil, nil, func(context.Context, any, any) error { return response })
		go task.Run()
		<-task.ctx.Done()
		cancel()
		_, err := task.Wait()
		if err != response {
			t.Fatalf("completion changed from %v to %v after parent cancellation", response, err)
		}
	}
}
