package retry

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

func TestRetrySelectsBackwardValues(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		name := "failure"
		if mixed {
			name = "mixed"
		}
		t.Run(name, func(t *testing.T) {
			first, second := genRPCInfo(), genRPCInfo()
			ctx := metainfo.WithBackwardValues(rpcinfo.NewCtxWithRPCInfo(context.Background(), first))
			metainfo.SetBackwardValues(ctx, "seed", "initial", "client", "original")
			testErr := errors.New("first")
			decide := &ShouldResultRetry{ErrorRetryWithCtx: func(attempt context.Context, e error, ri rpcinfo.RPCInfo) bool {
				v, _ := metainfo.RecvBackwardValue(attempt, "only-first")
				if v != "first" || e != testErr {
					t.Errorf("retry callback lost first result: %q %v", v, e)
				}
				return true
			}}
			fp := NewFailurePolicyWithResultRetry(decide)
			fp.WithMaxRetryTimes(1)
			policy := BuildFailurePolicy(fp)
			if mixed {
				policy = BuildMixedPolicy(NewMixedPolicyWithResultRetry(1000, decide))
			}
			var calls int32
			last, _, err := NewRetryContainer().WithRetryIfNeeded(ctx, &policy, func(call context.Context, _ Retryer, _, _ interface{}) (rpcinfo.RPCInfo, error) {
				switch atomic.AddInt32(&calls, 1) {
				case 1:
					metainfo.SetBackwardValues(call, "only-first", "first", "seed", "overwritten", "biz-status", "731", "biz-message", "busy", "biz-extra", "first", "crrst", "1")
					return first, testErr
				case 2:
					got := metainfo.RecvAllBackwardValues(call)
					if got["seed"] != "initial" || got["only-first"] != "" || got["biz-status"] != "" {
						t.Errorf("second attempt inherited %v", got)
					}
					// An unrelated concurrent update must survive publication.
					metainfo.SetBackwardValue(ctx, "client", "updated")
					metainfo.SetBackwardValues(call, "selected", "yes", "empty", "")
				default:
					t.Error("extra attempt")
				}
				return second, nil
			}, first, nil, nil)
			got := metainfo.RecvAllBackwardValues(ctx)
			_, present := got["empty"]
			if err != nil || last != second || len(got) != 4 || got["seed"] != "initial" || got["client"] != "updated" || got["selected"] != "yes" || !present {
				t.Fatalf("selected=%v error=%v receiver=%v", last == second, err, got)
			}
		})
	}
}

func TestBackupSelectsBackwardValues(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy Policy
	}{
		{"backup", BuildBackupRequest(NewBackupPolicy(5))},
		{"mixed", BuildMixedPolicy(NewMixedPolicy(5))},
	} {
		for _, winner := range []int32{1, 2} {
			name := "primary"
			if winner == 2 {
				name = "backup"
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				first, second := genRPCInfo(), genRPCInfo()
				ctx := metainfo.WithBackwardValues(rpcinfo.NewCtxWithRPCInfo(context.Background(), first))
				metainfo.SetBackwardValue(ctx, "seed", "initial")
				losingStarted, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var calls int32
				last, _, err := NewRetryContainer().WithRetryIfNeeded(ctx, &tc.policy, func(call context.Context, _ Retryer, _, _ interface{}) (rpcinfo.RPCInfo, error) {
					n := atomic.AddInt32(&calls, 1)
					ri := first
					if n == 2 {
						ri = second
					}
					if n == winner {
						select {
						case <-losingStarted:
						case <-time.After(2 * time.Second):
							t.Error("other attempt did not start")
						}
						if _, ok := metainfo.RecvBackwardValue(call, "lost"); ok {
							t.Error("attempts shared a receiver")
						}
						metainfo.SetBackwardValue(call, "selected", name)
						return ri, nil
					}
					metainfo.SetBackwardValues(call, "seed", "lost", "lost", "early")
					close(losingStarted)
					<-release
					metainfo.SetBackwardValues(call, "selected", "lost", "late", "yes")
					close(finished)
					return ri, nil
				}, first, nil, nil)
				close(release)
				select {
				case <-finished:
				case <-time.After(2 * time.Second):
					t.Fatal("other attempt did not finish")
				}
				got := metainfo.RecvAllBackwardValues(ctx)
				if err != nil || (winner == 1 && last != first) || (winner == 2 && last != second) || len(got) != 2 || got["seed"] != "initial" || got["selected"] != name {
					t.Fatalf("error=%v metadata=%v", err, got)
				}
			})
		}
	}
}

func TestRetryEmptyReceiverIsolation(t *testing.T) {
	first, second := genRPCInfo(), genRPCInfo()
	ctx := metainfo.WithBackwardValues(rpcinfo.NewCtxWithRPCInfo(context.Background(), first))
	testErr := errors.New("first")
	decide := &ShouldResultRetry{ErrorRetryWithCtx: func(attempt context.Context, e error, ri rpcinfo.RPCInfo) bool {
		v, _ := metainfo.RecvBackwardValue(attempt, "only-first")
		if v != "first" || e != testErr {
			t.Errorf("retry callback lost first result: %q %v", v, e)
		}
		return true
	}}
	fp := NewFailurePolicyWithResultRetry(decide)
	fp.WithMaxRetryTimes(1)
	policy := BuildFailurePolicy(fp)
	var calls int32
	last, _, err := NewRetryContainer().WithRetryIfNeeded(ctx, &policy, func(call context.Context, _ Retryer, _, _ interface{}) (rpcinfo.RPCInfo, error) {
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			metainfo.SetBackwardValues(call, "only-first", "first", "seed", "overwritten")
			return first, testErr
		case 2:
			got := metainfo.RecvAllBackwardValues(call)
			if len(got) != 0 {
				t.Errorf("second attempt inherited %v", got)
			}
			metainfo.SetBackwardValue(call, "selected", "yes")
		default:
			t.Error("extra attempt")
		}
		return second, nil
	}, first, nil, nil)
	got := metainfo.RecvAllBackwardValues(ctx)
	if err != nil || last != second || len(got) != 1 || got["selected"] != "yes" {
		t.Fatalf("selected=%v error=%v receiver=%v", last == second, err, got)
	}
}

