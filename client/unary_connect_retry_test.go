package client_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/kitex/client"
	kt "github.com/cloudwego/kitex/internal/mocks/thrift"
	"github.com/cloudwego/kitex/internal/mocks/thrift/testservice"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
	"github.com/cloudwego/kitex/pkg/rpctimeout"
	"github.com/cloudwego/kitex/transport"
)

type deferredRetryHooks struct {
	connectRetryHooks
	decide func(*remote.UnaryCall, error) (bool, time.Duration, error)
	resume func(*remote.UnaryCall) (bool, time.Duration, error)
}

func (h *deferredRetryHooks) RetryConnectDeferred(_ context.Context, c *remote.UnaryCall, err error) (bool, time.Duration, error) {
	return h.decide(c, err)
}

func (h *deferredRetryHooks) ResumeConnect(_ context.Context, c *remote.UnaryCall) (bool, time.Duration, error) {
	return h.resume(c)
}

func retryClient(t *testing.T, h *connectRetryHooks, lifecycle remote.UnaryLifecycle, rpcTimeout time.Duration, d remote.Dialer) testservice.Client {
	t.Helper()
	h.prepareOnCaller = true
	h.badAddr, h.goodAddr = "127.0.0.1:23450", "127.0.0.1:23451"
	h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", h.badAddr, 1, nil))
		return nil
	}
	cli, err := testservice.NewClient("meshlib.test", client.WithUnaryLifecycle(lifecycle),
		client.WithTransportProtocol(transport.TTHeaderFramed), client.WithRPCTimeout(rpcTimeout),
		client.WithConnectTimeout(time.Minute), client.WithDialer(d))
	if err != nil {
		t.Fatal(err)
	}
	return cli
}

func assertNoPendingDial(t *testing.T, c *remote.UnaryCall) {
	t.Helper()
	if c.FailureStage != remote.UnaryFailurePrepare || c.ConnID != 0 || c.Conn != nil ||
		c.Reused || !c.ConnectStart.IsZero() || !c.ConnectEnd.IsZero() {
		t.Errorf("stale dial stage=%v id=%v conn=%v reused=%v start=%v end=%v",
			c.FailureStage, c.ConnID, c.Conn, c.Reused, c.ConnectStart, c.ConnectEnd)
	}
}

// A legacy retrier may return the consumed dial error together with retry=true.
type legacyRetryHooks struct {
	connectRetryHooks
	retryAt time.Time
}

func (h *legacyRetryHooks) RetryConnect(ctx context.Context, c *remote.UnaryCall, dialErr error) (bool, time.Duration, error) {
	retry, _, err := h.connectRetryHooks.RetryConnect(ctx, c, dialErr)
	if !retry {
		return false, 0, err
	}
	const delay = 10 * time.Millisecond
	h.retryAt = time.Now().Add(delay)
	return true, delay, dialErr
}

func TestUnaryLifecycleLegacyRetryWithDialError(t *testing.T) {
	h := &legacyRetryHooks{}
	secondErr := errors.New("second endpoint refused")
	var targets []string
	d := remote.SynthesizedDialer{DialFunc: func(_, address string, _ time.Duration) (net.Conn, error) {
		targets = append(targets, address)
		if len(targets) == 1 {
			return nil, errors.New("first endpoint refused")
		}
		if time.Now().Before(h.retryAt) {
			t.Error("redial before the requested backoff elapsed")
		}
		return nil, secondErr
	}}
	cli := retryClient(t, &h.connectRetryHooks, h, time.Second, d)
	_, err := cli.EchoPingPong(context.Background(), &kt.Request{})
	if !errors.Is(err, secondErr) || len(targets) != 2 || targets[0] != h.badAddr || targets[1] != h.goodAddr {
		t.Fatalf("dials=%v err=%v, want both endpoints and the second error", targets, err)
	}
}

