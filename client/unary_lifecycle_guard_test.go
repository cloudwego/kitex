package client_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/kitex/client"
	kt "github.com/cloudwego/kitex/internal/mocks/thrift"
	"github.com/cloudwego/kitex/internal/mocks/thrift/testservice"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/fallback"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/loadbalance"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo/remoteinfo"
	"github.com/cloudwego/kitex/pkg/rpctimeout"
	"github.com/cloudwego/kitex/transport"
)

func TestUnaryLifecycleMiddlewarePanicFallback(t *testing.T) {
	for _, mwTimeout := range []bool{false, true} {
		name := "default_workerless"
		if mwTimeout {
			name = "mw_timeout_enabled"
		}
		t.Run(name, func(t *testing.T) {
			addr, svr := startUnaryServer(t, &unaryHooks{})
			var fbCalls atomic.Int32
			cli, err := testservice.NewClient("direct",
				client.WithHostPorts(addr),
				client.WithTransportProtocol(transport.TTHeaderFramed),
				client.WithRPCTimeout(time.Second),
				client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
				client.WithUnaryMiddlewareTimeout(mwTimeout),
				client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
					return func(ctx context.Context, req, resp interface{}) error {
						panic("boom-in-mw")
					}
				}),
				client.WithFallback(fallback.ErrorFallback(fallback.UnwrapHelper(func(ctx context.Context, req, resp interface{}, err error) (interface{}, error) {
					fbCalls.Add(1)
					if err == nil || !strings.Contains(err.Error(), "boom-in-mw") {
						return nil, errors.New("unexpected err")
					}
					return &kt.Response{Message: "fallback-ok"}, nil
				}))),
			)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "hi"})
			if err != nil {
				t.Fatalf("expected fallback success, got err: %v", err)
			}
			if resp.GetMessage() != "fallback-ok" {
				t.Fatalf("resp = %q, want fallback-ok", resp.GetMessage())
			}
			if got := fbCalls.Load(); got != 1 {
				t.Fatalf("fallback calls = %d, want 1", got)
			}
			if got := svr.calls.Load(); got != 0 {
				t.Fatalf("server calls = %d, want 0", got)
			}
		})
	}

	t.Run("normal_error_single_fallback", func(t *testing.T) {
		addr, _ := startUnaryServer(t, &unaryHooks{})
		var fbCalls atomic.Int32
		cli, err := testservice.NewClient("direct",
			client.WithHostPorts(addr),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(time.Second),
			client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
			client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
				return func(ctx context.Context, req, resp interface{}) error {
					return errors.New("plain-mw-err")
				}
			}),
			client.WithFallback(fallback.ErrorFallback(fallback.UnwrapHelper(func(ctx context.Context, req, resp interface{}, err error) (interface{}, error) {
				fbCalls.Add(1)
				return &kt.Response{Message: "fallback-plain"}, nil
			}))),
		)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "hi"})
		if err != nil || resp.GetMessage() != "fallback-plain" || fbCalls.Load() != 1 {
			t.Fatalf("resp=%v err=%v fbCalls=%d", resp, err, fbCalls.Load())
		}
	})

	t.Run("panic_no_timeout_with_mw_timeout_true", func(t *testing.T) {
		addr, _ := startUnaryServer(t, &unaryHooks{})
		var fbCalls atomic.Int32
		cli, err := testservice.NewClient("direct",
			client.WithHostPorts(addr),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(0),
			client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
			client.WithUnaryMiddlewareTimeout(true),
			client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
				return func(ctx context.Context, req, resp interface{}) error {
					panic("boom-no-timeout")
				}
			}),
			client.WithFallback(fallback.ErrorFallback(fallback.UnwrapHelper(func(ctx context.Context, req, resp interface{}, err error) (interface{}, error) {
				fbCalls.Add(1)
				return &kt.Response{Message: "fallback-notimeout"}, nil
			}))),
		)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "hi"})
		if err != nil || resp.GetMessage() != "fallback-notimeout" || fbCalls.Load() != 1 {
			t.Fatalf("resp=%v err=%v fbCalls=%d", resp, err, fbCalls.Load())
		}
	})

	t.Run("fallback_panic_not_double_called", func(t *testing.T) {
		addr, _ := startUnaryServer(t, &unaryHooks{})
		var fbCalls atomic.Int32
		cli, err := testservice.NewClient("direct",
			client.WithHostPorts(addr),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(time.Second),
			client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
			client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
				return func(ctx context.Context, req, resp interface{}) error {
					panic("mw-panic")
				}
			}),
			client.WithFallback(fallback.ErrorFallback(fallback.UnwrapHelper(func(ctx context.Context, req, resp interface{}, err error) (interface{}, error) {
				fbCalls.Add(1)
				panic("fb-panic")
			}))),
		)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "hi"})
		if err == nil || !strings.Contains(err.Error(), "fb-panic") {
			t.Fatalf("expected fb-panic, got: %v", err)
		}
		if got := fbCalls.Load(); got != 1 {
			t.Fatalf("fallback calls = %d, want 1", got)
		}
	})
}

