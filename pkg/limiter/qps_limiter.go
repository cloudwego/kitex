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

package limiter

import (
	"context"
	"sync/atomic"
	"time"
)

var fixedWindowTime = time.Second

// qpsLimiter implements the RateLimiter interface.
type qpsLimiter struct {
	fractionalRemainder int64
	limit               int32
	tokens              int32
	interval            time.Duration
	once                int32
	ticker              *time.Ticker
	tickerDone          chan bool
}

// NewQPSLimiter creates qpsLimiter.
func NewQPSLimiter(interval time.Duration, limit int) RateLimiter {
	once := calcOnce(interval, limit)
	l := &qpsLimiter{
		limit:    int32(limit),
		interval: interval,
		tokens:   once,
		once:     once,
	}
	go l.startTicker(interval)
	return l
}

// UpdateLimit update limitation of QPS. It is **not** concurrent-safe.
func (l *qpsLimiter) UpdateLimit(limit int) {
	once := calcOnce(l.interval, limit)
	atomic.StoreInt32(&l.limit, int32(limit))
	atomic.StoreInt32(&l.once, once)
	atomic.StoreInt64(&l.fractionalRemainder, 0)
	l.resetTokens(once)
}

// UpdateQPSLimit update the interval and limit. It is **not** concurrent-safe.
func (l *qpsLimiter) UpdateQPSLimit(interval time.Duration, limit int) {
	once := calcOnce(interval, limit)
	atomic.StoreInt32(&l.limit, int32(limit))
	atomic.StoreInt32(&l.once, once)
	atomic.StoreInt64(&l.fractionalRemainder, 0)
	l.resetTokens(once)
	if interval != l.interval {
		l.interval = interval
		l.stopTicker()
		go l.startTicker(interval)
	}
}

// Acquire one token.
func (l *qpsLimiter) Acquire(ctx context.Context) bool {
	if atomic.LoadInt32(&l.limit) <= 0 {
		return true
	}
	if atomic.LoadInt32(&l.tokens) <= 0 {
		return false
	}
	return atomic.AddInt32(&l.tokens, -1) >= 0
}

// Status returns the current status.
func (l *qpsLimiter) Status(ctx context.Context) (max, cur int, interval time.Duration) {
	max = int(atomic.LoadInt32(&l.limit))
	cur = int(atomic.LoadInt32(&l.tokens))
	interval = l.interval
	return
}

func (l *qpsLimiter) startTicker(interval time.Duration) {
	l.ticker = time.NewTicker(interval)
	defer l.ticker.Stop()
	l.tickerDone = make(chan bool, 1)
	tc := l.ticker.C
	td := l.tickerDone
	// ticker and tickerDone can be reset, cannot use l.ticker or l.tickerDone directly
	for {
		select {
		case <-tc:
			l.updateToken()
		case <-td:
			return
		}
	}
}

func (l *qpsLimiter) stopTicker() {
	if l.tickerDone == nil {
		return
	}
	select {
	case l.tickerDone <- true:
	default:
	}
}

// Some deviation is allowed here to gain better performance.
func (l *qpsLimiter) updateToken() {
	if atomic.LoadInt32(&l.limit) < atomic.LoadInt32(&l.tokens) {
		return
	}

	if step := calcFractionalStep(l.interval, int(atomic.LoadInt32(&l.limit))); step > 0 {
		l.updateFractionalToken(step)
		return
	}

	once := atomic.LoadInt32(&l.once)

	delta := atomic.LoadInt32(&l.limit) - atomic.LoadInt32(&l.tokens)

	if delta > once || delta < 0 {
		delta = once
	}

	newTokens := atomic.AddInt32(&l.tokens, delta)
	if newTokens < once {
		atomic.StoreInt32(&l.tokens, once)
	}
}

func (l *qpsLimiter) updateFractionalToken(step int64) {
	window := int64(fixedWindowTime)
	if step <= 0 || window <= 0 {
		return
	}
	limit := atomic.LoadInt32(&l.limit)
	if limit <= 0 || atomic.LoadInt32(&l.tokens) >= limit {
		return
	}

	for {
		remainder := atomic.LoadInt64(&l.fractionalRemainder)
		next := remainder + step
		if next < window {
			if atomic.CompareAndSwapInt64(&l.fractionalRemainder, remainder, next) {
				return
			}
			continue
		}
		if !atomic.CompareAndSwapInt64(&l.fractionalRemainder, remainder, next-window) {
			continue
		}
		l.addFractionalToken()
		return
	}
}

func (l *qpsLimiter) addFractionalToken() {
	for {
		limit := atomic.LoadInt32(&l.limit)
		if limit <= 0 {
			return
		}
		tokens := atomic.LoadInt32(&l.tokens)
		if tokens >= limit {
			return
		}
		next := tokens + 1
		if next < 1 {
			next = 1
		}
		if next > limit {
			next = limit
		}
		if atomic.CompareAndSwapInt32(&l.tokens, tokens, next) {
			return
		}
	}
}

func calcOnce(interval time.Duration, limit int) int32 {
	if interval > time.Second {
		interval = time.Second
	}
	once := int32(float64(limit) / (fixedWindowTime.Seconds() / interval.Seconds()))
	if once < 0 {
		once = 0
	}
	if once == 0 && limit > 0 {
		once = 1
	}
	return once
}

// calcFractionalStep returns the per-tick refill numerator when the integer
// tokens-per-tick calculation truncates to zero. One token is added each time
// the accumulated numerator reaches fixedWindowTime.
func calcFractionalStep(interval time.Duration, limit int) int64 {
	if limit <= 0 || interval <= 0 {
		return 0
	}
	if interval > time.Second {
		interval = time.Second
	}
	step := int64(limit) * int64(interval)
	if step >= int64(fixedWindowTime) {
		return 0
	}
	return step
}

func (l *qpsLimiter) resetTokens(once int32) {
	if atomic.LoadInt32(&l.tokens) > once {
		atomic.StoreInt32(&l.tokens, once)
	}
}