func TestUnaryLifecycleDeferredRetry(t *testing.T) {
	const delay = 10 * time.Millisecond
	h := &deferredRetryHooks{}
	var waitUntil time.Time
	var decisions, resumes int
	var targets []string
	var budgets []time.Duration
	h.decide = func(c *remote.UnaryCall, err error) (bool, time.Duration, error) {
		decisions++
		if c.FailureStage != remote.UnaryFailureConnect || err == nil || c.ConnectEnd.IsZero() {
			t.Errorf("missing dial failure: stage=%v err=%v", c.FailureStage, err)
		}
		if decisions > 1 {
			return false, 0, nil
		}
		c.ConnID, c.Reused = 42, true // must not survive the retry
		waitUntil = time.Now().Add(delay)
		return true, delay, nil
	}
	h.resume = func(c *remote.UnaryCall) (bool, time.Duration, error) {
		resumes++
		assertNoPendingDial(t, c)
		if time.Now().Before(waitUntil) {
			t.Error("resumed before the requested backoff elapsed")
		}
		if resumes == 1 {
			// No healthy endpoint yet. Poll again without starting another dial.
			waitUntil = time.Now().Add(delay)
			return true, delay, nil
		}
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", h.goodAddr, 1, nil))
		return false, 0, nil
	}
	d := remote.SynthesizedDialer{DialFunc: func(_, address string, timeout time.Duration) (net.Conn, error) {
		targets = append(targets, address)
		budgets = append(budgets, timeout)
		return nil, errors.New("refused")
	}}
	cli := retryClient(t, &h.connectRetryHooks, h, 10*time.Second, d)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := cli.EchoPingPong(ctx, &kt.Request{})
	if err == nil || h.retries.Load() != 0 || decisions != 2 || resumes != 2 ||
		len(targets) != 2 || targets[0] != h.badAddr || targets[1] != h.goodAddr {
		t.Fatalf("err=%v legacy=%v decisions=%v resumes=%v dials=%v", err, h.retries.Load(), decisions, resumes, targets)
	}
	if budgets[0] > 5*time.Second || budgets[1] <= 0 || budgets[1] > budgets[0]-2*delay {
		t.Fatalf("parent deadline or elapsed backoff ignored: %v", budgets)
	}
}

func TestUnaryLifecycleDeferredRetryExpiry(t *testing.T) {
	h := &deferredRetryHooks{}
	var dials, decisions, resumes, finishes int
	h.decide = func(c *remote.UnaryCall, _ error) (bool, time.Duration, error) {
		decisions++
		return true, time.Minute, nil
	}
	h.resume = func(c *remote.UnaryCall) (bool, time.Duration, error) {
		resumes++
		return false, 0, errors.New("unexpected resume")
	}
	h.finish = func(_ context.Context, c *remote.UnaryCall) error {
		finishes++
		assertNoPendingDial(t, c)
		if !errors.Is(c.Err, context.DeadlineExceeded) {
			t.Errorf("finish error = %v, want request timeout", c.Err)
		}
		return nil
	}
	const rpcTimeout = 200 * time.Millisecond
	d := remote.SynthesizedDialer{DialFunc: func(_, _ string, timeout time.Duration) (net.Conn, error) {
		dials++
		if timeout <= 0 || timeout > rpcTimeout {
			t.Errorf("dial budget %v exceeds %v", timeout, rpcTimeout)
		}
		return nil, errors.New("refused")
	}}
	cli := retryClient(t, &h.connectRetryHooks, h, rpcTimeout, d)
	_, err := cli.EchoPingPong(context.Background(), &kt.Request{})
	if err == nil || dials != 1 || decisions != 1 || resumes != 0 || finishes != 1 {
		t.Fatalf("err=%v dials=%v decisions=%v resumes=%v finishes=%v", err, dials, decisions, resumes, finishes)
	}
}

func TestUnaryLifecycleCancelRedial(t *testing.T) {
	h := &connectRetryHooks{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	left, right := net.Pipe()
	defer right.Close()
	defer left.Close()
	block, started := make(chan struct{}), make(chan struct{})
	d := remote.SynthesizedDialer{DialFunc: func(_, address string, _ time.Duration) (net.Conn, error) {
		if address == h.badAddr {
			return nil, errors.New("refused")
		}
		close(started)
		<-block // legacy dialer returns a connection after caller cancellation
		return left, nil
	}}
	var finishes int
	h.finish = func(_ context.Context, c *remote.UnaryCall) error {
		finishes++
		assertNoPendingDial(t, c)
		if !errors.Is(c.Err, context.Canceled) {
			t.Errorf("finish error = %v, want cancellation", c.Err)
		}
		return nil
	}
	cli := retryClient(t, h, h, 10*time.Second, d)
	result := make(chan error, 1)
	go func() {
		_, err := cli.EchoPingPong(ctx, &kt.Request{})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(block)
		t.Fatal("retry did not reach dialer")
	}
	cancel()
	select {
	case err := <-result:
		close(block)
		if err == nil || h.retries.Load() != 1 || finishes != 1 {
			t.Fatalf("err=%v retries=%v finishes=%v", err, h.retries.Load(), finishes)
		}
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("parent cancellation did not interrupt redial")
	}
	_ = right.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := right.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("late connection was not closed without writing: n=%d err=%v", n, err)
	}
}