func TestUnaryLifecyclePreCanceledContextSkipsMiddleware(t *testing.T) {
	addr, svr := startUnaryServer(t, &unaryHooks{})
	var mwRan atomic.Bool
	cli, err := testservice.NewClient("direct",
		client.WithHostPorts(addr),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(time.Second),
		client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
		client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
			return func(ctx context.Context, req, resp interface{}) error {
				mwRan.Store(true)
				return nil
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = cli.EchoPingPong(ctx, &kt.Request{Message: "hi"})
	if !kerrors.IsTimeoutError(err) {
		t.Fatalf("expected timeout/cancel error, got: %v", err)
	}
	if mwRan.Load() {
		t.Fatal("middleware should not execute for an already-canceled context")
	}
	if svr.calls.Load() != 0 {
		t.Fatalf("server calls = %d, want 0", svr.calls.Load())
	}
}

func TestUnaryLifecycleSlowMiddlewareTimeout(t *testing.T) {
	t.Run("default_blocks_downstream_send", func(t *testing.T) {
		addr, svr := startUnaryServer(t, &unaryHooks{})
		cli, err := testservice.NewClient("direct",
			client.WithHostPorts(addr),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(20*time.Millisecond),
			client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
			client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
				return func(ctx context.Context, req, resp interface{}) error {
					time.Sleep(90 * time.Millisecond)
					return next(ctx, req, resp)
				}
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "slow-mw"})
		if !kerrors.IsTimeoutError(err) {
			t.Fatalf("expected timeout error, got: %v", err)
		}
		if strings.Contains(err.Error(), "unknown error: context deadline not set?") {
			t.Fatalf("unexpected missing-deadline message in timeout error: %v", err)
		}
		if got := svr.calls.Load(); got != 0 {
			t.Fatalf("downstream received %d calls after middleware exhausted budget", got)
		}
	})

	t.Run("mw_timeout_enabled_preempts", func(t *testing.T) {
		addr, svr := startUnaryServer(t, &unaryHooks{})
		cli, err := testservice.NewClient("direct",
			client.WithHostPorts(addr),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(20*time.Millisecond),
			client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
			client.WithUnaryMiddlewareTimeout(true),
			client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
				return func(ctx context.Context, req, resp interface{}) error {
					time.Sleep(90 * time.Millisecond)
					return next(ctx, req, resp)
				}
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "slow-mw-preempt"})
		elapsed := time.Since(start)
		if !kerrors.IsTimeoutError(err) {
			t.Fatalf("expected timeout error, got: %v", err)
		}
		if elapsed >= 70*time.Millisecond {
			t.Fatalf("expected preemptive timeout around 20ms, took %v", elapsed)
		}
		if got := svr.calls.Load(); got != 0 {
			t.Fatalf("downstream received %d calls", got)
		}
	})
}

func TestUnaryLifecycleSlowResolverPreemptsInDefaultMode(t *testing.T) {
	_, svr := startUnaryServer(t, &unaryHooks{})
	slowResolver := &discovery.SynthesizedResolver{
		TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
			return "slow-target"
		},
		ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
			time.Sleep(90 * time.Millisecond)
			return discovery.Result{}, errors.New("resolver-late-error")
		},
		NameFunc: func() string { return "slow_test_resolver" },
	}
	cli, err := testservice.NewClient("direct",
		client.WithResolver(slowResolver),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(20*time.Millisecond),
		client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
	)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "slow-resolve"})
	elapsed := time.Since(start)
	if !kerrors.IsTimeoutError(err) {
		t.Fatalf("expected ErrRPCTimeout from slow resolver, got: %v", err)
	}
	if strings.Contains(err.Error(), "unknown error: context deadline not set?") {
		t.Fatalf("unexpected missing-deadline message in resolver timeout error: %v", err)
	}
	if elapsed >= 70*time.Millisecond {
		t.Fatalf("expected preemptive resolver timeout around 20ms, took %v", elapsed)
	}
	if got := svr.calls.Load(); got != 0 {
		t.Fatalf("server calls = %d, want 0", got)
	}
}

type defaultTimeoutUnaryHooks struct {
	unaryHooks
	defaultTimeout time.Duration
}

