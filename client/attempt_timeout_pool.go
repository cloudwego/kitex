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

// attemptWorkerPool runs the Proxyless unary lifecycle attempt on a worker
// when preparation must stay inside the timeout budget. It keeps the attempt
// deadline/cause semantics separate from the ordinary timeout worker pool.
var attemptWorkerPool = newAttemptTimeoutPool(128, time.Minute)

type attemptTimeoutPool struct {
	size  int32
	tasks chan *attemptTimeoutTask

	maxIdle     int32
	maxIdleTime time.Duration

	mu     sync.Mutex
	ticker chan struct{}
}

func newAttemptTimeoutPool(maxIdle int, maxIdleTime time.Duration) *attemptTimeoutPool {
	return &attemptTimeoutPool{
		tasks:       make(chan *attemptTimeoutTask),
		maxIdle:     int32(maxIdle),
		maxIdleTime: maxIdleTime,
	}
}

func (p *attemptTimeoutPool) Size() int32 { return atomic.LoadInt32(&p.size) }

func (p *attemptTimeoutPool) createTicker() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ticker != nil {
		close(p.ticker)
	}
	ch := make(chan struct{})
	p.ticker = ch
	go func(done <-chan struct{}) {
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
			case p.tasks <- nil:
			case <-tk.C:
			}
		}
	}(ch)
}

func (p *attemptTimeoutPool) createWorker(t *attemptTimeoutTask) bool {
	if n := atomic.AddInt32(&p.size, 1); n < p.maxIdle {
		if n == 1 {
			p.createTicker()
		}
		go func(t *attemptTimeoutTask) {
			defer atomic.AddInt32(&p.size, -1)
			t.Run()
			lastactive := time.Now()
			for t := range p.tasks {
				if t == nil {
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
	}
	atomic.AddInt32(&p.size, -1)
	return false
}

func (p *attemptTimeoutPool) RunTask(ctx context.Context, timeout time.Duration,
	req, resp any, ep endpoint.Endpoint,
) (context.Context, bool, error) {
	t := newAttemptTimeoutTask(ctx, timeout, req, resp, ep)
	select {
	case p.tasks <- t:
		return t.Wait()
	default:
	}
	if !p.createWorker(t) {
		go t.Run()
	}
	return t.Wait()
}

var attemptPoolTask = sync.Pool{New: func() any { return &attemptTimeoutTask{} }}

type attemptTimeoutTask struct {
	ctx *attemptTimeoutContext
	// The parent signals its own deadline (and cause) through Done. Only
	// arm a local timer for the RPC budget, even when the parent is earlier.
	timerDeadline time.Time

	wg sync.WaitGroup

	req, resp any
	ep        endpoint.Endpoint

	err      error
	canceled bool
}

func newAttemptTimeoutTask(ctx context.Context, timeout time.Duration,
	req, resp any, ep endpoint.Endpoint,
) *attemptTimeoutTask {
	t := attemptPoolTask.Get().(*attemptTimeoutTask)
	t.ctx, t.timerDeadline = newAttemptTimeoutContext(ctx, timeout)
	t.req, t.resp = req, resp
	t.ep = ep
	t.err = nil
	t.canceled = false
	t.wg.Add(1)
	return t
}

func (t *attemptTimeoutTask) recycle() {
	t.wg.Wait()
	t.ctx = nil
	t.req, t.resp = nil, nil
	t.ep = nil
	t.err = nil
	t.canceled = false
	attemptPoolTask.Put(t)
}

func (t *attemptTimeoutTask) complete(result, cause error, canceled bool) {
	c := t.ctx
	c.mu.Lock()
	if c.err == nil {
		t.err = result
		t.canceled = canceled
		c.err = cause
		if cause != nil {
			c.errVal.Store(cause)
		}
		close(c.ch)
	}
	c.mu.Unlock()
}

func (t *attemptTimeoutTask) Cancel(err error) {
	if err != nil {
		t.complete(err, err, true)
	}
}

func (t *attemptTimeoutTask) Run() {
	var err error
	completed := false
	var completedAt time.Time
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
		deadlineExpired := false
		if completed {
			deadlineExpired = !t.timerDeadline.IsZero() && completedAt.After(t.timerDeadline)
		} else {
			deadlineExpired = !t.timerDeadline.IsZero() && !time.Now().Before(t.timerDeadline)
		}
		if cause := t.ctx.Context.Err(); cause != nil {
			t.Cancel(cause)
		} else if deadlineExpired {
			t.Cancel(context.DeadlineExceeded)
		} else {
			t.complete(err, context.Canceled, false)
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
	completed = true
	if !t.timerDeadline.IsZero() {
		completedAt = time.Now()
	}
}

func (t *attemptTimeoutTask) Wait() (context.Context, bool, error) {
	defer t.wg.Done()
	var alarm <-chan time.Time
	if !t.timerDeadline.IsZero() {
		timer := time.NewTimer(time.Until(t.timerDeadline))
		defer timer.Stop()
		alarm = timer.C
	}
	select {
	case <-t.ctx.Done():
		return t.ctx, t.canceled, t.err
	case <-t.ctx.Context.Done():
		t.Cancel(t.ctx.Context.Err())
	case <-alarm:
		t.Cancel(context.DeadlineExceeded)
	}
	err, canceled := t.result()
	return t.ctx, canceled, err
}

func (t *attemptTimeoutTask) result() (error, bool) {
	c := t.ctx
	c.mu.Lock()
	err, canceled := t.err, t.canceled
	c.mu.Unlock()
	return err, canceled
}

type attemptTimeoutContext struct {
	context.Context

	dl time.Time
	ch chan struct{}

	mu     sync.Mutex
	err    error
	errVal atomic.Value
}

func newAttemptTimeoutContext(ctx context.Context, timeout time.Duration) (*attemptTimeoutContext, time.Time) {
	ret := &attemptTimeoutContext{Context: ctx, ch: make(chan struct{})}
	var timerDeadline time.Time
	if timeout > 0 {
		timerDeadline = time.Now().Add(timeout)
		ret.dl = timerDeadline
	}
	if dl, ok := ctx.Deadline(); ok && (ret.dl.IsZero() || dl.Before(ret.dl)) {
		ret.dl = dl
		parentDone := ctx.Done()
		if a, ok := ctx.(*remote.AttemptContext); ok {
			parentDone = a.ParentDone()
		}
		if parentDone == nil {
			timerDeadline = dl
		}
	}
	return ret, timerDeadline
}

func (p *attemptTimeoutContext) Deadline() (deadline time.Time, ok bool) {
	return p.dl, !p.dl.IsZero()
}

func (p *attemptTimeoutContext) Done() <-chan struct{} { return p.ch }

func (p *attemptTimeoutContext) Err() error {
	if err := p.errVal.Load(); err != nil {
		return err.(error)
	}
	return p.Context.Err()
}

// runWithoutWorker executes the prepared attempt on the caller. The
// lifecycle owns its deadline timer, including the time spent preparing.
// Preserve the pooled path's error mapping and panic recovery.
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
