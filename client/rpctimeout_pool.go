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
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/profiler"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

// timeoutPool is a worker pool for task with timeout
type timeoutPool struct {
	size  int32
	tasks chan *timeoutTask

	// maxIdle is the number of the max idle workers in the pool.
	// if maxIdle too small, the pool works like a native 'go func()'.
	maxIdle int32
	// maxIdleTime is the max idle time that the worker will wait for the new task.
	maxIdleTime time.Duration

	mu     sync.Mutex
	ticker chan struct{}
}

// newTimeoutPool ...
func newTimeoutPool(maxIdle int, maxIdleTime time.Duration) *timeoutPool {
	return &timeoutPool{
		tasks:       make(chan *timeoutTask),
		maxIdle:     int32(maxIdle),
		maxIdleTime: maxIdleTime,
	}
}

// Size returns the number of the running workers.
func (p *timeoutPool) Size() int32 {
	return atomic.LoadInt32(&p.size)
}

func (p *timeoutPool) createTicker() {
	p.mu.Lock()
	defer p.mu.Unlock()

	// make sure previous goroutine will be closed before creating a new one
	if p.ticker != nil {
		close(p.ticker)
	}
	ch := make(chan struct{})
	p.ticker = ch

	go func(done <-chan struct{}) {
		// if maxIdleTime=60s, maxIdle=100
		// it sends noop task every 60ms
		// but always d >= 10*time.Millisecond
		// this may cause goroutines take more time to exit which is acceptable.
		d := p.maxIdleTime / time.Duration(p.maxIdle) / 10
		if d < 10*time.Millisecond {
			d = 10 * time.Millisecond
		}
		tk := time.NewTicker(d)
		defer tk.Stop()
		for p.Size() > 0 {
			select {
			case <-tk.C:
			case <-done:
				return
			}
			select {
			case p.tasks <- nil: // noop task for checking idletime
			case <-tk.C:
			}
		}
	}(ch)
}

func (p *timeoutPool) createWorker(t *timeoutTask) bool {
	if n := atomic.AddInt32(&p.size, 1); n < p.maxIdle {
		if n == 1 {
			p.createTicker()
		}
		go func(t *timeoutTask) {
			defer atomic.AddInt32(&p.size, -1)

			t.Run()

			lastactive := time.Now()
			for t := range p.tasks {
				if t == nil { // from `createTicker` func
					if time.Since(lastactive) > p.maxIdleTime {
						break
					}
					continue
				}
				t.Run()
				lastactive = time.Now()
			}
		}(t)
		return true
	} else {
		atomic.AddInt32(&p.size, -1)
		return false
	}
}

// RunTask creates/reuses a worker to run task.
//
// It returns:
// - the underlying ctx used for calling endpoint.Endpoint
// - err returned by endpoint.Endpoint or ctx.Err()
//
// NOTE:
// Err() method of the ctx will always be set context.Canceled after the func returns,
// because ctx.Done() will be closed, and context package requires Err() must not nil.
// Caller should always check the err first,
// if it's nil, which means everything is ok, no need to do the further ctx.Err() check.
func (p *timeoutPool) RunTask(ctx context.Context, timeout time.Duration,
	req, resp any, ep endpoint.Endpoint,
) (context.Context, error) {
	t := newTimeoutTask(ctx, timeout, req, resp, ep)
	select {
	case p.tasks <- t:
		return t.Wait()
	default:
	}
	if !p.createWorker(t) {
		// if created worker, t.Run() will be called in worker goroutine
		// if NOT, we should go t.Run() here.
		go t.Run()
	}
	return t.Wait()
}

var poolTask = sync.Pool{
	New: func() any {
		return &timeoutTask{}
	},
}

// timeoutTask is the function that the worker will execute.
type timeoutTask struct {
	ctx *timeoutContext
	// The parent signals its own deadline (and cause) through Done. Only
	// arm a local timer for the RPC budget, even when the parent is earlier.
	timerDeadline time.Time

	wg sync.WaitGroup

	req, resp any
	ep        endpoint.Endpoint

	err error
}

func newTimeoutTask(ctx context.Context, timeout time.Duration,
	req, resp any, ep endpoint.Endpoint,
) *timeoutTask {
	t := poolTask.Get().(*timeoutTask)

	// timeoutContext must not be reused,
	// coz user may keep ref to it even though after calling endpoint.Endpoint
	t.ctx, t.timerDeadline = newTimeoutContext(ctx, timeout)

	t.req, t.resp = req, resp
	t.ep = ep
	t.err = nil
	t.wg.Add(1) // for Wait, Wait must be called before Recycle()
	return t
}

func (t *timeoutTask) recycle() {
	// make sure Wait done before returning it to pool
	t.wg.Wait()

	t.ctx = nil
	t.req, t.resp = nil, nil
	t.ep = nil
	t.err = nil
	poolTask.Put(t)
}