func (h *defaultTimeoutUnaryHooks) DefaultUnaryRPCTimeout() time.Duration {
	return h.defaultTimeout
}

func TestUnaryLifecycleContextAwareResolverTimeout(t *testing.T) {
	startUnaryServer(t, &unaryHooks{})
	ctxAwareResolver := &discovery.SynthesizedResolver{
		TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
			return "ctx-aware-target"
		},
		ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
			<-ctx.Done()
			return discovery.Result{}, ctx.Err()
		},
		NameFunc: func() string { return "ctx_aware_test_resolver" },
	}
	cli, err := testservice.NewClient("direct",
		client.WithResolver(ctxAwareResolver),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(20*time.Millisecond),
		client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "ctx-resolve"})
	if !kerrors.IsTimeoutError(err) {
		t.Fatalf("expected timeout error (not ErrServiceDiscovery), got: %v", err)
	}
	if errors.Is(err, kerrors.ErrServiceDiscovery) {
		t.Fatalf("context-aware resolver timeout misclassified as ErrServiceDiscovery: %v", err)
	}
	if strings.Contains(err.Error(), "unknown error: context deadline not set?") {
		t.Fatalf("unexpected missing-deadline message: %v", err)
	}
}

func TestUnaryLifecycleBusinessDeadlineWithDefaultTimeout(t *testing.T) {
	rpctimeout.EnableGlobalNeedFineGrainedErrCode()
	t.Cleanup(rpctimeout.DisableGlobalNeedFineGrainedErrCode)

	addr, svr := startUnaryServer(t, &unaryHooks{})
	cli, err := testservice.NewClient("direct",
		client.WithHostPorts(addr),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(0),
		client.WithUnaryLifecycle(&defaultTimeoutUnaryHooks{
			unaryHooks:     unaryHooks{prepareOnCaller: true},
			defaultTimeout: 3 * time.Second,
		}),
		client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
			return func(ctx context.Context, req, resp interface{}) error {
				time.Sleep(40 * time.Millisecond)
				return next(ctx, req, resp)
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	_, err = cli.EchoPingPong(ctx, &kt.Request{Message: "biz-deadline"})
	if !errors.Is(err, kerrors.ErrTimeoutByBusiness) {
		t.Fatalf("expected ErrTimeoutByBusiness (124), got: %v", err)
	}
	if got := svr.calls.Load(); got != 0 {
		t.Fatalf("server calls = %d, want 0", got)
	}
}

func TestUnaryLifecycleResolverInternalCanceledStaysServiceDiscovery(t *testing.T) {
	startUnaryServer(t, &unaryHooks{})
	internalErr := fmt.Errorf("internal lookup canceled: %w", context.Canceled)
	resolver := &discovery.SynthesizedResolver{
		TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
			return "internal-canceled-target"
		},
		ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
			return discovery.Result{}, internalErr
		},
		NameFunc: func() string { return "internal_canceled_resolver" },
	}
	cli, err := testservice.NewClient("direct",
		client.WithResolver(resolver),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(200*time.Millisecond),
		client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "internal-cancel"})
	if !errors.Is(err, kerrors.ErrServiceDiscovery) {
		t.Fatalf("expected ErrServiceDiscovery, got: %v", err)
	}
	if kerrors.IsTimeoutError(err) {
		t.Fatalf("internal canceled resolver error misclassified as timeout: %v", err)
	}
}

func TestUnaryLifecycleResolverParentDeadlineRaceReturnsTimeout(t *testing.T) {
	rpctimeout.EnableGlobalNeedFineGrainedErrCode()
	t.Cleanup(rpctimeout.DisableGlobalNeedFineGrainedErrCode)

	startUnaryServer(t, &unaryHooks{})
	resolver := &discovery.SynthesizedResolver{
		TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
			return target.ServiceName()
		},
		ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
			time.Sleep(25 * time.Millisecond)
			return discovery.Result{}, ctx.Err()
		},
		NameFunc: func() string { return "deadline_race_resolver" },
	}
	for i := 0; i < 5; i++ {
		cli, err := testservice.NewClient(fmt.Sprintf("race-target-%d", i),
			client.WithResolver(resolver),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(200*time.Millisecond),
			client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
		)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_, err = cli.EchoPingPong(ctx, &kt.Request{Message: "deadline-race"})
		cancel()
		if !errors.Is(err, kerrors.ErrTimeoutByBusiness) {
			t.Fatalf("iter %d: expected ErrTimeoutByBusiness (124), got: %v", i, err)
		}
	}
}