func TestUnaryLifecycleDeferredRetryStopsBeforeRedial(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"terminal resume", errors.New("no endpoint")},
		{"budget consumed in resume", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &deferredRetryHooks{}
			var dials, resumes, finishes int
			h.decide = func(*remote.UnaryCall, error) (bool, time.Duration, error) {
				return true, 0, nil
			}
			h.resume = func(c *remote.UnaryCall) (bool, time.Duration, error) {
				resumes++
				if tc.want == context.DeadlineExceeded {
					// The wall deadline wins even if its timer has not fired.
					c.Attempt.SetDeadline(-time.Second)
					return false, 0, nil
				}
				return false, 0, tc.want
			}
			h.finish = func(_ context.Context, c *remote.UnaryCall) error {
				finishes++
				assertNoPendingDial(t, c)
				if !errors.Is(c.Err, tc.want) {
					t.Errorf("finish error = %v, want %v", c.Err, tc.want)
				}
				return nil
			}
			d := remote.SynthesizedDialer{DialFunc: func(_, _ string, _ time.Duration) (net.Conn, error) {
				dials++
				return nil, errors.New("refused")
			}}
			cli := retryClient(t, &h.connectRetryHooks, h, time.Second, d)
			_, err := cli.EchoPingPong(context.Background(), &kt.Request{})
			if err == nil || dials != 1 || resumes != 1 || finishes != 1 {
				t.Fatalf("err=%v dials=%v resumes=%v finishes=%v", err, dials, resumes, finishes)
			}
		})
	}
}

type timeoutRetryHooks struct {
	deferredRetryHooks
	fallback time.Duration
	lookups  atomic.Int32
}

func (h *timeoutRetryHooks) DefaultUnaryRPCTimeout() time.Duration {
	h.lookups.Add(1)
	return h.fallback
}

func TestUnaryLifecycleDefaultRetryBudget(t *testing.T) {
	const budget = 150 * time.Millisecond
	for _, tc := range []struct {
		name             string
		config, fallback time.Duration
	}{
		{"locked zero", 0, budget},
		{"negative", -time.Second, budget},
		{"explicit positive wins", budget, time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &timeoutRetryHooks{fallback: tc.fallback}
			var decisions, finishes int
			h.decide = func(c *remote.UnaryCall, _ error) (bool, time.Duration, error) {
				decisions++
				if cfg := c.Request.RPCInfo().Config(); cfg.RPCTimeout() != tc.config {
					t.Errorf("changed configured RPC timeout to %v", cfg.RPCTimeout())
				}
				return true, time.Second, nil
			}
			h.resume = func(*remote.UnaryCall) (bool, time.Duration, error) {
				return false, 0, errors.New("backoff outlived budget")
			}
			h.finish = func(_ context.Context, c *remote.UnaryCall) error {
				finishes++
				assertNoPendingDial(t, c)
				if !errors.Is(c.Err, context.DeadlineExceeded) {
					t.Errorf("finish error = %v, want deadline", c.Err)
				}
				return nil
			}
			d := remote.SynthesizedDialer{DialFunc: func(_, _ string, timeout time.Duration) (net.Conn, error) {
				if timeout <= 0 || timeout > budget {
					t.Errorf("unexpected dial timeout %v", timeout)
				}
				return nil, errors.New("refused")
			}}
			cli := retryClient(t, &h.connectRetryHooks, h, tc.config, d)
			_, err := cli.EchoPingPong(context.Background(), &kt.Request{})
			if err == nil || decisions != 1 || finishes != 1 || (h.lookups.Load() > 0) != (tc.config <= 0) {
				t.Fatalf("err=%v decisions=%v finishes=%v default lookups=%v", err, decisions, finishes, h.lookups.Load())
			}
		})
	}
}

