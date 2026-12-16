package retry

import (
	"context"
	"errors"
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