func TestUnaryLifecycleMWTimeoutNoTimeoutFastPathRecordsAttemptBegin(t *testing.T) {
	addr, svr := startUnaryServer(t, &unaryHooks{})
	cli, err := testservice.NewClient("direct",
		client.WithHostPorts(addr),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(0),
		client.WithUnaryMiddlewareTimeout(true),
		client.WithUnaryLifecycle(&defaultTimeoutUnaryHooks{
			unaryHooks:     unaryHooks{prepareOnCaller: true},
			defaultTimeout: 20 * time.Millisecond,
		}),
		client.WithMiddleware(func(next endpoint.Endpoint) endpoint.Endpoint {
			return func(ctx context.Context, req, resp interface{}) error {
				time.Sleep(35 * time.Millisecond)
				return next(ctx, req, resp)
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "mw-fast-path"})
	if !kerrors.IsTimeoutError(err) {
		t.Fatalf("expected timeout error from default timeout after slow MW, got: %v", err)
	}
	if got := svr.calls.Load(); got != 0 {
		t.Fatalf("server calls = %d, want 0", got)
	}
}

type hookLoadbalancer struct {
	name      string
	getPicker func(discovery.Result) loadbalance.Picker
}

func (l *hookLoadbalancer) GetPicker(res discovery.Result) loadbalance.Picker {
	return l.getPicker(res)
}

func (l *hookLoadbalancer) Name() string {
	return l.name
}

type hookPicker struct {
	next    func(ctx context.Context, req interface{}) discovery.Instance
	recycle func()
}

func (p *hookPicker) Next(ctx context.Context, req interface{}) discovery.Instance {
	return p.next(ctx, req)
}

func (p *hookPicker) Recycle() {
	if p.recycle != nil {
		p.recycle()
	}
}

func TestUnaryLifecycleLateResolverSkipsPickerNext(t *testing.T) {
	addr, svr := startUnaryServer(t, &unaryHooks{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)
	resolveDone := make(chan struct{})
	var resolveDoneOnce sync.Once
	var nextCalls atomic.Int32
	resolver := &discovery.SynthesizedResolver{
		TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
			return "late-resolver-target"
		},
		ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
			<-release
			resolveDoneOnce.Do(func() { close(resolveDone) })
			return discovery.Result{
				Cacheable: true,
				CacheKey:  "late-resolver",
				Instances: []discovery.Instance{discovery.NewInstance("tcp", addr, 10, nil)},
			}, nil
		},
		NameFunc: func() string { return "late_resolver_skips_picker" },
	}
	lb := &hookLoadbalancer{
		name: "late_resolver_lb",
		getPicker: func(res discovery.Result) loadbalance.Picker {
			return &hookPicker{
				next: func(ctx context.Context, req interface{}) discovery.Instance {
					nextCalls.Add(1)
					if len(res.Instances) == 0 {
						return nil
					}
					return res.Instances[0]
				},
			}
		},
	}
	cli, err := testservice.NewClient("late-resolver-svc",
		client.WithResolver(resolver),
		client.WithLoadBalancer(lb),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(30*time.Millisecond),
		client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
	)
	if err != nil {
		t.Fatal(err)
	}
	req := &kt.Request{Message: "orig"}
	_, err = cli.EchoPingPong(context.Background(), req)
	if !kerrors.IsTimeoutError(err) {
		unlock()
		t.Fatalf("expected timeout error from blocked resolver, got: %v", err)
	}
	req.Message = "REUSED-AFTER-RPC"
	unlock()
	select {
	case <-resolveDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for late resolver to finish")
	}
	time.Sleep(20 * time.Millisecond)
	if got := nextCalls.Load(); got != 0 {
		t.Fatalf("Picker.Next called %d times after RPC timeout, want 0", got)
	}
	if got := svr.calls.Load(); got != 0 {
		t.Fatalf("server calls = %d, want 0", got)
	}
}

func TestUnaryLifecyclePickerEnteredBeforeTimeoutRecycles(t *testing.T) {
	addr, svr := startUnaryServer(t, &unaryHooks{})
	entered := make(chan struct{})
	var enteredOnce sync.Once
	unblock := make(chan struct{})
	var unblockOnce sync.Once
	release := func() { unblockOnce.Do(func() { close(unblock) }) }
	t.Cleanup(release)
	var recycled atomic.Int32
	resolver := &discovery.SynthesizedResolver{
		TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
			return "slow-picker-target"
		},
		ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
			return discovery.Result{
				Cacheable: true,
				CacheKey:  "slow-picker",
				Instances: []discovery.Instance{discovery.NewInstance("tcp", addr, 10, nil)},
			}, nil
		},
		NameFunc: func() string { return "slow_picker_resolver" },
	}
	lb := &hookLoadbalancer{
		name: "slow_picker_lb",
		getPicker: func(res discovery.Result) loadbalance.Picker {
			return &hookPicker{
				next: func(ctx context.Context, req interface{}) discovery.Instance {
					enteredOnce.Do(func() { close(entered) })
					<-unblock
					return res.Instances[0]
				},
				recycle: func() {
					recycled.Add(1)
				},
			}
		},
	}
	cli, err := testservice.NewClient("slow-picker-svc",
		client.WithResolver(resolver),
		client.WithLoadBalancer(lb),
		client.WithTransportProtocol(transport.TTHeaderFramed),
		client.WithRPCTimeout(25*time.Millisecond),
		client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "slow-picker"})
	if !kerrors.IsTimeoutError(err) {
		release()
		t.Fatalf("expected timeout error from slow picker, got: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		release()
		t.Fatal("expected picker.Next to have been entered before timeout")
	}
	release()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if recycled.Load() == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := recycled.Load(); got != 1 {
		t.Fatalf("picker recycled = %d, want 1", got)
	}
	if got := svr.calls.Load(); got != 0 {
		t.Fatalf("server calls = %d, want 0", got)
	}
}