// complete publishes the result and closes Done together. The waiter and
// worker may both be ready. Only the first completion decides the result.
// A successful worker still closes its context with context.Canceled.
func (t *timeoutTask) complete(result, cause error) {
	c := t.ctx
	c.mu.Lock()
	if c.err == nil {
		t.err = result
		c.err = cause
		close(c.ch)
	}
	c.mu.Unlock()
}

func (t *timeoutTask) Cancel(err error) {
	if err != nil {
		t.complete(err, err)
	}
}

// Run must be called in a separate goroutine.
func (t *timeoutTask) Run() {
	var err error
	defer func() {
		if panicInfo := recover(); panicInfo != nil {
			ri := rpcinfo.GetRPCInfo(t.ctx)
			if ri != nil {
				err = rpcinfo.ClientPanicToErr(t.ctx, panicInfo, ri, true)
			} else {
				err = fmt.Errorf("KITEX: panic without rpcinfo, error=%v\nstack=%s",
					panicInfo, debug.Stack())
			}
		}
		// Sample the actual parent and budget before cleanup. A callback
		// can finish after cancellation but before Wait enters its select.
		if cause := t.ctx.Context.Err(); cause != nil {
			t.Cancel(cause)
		} else if !t.timerDeadline.IsZero() && !time.Now().Before(t.timerDeadline) {
			t.Cancel(context.DeadlineExceeded)
		} else {
			t.complete(err, context.Canceled)
		}
		t.recycle()
	}()
	if profiler.IsEnabled(t.ctx) {
		profiler.Tag(t.ctx)
		err = t.ep(t.ctx, t.req, t.resp)
		profiler.Untag(t.ctx)
	} else {
		err = t.ep(t.ctx, t.req, t.resp)
	}
}

// Wait returns the outcome published before Done was closed. Cancel takes
// the same lock as complete, so a late wakeup cannot replace a finished RPC.
func (t *timeoutTask) Wait() (context.Context, error) {
	defer t.wg.Done()
	var alarm <-chan time.Time
	if !t.timerDeadline.IsZero() {
		timer := time.NewTimer(time.Until(t.timerDeadline))
		defer timer.Stop()
		alarm = timer.C
	}
	select {
	case <-t.ctx.Done():
	case <-t.ctx.Context.Done():
		t.Cancel(t.ctx.Context.Err())
	case <-alarm:
		t.Cancel(context.DeadlineExceeded)
	}
	return t.ctx, t.err
}

type timeoutContext struct {
	context.Context

	dl time.Time
	ch chan struct{}

	mu  sync.Mutex
	err error
}

// runWithoutWorker executes the prepared attempt on the caller. The
// lifecycle owns its deadline timer, including the time spent preparing.
// Preserve the pooled path's error mapping and panic recovery.
//
// The returned attemptCanceled flag is sampled before the cleanup
// tc.Cancel(context.Canceled) runs, so the caller can tell a real
// timeout/parent cancel from the child-context cancel a handler returned.
func runWithoutWorker(ctx context.Context, actx *remote.AttemptContext,
	req, resp any, ep endpoint.Endpoint,
) (bool, error) {
	tc := actx
	defer tc.Cancel(context.Canceled)
	err := func() (err error) {
		defer func() {
			if panicInfo := recover(); panicInfo != nil {
				ri := rpcinfo.GetRPCInfo(tc)
				if ri != nil {
					err = rpcinfo.ClientPanicToErr(tc, panicInfo, ri, true)
				} else {
					err = fmt.Errorf("KITEX: panic without rpcinfo, error=%v\nstack=%s",
						panicInfo, debug.Stack())
				}
			}
		}()
		if profiler.IsEnabled(ctx) {
			profiler.Tag(ctx)
			err = ep(ctx, req, resp)
			profiler.Untag(ctx)
		} else {
			err = ep(ctx, req, resp)
		}
		return err
	}()
	if canceled := tc.Err(); canceled != nil {
		if err != nil {
			return true, err
		}
		return true, canceled
	}
	return false, err
}

func newTimeoutContext(ctx context.Context, timeout time.Duration) (*timeoutContext, time.Time) {
	ret := &timeoutContext{Context: ctx, ch: make(chan struct{})}
	var timerDeadline time.Time
	if timeout != 0 {
		timerDeadline = time.Now().Add(timeout)
		ret.dl = timerDeadline
	}
	if dl, ok := ctx.Deadline(); ok && (ret.dl.IsZero() || dl.Before(ret.dl)) {
		ret.dl = dl
		if ctx.Done() == nil {
			// A deadline-only context cannot wake Wait itself.
			timerDeadline = dl
		}
	}
	return ret, timerDeadline
}

func (p *timeoutContext) Deadline() (deadline time.Time, ok bool) {
	return p.dl, !p.dl.IsZero()
}

func (p *timeoutContext) Done() <-chan struct{} {
	return p.ch
}

func (p *timeoutContext) Err() error {
	p.mu.Lock()
	err := p.err
	p.mu.Unlock()
	if err != nil {
		return err
	}
	return p.Context.Err()
}