func TestRetryEmptyReceiverLateWorkerAndConcurrentIsolation(t *testing.T) {
	t.Run("late-worker-does-not-pollute-retry", func(t *testing.T) {
		first, second := genRPCInfo(), genRPCInfo()
		ctx := metainfo.WithBackwardValues(rpcinfo.NewCtxWithRPCInfo(context.Background(), first))
		testErr := errors.New("timeout")
		decide := &ShouldResultRetry{ErrorRetryWithCtx: func(context.Context, error, rpcinfo.RPCInfo) bool {
			return true
		}}
		fp := NewFailurePolicyWithResultRetry(decide)
		fp.WithMaxRetryTimes(1)
		policy := BuildFailurePolicy(fp)

		lateWrite := make(chan struct{})
		lateDone := make(chan struct{})
		var calls int32
		last, _, err := NewRetryContainer().WithRetryIfNeeded(ctx, &policy, func(call context.Context, _ Retryer, _, _ interface{}) (rpcinfo.RPCInfo, error) {
			if atomic.AddInt32(&calls, 1) == 1 {
				metainfo.SetBackwardValues(call, "shared", "from-attempt0", "stale", "bad")
				go func() {
					<-lateWrite
					metainfo.SetBackwardValues(call, "shared", "overwritten-late", "stale", "very-bad")
					close(lateDone)
				}()
				return first, testErr
			}
			metainfo.SetBackwardValue(call, "shared", "from-attempt1")
			return second, nil
		}, first, nil, nil)
		close(lateWrite)
		<-lateDone
		got := metainfo.RecvAllBackwardValues(ctx)
		if err != nil || last != second || got["shared"] != "from-attempt1" || got["stale"] != "" {
			t.Fatalf("late attempt polluted receiver: err=%v got=%v", err, got)
		}
	})

	t.Run("concurrent-empty-receivers-do-not-wipe-each-other", func(t *testing.T) {
		ri := genRPCInfo()
		ctx := metainfo.WithBackwardValues(rpcinfo.NewCtxWithRPCInfo(context.Background(), ri))
		decide := &ShouldResultRetry{ErrorRetryWithCtx: func(_ context.Context, e error, _ rpcinfo.RPCInfo) bool {
			return e != nil
		}}
		fp := NewFailurePolicyWithResultRetry(decide)
		fp.WithMaxRetryTimes(1)
		policy := BuildFailurePolicy(fp)

		aSucceeded := make(chan struct{})
		bCanRetry := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, err := NewRetryContainer().WithRetryIfNeeded(ctx, &policy, func(call context.Context, _ Retryer, _, _ interface{}) (rpcinfo.RPCInfo, error) {
				metainfo.SetBackwardValue(call, "from-a", "ok")
				return ri, nil
			}, ri, nil, nil)
			if err != nil {
				t.Errorf("call A failed: %v", err)
			}
			close(aSucceeded)
			<-bCanRetry
		}()
		go func() {
			defer wg.Done()
			var bCalls int32
			_, _, _ = NewRetryContainer().WithRetryIfNeeded(ctx, &policy, func(call context.Context, _ Retryer, _, _ interface{}) (rpcinfo.RPCInfo, error) {
				if atomic.AddInt32(&bCalls, 1) == 1 {
					<-aSucceeded
					close(bCanRetry)
					return ri, errors.New("fail-once")
				}
				return ri, nil
			}, ri, nil, nil)
		}()
		wg.Wait()
		if v, ok := metainfo.RecvBackwardValue(ctx, "from-a"); !ok || v != "ok" {
			t.Fatalf("concurrent retry wiped key from-a: ok=%v v=%q", ok, v)
		}
	})
}

func TestFailureRetryerNoBackwardZeroAlloc(t *testing.T) {
	first := genRPCInfo()
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), first)
	fp := NewFailurePolicy()
	fp.WithMaxRetryTimes(1)
	policy := BuildFailurePolicy(fp)
	rc := NewRetryContainer()
	allocs := testing.AllocsPerRun(100, func() {
		_, _, err := rc.WithRetryIfNeeded(ctx, &policy, func(_ context.Context, _ Retryer, _, _ interface{}) (rpcinfo.RPCInfo, error) {
			return first, nil
		}, first, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 6 {
		// Regression guard: empty-no-backward retry must not allocate a ~320B backwardAttempt wrapper.
		t.Fatalf("unexpected allocations = %v", allocs)
	}
}

func BenchmarkFailureRetryerNoRetry(b *testing.B) {
	first := genRPCInfo()
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), first)
	fp := NewFailurePolicy()
	fp.WithMaxRetryTimes(0)
	policy := BuildFailurePolicy(fp)
	rc := NewRetryContainer()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _ = rc.WithRetryIfNeeded(ctx, &policy, func(_ context.Context, _ Retryer, _, _ interface{}) (rpcinfo.RPCInfo, error) {
			return first, nil
		}, first, nil, nil)
	}
}