func TestResolveBlockedGetPickerSkipsNextAndRecyclesOnce(t *testing.T) {
	cases := []struct {
		name      string
		opts      func(addr string) []client.Option
		retryOnce bool
	}{
		{
			name: "proxyless_default",
			opts: func(_ string) []client.Option {
				return []client.Option{
					client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
					client.WithRPCTimeout(40 * time.Millisecond),
				}
			},
		},
		{
			name: "proxyless_mw_timeout",
			opts: func(_ string) []client.Option {
				return []client.Option{
					client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
					client.WithUnaryMiddlewareTimeout(true),
					client.WithRPCTimeout(40 * time.Millisecond),
				}
			},
		},
		{
			name: "legacy_kitex",
			opts: func(_ string) []client.Option {
				return []client.Option{
					client.WithRPCTimeout(40 * time.Millisecond),
				}
			},
		},
		{
			name: "proxyless_retry_reselect",
			opts: func(_ string) []client.Option {
				return []client.Option{
					client.WithUnaryLifecycle(&unaryHooks{prepareOnCaller: true}),
					client.WithConnectTimeout(10 * time.Millisecond),
					client.WithRPCTimeout(40 * time.Millisecond),
				}
			},
			retryOnce: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			addr, svr := startUnaryServer(t, &unaryHooks{})
			deadAddr := addr
			if tc.retryOnce {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				deadAddr = ln.Addr().String()
				_ = ln.Close()
			}
			release := make(chan struct{})
			var releaseOnce atomic.Bool
			unlock := func() {
				if releaseOnce.CompareAndSwap(false, true) {
					close(release)
				}
			}
			t.Cleanup(unlock)

			var getCalls, lateNextCalls, recycled atomic.Int32
			resolver := &discovery.SynthesizedResolver{
				TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
					return "blocked-getpicker-" + tc.name
				},
				ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
					instAddr := addr
					if tc.retryOnce {
						instAddr = deadAddr
					}
					return discovery.Result{
						Cacheable: true,
						CacheKey:  "blocked-getpicker-" + tc.name,
						Instances: []discovery.Instance{discovery.NewInstance("tcp", instAddr, 10, nil)},
					}, nil
				},
				NameFunc: func() string { return "blocked_getpicker_resolver_" + tc.name },
			}
			lb := &hookLoadbalancer{
				name: "blocked_getpicker_lb_" + tc.name,
				getPicker: func(res discovery.Result) loadbalance.Picker {
					n := getCalls.Add(1)
					if tc.retryOnce && n == 1 {
						return &hookPicker{
							next: func(ctx context.Context, req interface{}) discovery.Instance {
								return res.Instances[0]
							},
						}
					}
					<-release
					return &hookPicker{
						next: func(ctx context.Context, req interface{}) discovery.Instance {
							lateNextCalls.Add(1)
							return res.Instances[0]
						},
						recycle: func() {
							recycled.Add(1)
						},
					}
				},
			}
			opts := []client.Option{
				client.WithResolver(resolver),
				client.WithLoadBalancer(lb),
				client.WithTransportProtocol(transport.TTHeaderFramed),
			}
			opts = append(opts, tc.opts(addr)...)
			cli, err := testservice.NewClient("blocked-getpicker-svc-"+tc.name, opts...)
			if err != nil {
				t.Fatal(err)
			}
			req := &kt.Request{Message: "orig"}
			_, err = cli.EchoPingPong(context.Background(), req)
			if !kerrors.IsTimeoutError(err) {
				t.Fatalf("expected timeout error from blocked GetPicker, got: %v", err)
			}
			req.Message = "REUSED-AFTER-RPC"
			unlock()

			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if recycled.Load() >= 1 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(20 * time.Millisecond)
			if got := lateNextCalls.Load(); got != 0 {
				t.Fatalf("blocked picker Next called %d times after timeout, want 0", got)
			}
			if got := recycled.Load(); got != 1 {
				t.Fatalf("blocked picker recycled = %d, want 1", got)
			}
			if got := svr.calls.Load(); got != 0 {
				t.Fatalf("server calls = %d, want 0", got)
			}
		})
	}
}