func TestUnaryLifecycleDefaultBudgetWakesRead(t *testing.T) {
	t.Run("caller", func(t *testing.T) { testDefaultBudgetWakesRead(t, true) })
	t.Run("worker", func(t *testing.T) { testDefaultBudgetWakesRead(t, false) })
}

func testDefaultBudgetWakesRead(t *testing.T, prepareOnCaller bool) {
	addr := governedSilentServer(t)
	h := &timeoutRetryHooks{fallback: 200 * time.Millisecond}
	h.prepareOnCaller = prepareOnCaller
	h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
		return nil
	}
	type outcome struct {
		stage remote.UnaryFailureStage
		cause error
	}
	finished := make(chan outcome, 1)
	h.finish = func(_ context.Context, c *remote.UnaryCall) error {
		finished <- outcome{c.FailureStage, c.Err}
		return nil
	}
	cli, err := testservice.NewClient("meshlib.test", client.WithUnaryLifecycle(h),
		client.WithTransportProtocol(transport.TTHeaderFramed), client.WithRPCTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := cli.EchoPingPong(context.Background(), &kt.Request{})
		result <- err
	}()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case err := <-result:
		if !kerrors.IsTimeoutError(err) {
			t.Fatalf("expected RPC timeout, got %v", err)
		}
	case <-timer.C:
		t.Fatal("caller did not return on the fallback deadline")
	}
	// A timeout returned to the caller does not prove Recv was interrupted.
	select {
	case got := <-finished:
		if got.stage != remote.UnaryFailureReceive || !errors.Is(got.cause, context.DeadlineExceeded) {
			t.Fatalf("stage=%v cause=%v", got.stage, got.cause)
		}
	case <-timer.C:
		t.Fatal("fallback deadline did not unblock Recv and run ClientFinish")
	}
}

func TestUnaryLockedWorkerCancelWakesBlockedDial(t *testing.T) {
	h := &connectRetryHooks{}
	h.prepareOnCaller = false
	h.badAddr = "127.0.0.1:23450"
	var prepareHasDone bool
	h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
		prepareHasDone = c.Attempt != nil && c.Attempt.Done() != nil
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", h.badAddr, 1, nil))
		return nil
	}
	left, right := net.Pipe()
	defer right.Close()
	defer left.Close()
	started, block, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	d := remote.SynthesizedDialer{DialFunc: func(_, _ string, _ time.Duration) (net.Conn, error) {
		close(started)
		<-block
		return left, nil
	}}
	h.finish = func(_ context.Context, c *remote.UnaryCall) error {
		if !errors.Is(c.Err, context.DeadlineExceeded) {
			t.Errorf("finish error = %v, want context.DeadlineExceeded", c.Err)
		}
		close(finished)
		return nil
	}
	cli, err := testservice.NewClient("meshlib.test", client.WithUnaryLifecycle(h),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(100*time.Millisecond),
		client.WithConnectTimeout(5*time.Second),
		client.WithDialer(d))
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := cli.EchoPingPong(context.Background(), &kt.Request{})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(block)
		t.Fatal("worker did not reach dialer")
	}
	select {
	case err := <-result:
		if !kerrors.IsTimeoutError(err) {
			close(block)
			t.Fatalf("expected RPC timeout, got %v", err)
		}
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("locked RPC timeout did not return")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("actx.Cancel did not wake blocked dialUnary worker")
	}
	close(block)
	if !prepareHasDone {
		t.Fatal("worker path did not initialize AttemptContext.Done() before RunTask")
	}
	_ = right.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, rerr := right.Read(make([]byte, 1)); n != 0 || rerr != io.EOF {
		t.Fatalf("late dialed connection was not closed without writing: n=%d err=%v", n, rerr)
	}
}

type deadlineOnlyContext struct {
	context.Context
	dl time.Time
}

func (c deadlineOnlyContext) Deadline() (time.Time, bool) { return c.dl, true }
func (c deadlineOnlyContext) Done() <-chan struct{}       { return nil }
func (c deadlineOnlyContext) Err() error {
	if !time.Now().Before(c.dl) {
		return context.DeadlineExceeded
	}
	return nil
}

