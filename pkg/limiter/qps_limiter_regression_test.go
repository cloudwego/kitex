/*
 * Copyright 2026 CloudWeGo Authors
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

package limiter

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

func newQPSLimiterWithoutTicker(interval time.Duration, limit int) *qpsLimiter {
	once := calcOnce(interval, limit)
	return &qpsLimiter{
		limit:    int32(limit),
		tokens:   once,
		interval: interval,
		once:     once,
	}
}

func drainTokens(ctx context.Context, limiter RateLimiter) int {
	count := 0
	for limiter.Acquire(ctx) {
		count++
	}
	return count
}

func TestCalcOnceBoundaries(t *testing.T) {
	const interval = 100 * time.Millisecond
	cases := []struct {
		limit int
		want  int32
	}{
		{limit: 1, want: 1},
		{limit: 5, want: 1},
		{limit: 9, want: 1},
		{limit: 10, want: 1},
		{limit: 11, want: 1},
		{limit: 100, want: 10},
		{limit: 0, want: 0},
		{limit: -1, want: 0},
		{limit: -100, want: 0},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("max_qps_%d", tc.limit), func(t *testing.T) {
			if got := calcOnce(interval, tc.limit); got != tc.want {
				t.Fatalf("calcOnce(%v, %d) = %d, want %d", interval, tc.limit, got, tc.want)
			}
		})
	}
}

func TestQPSLimiterRefillByLimit(t *testing.T) {
	const interval = 100 * time.Millisecond
	ctx := context.Background()
	cases := []struct {
		name              string
		limit             int
		wantInitialTokens int
		wantTokensPerSec  int
	}{
		{name: "max_qps_1", limit: 1, wantInitialTokens: 1, wantTokensPerSec: 1},
		{name: "max_qps_5", limit: 5, wantInitialTokens: 1, wantTokensPerSec: 5},
		{name: "max_qps_9", limit: 9, wantInitialTokens: 1, wantTokensPerSec: 9},
		{name: "max_qps_10", limit: 10, wantInitialTokens: 1, wantTokensPerSec: 10},
		// MaxQPS >= 10 keeps the existing per-interval refill behavior.
		{name: "max_qps_11", limit: 11, wantInitialTokens: 1, wantTokensPerSec: 10},
		{name: "max_qps_100", limit: 100, wantInitialTokens: 10, wantTokensPerSec: 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newQPSLimiterWithoutTicker(interval, tc.limit)

			max, cur, itv := l.Status(ctx)
			if max != tc.limit || cur != tc.wantInitialTokens || itv != interval {
				t.Fatalf("initial Status() = (%d, %d, %v), want (%d, %d, %v)",
					max, cur, itv, tc.limit, tc.wantInitialTokens, interval)
			}
			if got := drainTokens(ctx, l); got != tc.wantInitialTokens {
				t.Fatalf("initial tokens = %d, want %d", got, tc.wantInitialTokens)
			}

			// 10 ticks at 100ms cover one second.
			for i := 0; i < 10; i++ {
				l.updateToken()
			}
			max, cur, itv = l.Status(ctx)
			if max != tc.limit || cur != tc.wantTokensPerSec || itv != interval {
				t.Fatalf("Status() after 1s = (%d, %d, %v), want (%d, %d, %v)",
					max, cur, itv, tc.limit, tc.wantTokensPerSec, interval)
			}
			if got := drainTokens(ctx, l); got != tc.wantTokensPerSec {
				t.Fatalf("tokens refilled in 1s = %d, want %d", got, tc.wantTokensPerSec)
			}

			for i := 0; i < 10; i++ {
				l.updateToken()
			}
			if got := drainTokens(ctx, l); got != tc.wantTokensPerSec {
				t.Fatalf("tokens refilled in second second = %d, want %d", got, tc.wantTokensPerSec)
			}
		})
	}
}

func TestQPSLimiterNonPositiveMaxQPS(t *testing.T) {
	const interval = 100 * time.Millisecond
	ctx := context.Background()
	for _, limit := range []int{0, -1, -100} {
		t.Run(fmt.Sprintf("max_qps_%d", limit), func(t *testing.T) {
			l := newQPSLimiterWithoutTicker(interval, limit)

			max, cur, itv := l.Status(ctx)
			if max != limit || cur != 0 || itv != interval {
				t.Fatalf("initial Status() = (%d, %d, %v), want (%d, 0, %v)", max, cur, itv, limit, interval)
			}
			for i := 0; i < 100; i++ {
				if !l.Acquire(ctx) {
					t.Fatalf("Acquire() rejected request at index %d for MaxQPS=%d", i, limit)
				}
			}
			for i := 0; i < 20; i++ {
				l.updateToken()
			}
			max, cur, _ = l.Status(ctx)
			if max != limit || cur != 0 {
				t.Fatalf("Status() after refill = (%d, %d), want (%d, 0)", max, cur, limit)
			}
			if !l.Acquire(ctx) {
				t.Fatalf("Acquire() rejected request for MaxQPS=%d", limit)
			}
		})
	}
}

func TestQPSLimiterUpdateLimitLowQPS(t *testing.T) {
	const interval = 100 * time.Millisecond
	ctx := context.Background()

	l := newQPSLimiterWithoutTicker(interval, 100)
	max, cur, itv := l.Status(ctx)
	if max != 100 || cur != 10 || itv != interval {
		t.Fatalf("initial Status() = (%d, %d, %v), want (100, 10, %v)", max, cur, itv, interval)
	}

	// 100 -> 5: tokens must be capped to the new per-interval step and refill at 5 QPS.
	l.UpdateLimit(5)
	max, cur, itv = l.Status(ctx)
	if max != 5 || cur != 1 || itv != interval {
		t.Fatalf("Status() after UpdateLimit(5) = (%d, %d, %v), want (5, 1, %v)", max, cur, itv, interval)
	}
	if got := drainTokens(ctx, l); got != 1 {
		t.Fatalf("tokens after UpdateLimit(5) = %d, want 1", got)
	}
	for i := 0; i < 10; i++ {
		l.updateToken()
	}
	if got := drainTokens(ctx, l); got != 5 {
		t.Fatalf("tokens refilled at MaxQPS=5 in 1s = %d, want 5", got)
	}

	// 5 -> 20: integer refill step takes effect again.
	l.UpdateLimit(20)
	max, cur, _ = l.Status(ctx)
	if max != 20 || cur != 0 {
		t.Fatalf("Status() after UpdateLimit(20) = (%d, %d), want (20, 0)", max, cur)
	}
	l.updateToken()
	if got := drainTokens(ctx, l); got != 2 {
		t.Fatalf("tokens after one tick at MaxQPS=20 = %d, want 2", got)
	}
	for i := 0; i < 10; i++ {
		l.updateToken()
	}
	if got := drainTokens(ctx, l); got != 20 {
		t.Fatalf("tokens refilled at MaxQPS=20 in 1s = %d, want 20", got)
	}

	// Updating to a non-positive limit keeps the unlimited contract.
	l.UpdateLimit(0)
	max, cur, _ = l.Status(ctx)
	if max != 0 || cur != 0 {
		t.Fatalf("Status() after UpdateLimit(0) = (%d, %d), want (0, 0)", max, cur)
	}
	for i := 0; i < 10; i++ {
		if !l.Acquire(ctx) {
			t.Fatalf("Acquire() rejected request after UpdateLimit(0)")
		}
	}
}

func TestQPSLimiterConcurrentAcquireUpdateLimit(t *testing.T) {
	ctx := context.Background()
	l := NewQPSLimiter(10*time.Millisecond, 100)
	updatable, ok := l.(Updatable)
	if !ok {
		t.Fatal("NewQPSLimiter result does not implement Updatable")
	}

	const acquireWorkers = 8
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < acquireWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					l.Acquire(ctx)
				}
			}
		}()
	}

	limits := []int{1, 5, 9, 10, 11, 100, 1000, 0, -1}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				updatable.UpdateLimit(limits[i%len(limits)])
				runtime.Gosched()
			}
		}
	}()

	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()

	// After the updates settle on MaxQPS=5, the limiter must refill instead of
	// rejecting every request forever.
	updatable.UpdateLimit(5)
	deadline := time.Now().Add(2 * time.Second)
	for !l.Acquire(ctx) {
		if time.Now().After(deadline) {
			t.Fatal("MaxQPS=5 did not allow any request after concurrent updates")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