func TestLegacyResolveBlockedPickerNextSkipsDownstreamSend(t *testing.T) {
	for _, withIMW := range []bool{true, false} {
		name := "without_instance_mw"
		if withIMW {
			name = "with_instance_mw"
		}
		t.Run(name, func(t *testing.T) {
			addr, svr := startUnaryServer(t, &unaryHooks{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unlock := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(unlock)

			var pickCalls, recycled, imwCalls atomic.Int32
			resolver := &discovery.SynthesizedResolver{
				TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
					return "legacy-blocked-next-" + name
				},
				ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
					return discovery.Result{
						Cacheable: true,
						CacheKey:  "legacy-blocked-next-" + name,
						Instances: []discovery.Instance{discovery.NewInstance("tcp", addr, 10, nil)},
					}, nil
				},
				NameFunc: func() string { return "legacy_blocked_next_resolver_" + name },
			}
			lb := &hookLoadbalancer{
				name: "legacy_blocked_next_lb_" + name,
				getPicker: func(res discovery.Result) loadbalance.Picker {
					return &hookPicker{
						next: func(ctx context.Context, req interface{}) discovery.Instance {
							if pickCalls.Add(1) == 2 {
								<-release
							}
							return res.Instances[0]
						},
						recycle: func() {
							if pickCalls.Load() >= 2 {
								recycled.Add(1)
							}
						},
					}
				},
			}
			opts := []client.Option{
				client.WithResolver(resolver),
				client.WithLoadBalancer(lb),
				client.WithTransportProtocol(transport.TTHeaderFramed),
				client.WithRPCTimeout(40 * time.Millisecond),
			}
			if withIMW {
				opts = append(opts, client.WithInstanceMW(func(next endpoint.Endpoint) endpoint.Endpoint {
					return func(ctx context.Context, req, resp interface{}) error {
						imwCalls.Add(1)
						return next(ctx, req, resp)
					}
				}))
			}
			cli, err := testservice.NewClient("legacy-blocked-next-svc-"+name, opts...)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "first"}); err != nil {
				t.Fatalf("first call failed: %v", err)
			}
			if got := svr.calls.Load(); got != 1 {
				t.Fatalf("after first call: server calls = %d, want 1", got)
			}
			if withIMW && imwCalls.Load() != 1 {
				t.Fatalf("after first call: instance mw calls = %d, want 1", imwCalls.Load())
			}

			req := &kt.Request{Message: "orig-2"}
			_, err = cli.EchoPingPong(context.Background(), req)
			if !kerrors.IsTimeoutError(err) {
				unlock()
				t.Fatalf("expected timeout error from blocked Picker.Next, got: %v", err)
			}
			req.Message = "REUSED-AFTER-RPC"
			unlock()

			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if recycled.Load() >= 1 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(30 * time.Millisecond)
			if got := recycled.Load(); got != 1 {
				t.Fatalf("blocked picker recycled = %d, want 1", got)
			}
			if got := svr.calls.Load(); got != 1 {
				t.Fatalf("late Picker.Next sent request to server: calls = %d, want 1", got)
			}
			if withIMW && imwCalls.Load() != 1 {
				t.Fatalf("late Picker.Next entered instance middleware: calls = %d, want 1", imwCalls.Load())
			}
		})
	}
}