func TestUnaryLockedWorkerDeadlineOnlyParentWakesEarly(t *testing.T) {
	h := &connectRetryHooks{}
	h.prepareOnCaller = false
	h.badAddr = "127.0.0.1:23450"
	h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
		remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", h.badAddr, 1, nil))
		return nil
	}
	left, right := net.Pipe()
	defer right.Close()
	defer left.Close()
	started, block, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	d := remote.SynthesizedDialer{DialFunc: func(_, _ string, _ time.Duration) (net.Conn, error) {
		close(started)
		<-block
		return left, nil
	}}
	h.finish = func(_ context.Context, c *remote.UnaryCall) error {
		if !errors.Is(c.Err, context.DeadlineExceeded) {
			t.Errorf("finish error = %v, want context.DeadlineExceeded", c.Err)
		}
		close(finished)
		return nil
	}
	cli, err := testservice.NewClient("meshlib.test", client.WithUnaryLifecycle(h),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(5*time.Second),
		client.WithConnectTimeout(5*time.Second),
		client.WithDialer(d))
	if err != nil {
		t.Fatal(err)
	}
	parent := deadlineOnlyContext{Context: context.Background(), dl: time.Now().Add(80 * time.Millisecond)}
	result := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := cli.EchoPingPong(parent, &kt.Request{})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(block)
		t.Fatal("worker did not reach dialer")
	}
	select {
	case err := <-result:
		if elapsed := time.Since(start); elapsed > time.Second {
			close(block)
			t.Fatalf("deadline-only parent took %v (err=%v), want ~80ms", elapsed, err)
		}
		if err == nil {
			close(block)
			t.Fatal("expected deadline error, got nil")
		}
	case <-time.After(time.Second):
		close(block)
		t.Fatal("deadline-only parent did not wake blocked worker before RPCTimeout")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("actx.Cancel did not wake blocked dialUnary worker")
	}
	close(block)
	_ = right.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, rerr := right.Read(make([]byte, 1)); n != 0 || rerr != io.EOF {
		t.Fatalf("late dialed connection was not closed without writing: n=%d err=%v", n, rerr)
	}
}

func TestUnaryLockedZeroUsesGovernedRPCTimeout(t *testing.T) {
	t.Run("shorter than static default", func(t *testing.T) {
		addr := governedSilentServer(t)
		h := &timeoutRetryHooks{fallback: 5 * time.Second}
		h.prepareOnCaller = true
		h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
			c.GovernedRPCTimeout = 80 * time.Millisecond
			remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
			return nil
		}
		cli, err := testservice.NewClient("meshlib.test", client.WithUnaryLifecycle(h),
			client.WithTransportProtocol(transport.TTHeaderFramed), client.WithRPCTimeout(0))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = cli.EchoPingPong(context.Background(), &kt.Request{})
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("locked zero waited %v (err=%v), want governed 80ms", elapsed, err)
		}
		if !kerrors.IsTimeoutError(err) {
			t.Fatalf("expected RPC timeout, got %v", err)
		}
	})

	t.Run("longer than static default preserves business timeout", func(t *testing.T) {
		prev := rpctimeout.LoadGlobalNeedFineGrainedErrCode()
		rpctimeout.EnableGlobalNeedFineGrainedErrCode()
		t.Cleanup(func() {
			if !prev {
				rpctimeout.DisableGlobalNeedFineGrainedErrCode()
			}
		})
		addr := governedSilentServer(t)
		h := &timeoutRetryHooks{fallback: 60 * time.Millisecond}
		h.prepareOnCaller = true
		h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
			c.GovernedRPCTimeout = 2 * time.Second
			remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
			return nil
		}
		cli, err := testservice.NewClient("meshlib.test", client.WithUnaryLifecycle(h),
			client.WithTransportProtocol(transport.TTHeaderFramed), client.WithRPCTimeout(0))
		if err != nil {
			t.Fatal(err)
		}
		parent, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		_, err = cli.EchoPingPong(parent, &kt.Request{})
		if !errors.Is(err, kerrors.ErrTimeoutByBusiness) {
			t.Fatalf("err = %v, want ErrTimeoutByBusiness when governed timeout (2s) outlives parent (150ms)", err)
		}
	})
}
