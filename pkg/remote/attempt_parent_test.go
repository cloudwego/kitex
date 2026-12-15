package remote

import (
	"context"
	"fmt"
	"testing"
	"time"
)

type attemptDepthKey struct{ index int }

func wrapAttemptParent(ctx context.Context, n int) context.Context {
	for i := 0; i < n; i++ {
		ctx = context.WithValue(ctx, attemptDepthKey{i}, i)
	}
	return ctx
}

func TestAttemptContextDeepParent(t *testing.T) {
	for _, early := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		a := NewAttemptContext(wrapAttemptParent(ctx, 48), nil, 0)
		if a.Done() != ctx.Done() || a.Err() != nil {
			t.Fatal("wrong initial state")
		}
		if early {
			cancel()
		}
		a.Init()
		if !early {
			cancel()
		}
		if a.Err() != context.Canceled {
			t.Fatal("lost parent error before AfterFunc delivery")
		}
		select {
		case <-a.Done():
		case <-time.After(time.Second):
			t.Fatal("watcher did not close child")
		}
		a.Close()
	}
	a := NewAttemptContext(wrapAttemptParent(context.Background(), 48), nil, 0)
	if a.Done() != nil || a.Err() != nil {
		t.Fatal("uncancellable parent changed")
	}
	a.Init()
	a.Cancel(context.DeadlineExceeded)
	if a.Err() != context.DeadlineExceeded {
		t.Fatal("lost own error")
	}
	a.Close()
}

// A small diagnostic only. The depth sweep is not a traffic distribution.
func BenchmarkAttemptParentLookup(b *testing.B) {
	for _, n := range []int{0, 16, 48, 96} {
		for _, watch := range []bool{false, true} {
			b.Run(fmt.Sprintf("depth%d/watch%t", n, watch), func(b *testing.B) {
				var ctx context.Context = context.Background()
				if watch {
					parent, cancel := context.WithCancel(ctx)
					defer cancel()
					ctx = parent
				}
				ctx = wrapAttemptParent(ctx, n)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					a := NewAttemptContext(ctx, nil, 0)
					a.Init()
					for j := 0; j < 6; j++ {
						if err := a.Err(); err != nil {
							b.Fatal(err)
						}
					}
					a.Init()
					a.Cancel(context.Canceled)
					a.Close()
				}
			})
		}
	}
}