func TestLegacyResolveParentCancelInPickerSkipsDownstreamSend(t *testing.T) {
	cases := []struct {
		name     string
		withIMW  bool
		external bool
	}{
		{name: "cancel_in_picker_with_instance_mw", withIMW: true},
		{name: "cancel_in_picker_without_instance_mw", withIMW: false},
		{name: "external_goroutine_cancel_during_picker", withIMW: true, external: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			addr, svr := startUnaryServer(t, &unaryHooks{})
			inPicker := make(chan struct{})
			var inPickerOnce sync.Once
			parentDone := make(chan struct{})
			var parentDoneOnce sync.Once
			markParentDone := func() { parentDoneOnce.Do(func() { close(parentDone) }) }
			t.Cleanup(markParentDone)

			var pickCalls, recycled, imwCalls atomic.Int32
			var cancelFn context.CancelFunc
			var cancelMu sync.Mutex
			resolver := &discovery.SynthesizedResolver{
				TargetFunc: func(ctx context.Context, target rpcinfo.EndpointInfo) string {
					return "legacy-parent-cancel-" + tc.name
				},
				ResolveFunc: func(ctx context.Context, desc string) (discovery.Result, error) {
					return discovery.Result{
						Cacheable: true,
						CacheKey:  "legacy-parent-cancel-" + tc.name,
						Instances: []discovery.Instance{discovery.NewInstance("tcp", addr, 10, nil)},
					}, nil
				},
				NameFunc: func() string { return "legacy_parent_cancel_resolver_" + tc.name },
			}
			lb := &hookLoadbalancer{
				name: "legacy_parent_cancel_lb_" + tc.name,
				getPicker: func(res discovery.Result) loadbalance.Picker {
					return &hookPicker{
						next: func(ctx context.Context, req interface{}) discovery.Instance {
							if pickCalls.Add(1) == 2 {
								if tc.external {
									inPickerOnce.Do(func() { close(inPicker) })
									<-parentDone
								} else {
									cancelMu.Lock()
									fn := cancelFn
									cancelMu.Unlock()
									fn()
								}
								if ctx.Err() == nil {
									t.Errorf("expected ctx.Err() != nil after parent cancel")
								}
							}
							return res.Instances[0]
						},
						recycle: func() {
							if pickCalls.Load() >= 2 {
								recycled.Add(1)
							}
						},
					}
				},
			}
			opts := []client.Option{
				client.WithResolver(resolver),
				client.WithLoadBalancer(lb),
				client.WithTransportProtocol(transport.TTHeaderFramed),
				client.WithRPCTimeout(time.Second),
			}
			if tc.withIMW {
				opts = append(opts, client.WithInstanceMW(func(next endpoint.Endpoint) endpoint.Endpoint {
					return func(ctx context.Context, req, resp interface{}) error {
						imwCalls.Add(1)
						return next(ctx, req, resp)
					}
				}))
			}
			cli, err := testservice.NewClient("legacy-parent-cancel-svc-"+tc.name, opts...)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "first"}); err != nil {
				t.Fatalf("first call failed: %v", err)
			}
			if got := svr.calls.Load(); got != 1 {
				t.Fatalf("after first call: server calls = %d, want 1", got)
			}
			if tc.withIMW && imwCalls.Load() != 1 {
				t.Fatalf("after first call: instance mw calls = %d, want 1", imwCalls.Load())
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancelMu.Lock()
			cancelFn = cancel
			cancelMu.Unlock()
			defer cancel()

			var extDone chan struct{}
			if tc.external {
				extDone = make(chan struct{})
				go func() {
					defer close(extDone)
					select {
					case <-inPicker:
						cancel()
					case <-time.After(time.Second):
					}
					markParentDone()
				}()
			}

			_, err = cli.EchoPingPong(ctx, &kt.Request{Message: "canceled-2"})
			if extDone != nil {
				<-extDone
			}
			if !kerrors.IsTimeoutError(err) {
				t.Fatalf("expected timeout/cancel error, got: %v", err)
			}
			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if recycled.Load() >= 1 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(20 * time.Millisecond)
			if got := recycled.Load(); got != 1 {
				t.Fatalf("canceled picker recycled = %d, want 1", got)
			}
			if tc.withIMW && imwCalls.Load() != 1 {
				t.Fatalf("canceled request entered instance middleware: calls = %d, want 1", imwCalls.Load())
			}
			if got := svr.calls.Load(); got != 1 {
				t.Fatalf("canceled request reached server: calls = %d, want 1", got)
			}
		})
	}
}

type governedTimeoutHooks struct {
	unaryHooks
	governedTimeout time.Duration
	clearToZero     bool
	preferErr       bool
	sawAttemptErr   atomic.Bool
}

func (h *governedTimeoutHooks) ClientPrepare(ctx context.Context, c *remote.UnaryCall) error {
	if h.governedTimeout > 0 {
		c.GovernedRPCTimeout = h.governedTimeout
	}
	if h.clearToZero {
		if cfg := rpcinfo.AsMutableRPCConfig(c.Request.RPCInfo().Config()); cfg != nil {
			_ = cfg.SetRPCTimeout(0)
		}
	}
	return h.unaryHooks.ClientPrepare(ctx, c)
}

