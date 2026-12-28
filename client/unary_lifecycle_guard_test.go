package client_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
	"github.com/cloudwego/kitex/pkg/rpcinfo"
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