func (h *governedTimeoutHooks) ClientFinish(_ context.Context, c *remote.UnaryCall) error {
	if c.Err != nil {
		h.sawAttemptErr.Store(true)
	}
	if h.preferErr && c.Err != nil {
		return remote.NewTransErrorWithMsg(1204, "error_code=1204 governed timeout")
	}
	return nil
}

func (h *governedTimeoutHooks) MapFinishError(_ context.Context, _ *remote.UnaryCall, original, finishErr error) error {
	if h.preferErr && original != nil && finishErr != nil {
		return finishErr
	}
	return nil
}

func (h *governedTimeoutHooks) PreferAttemptError(_ context.Context, err error) bool {
	var te *remote.TransError
	return h.preferErr && errors.As(err, &te) && te.TypeID() == 1204
}

func TestUnaryLifecycleGovernedTimeoutLockedZeroAndClear(t *testing.T) {
	t.Run("locked_zero_honors_governed_timeout_without_meta_prepared", func(t *testing.T) {
		addr := governedSilentServer(t)
		h := &governedTimeoutHooks{governedTimeout: 40 * time.Millisecond, preferErr: true}
		h.prepareOnCaller = false
		h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
			remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
			return nil
		}
		cli, err := testservice.NewClient("meshlib.lockedzero",
			client.WithUnaryLifecycle(h),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(0))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = cli.EchoPingPong(context.Background(), &kt.Request{Message: "wait"})
		elapsed := time.Since(start)
		if elapsed > 400*time.Millisecond {
			t.Fatalf("locked-zero governed timeout did not fire promptly: elapsed=%v err=%v", elapsed, err)
		}
		var te *remote.TransError
		if !errors.As(err, &te) || te.TypeID() != 1204 {
			t.Fatalf("expected mapped 1204 error, got %v", err)
		}
		if !h.sawAttemptErr.Load() {
			t.Fatal("expected ClientFinish to observe attempt error")
		}
	})

	t.Run("unlocked_clear_to_zero_clears_deadline", func(t *testing.T) {
		addr, _ := startUnaryServer(t, &unaryHooks{})
		h := &governedTimeoutHooks{clearToZero: true}
		h.prepareOnCaller = true
		h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
			remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
			return nil
		}
		cli, err := testservice.NewClient("meshlib.clearzero",
			client.WithUnaryLifecycle(h),
			client.WithTransportProtocol(transport.TTHeaderFramed),
			client.WithRPCTimeout(25*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := cli.EchoPingPong(context.Background(), &kt.Request{Message: "ok"})
		if err != nil || resp.GetMessage() != "echo:ok" {
			t.Fatalf("expected success after clearing timeout to 0, got resp=%v err=%v", resp, err)
		}
	})

	t.Run("locked_zero_with_cancelable_parent_honors_governed_timeout", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			preferErr bool
		}{
			{name: "prefer_attempt_err", preferErr: true},
			{name: "default_timeout_err", preferErr: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				addr := governedSilentServer(t)
				h := &governedTimeoutHooks{governedTimeout: 40 * time.Millisecond, preferErr: tc.preferErr}
				h.prepareOnCaller = false
				h.prepare = func(_ context.Context, c *remote.UnaryCall) error {
					remoteinfo.AsRemoteInfo(c.Request.RPCInfo().To()).SetInstance(discovery.NewInstance("tcp", addr, 1, nil))
					return nil
				}
				cli, err := testservice.NewClient("meshlib.lockedzero.cancelable",
					client.WithUnaryLifecycle(h),
					client.WithTransportProtocol(transport.TTHeaderFramed),
					client.WithRPCTimeout(0))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				start := time.Now()
				_, err = cli.EchoPingPong(ctx, &kt.Request{Message: "wait"})
				elapsed := time.Since(start)
				if elapsed > 400*time.Millisecond {
					t.Fatalf("locked-zero governed timeout with cancelable parent did not fire promptly: elapsed=%v err=%v", elapsed, err)
				}
				if !errors.Is(err, kerrors.ErrRPCTimeout) {
					t.Fatalf("expected kerrors.ErrRPCTimeout, got %v", err)
				}
				if !strings.Contains(err.Error(), "timeout=40ms") || strings.Contains(err.Error(), "unknown error") {
					t.Fatalf("expected backfilled 40ms governed timeout error, got %v", err)
				}
				deadline := time.Now().Add(200 * time.Millisecond)
				for !h.sawAttemptErr.Load() && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if !h.sawAttemptErr.Load() {
					t.Fatal("expected ClientFinish to observe attempt error")
				}
			})
		}
	})
}
