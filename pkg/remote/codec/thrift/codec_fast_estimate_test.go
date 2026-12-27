/*
 * Copyright 2024 CloudWeGo Authors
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

package thrift

import (
	"bytes"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/pkg/remote"
)

// The diagnostic counters are off in production; these tests read them.
func init() { fastMarshalStats.Store(true) }

// sizeFastMsg writes exactly n deterministic payload bytes. It mimics the
// generated FastCodec contract: BLength equals the FastWriteNocopy output.
type sizeFastMsg struct {
	n int
}

func (m *sizeFastMsg) BLength() int { return m.n }

func (m *sizeFastMsg) FastWriteNocopy(buf []byte, _ thrift.NocopyWriter) int {
	for i := 0; i < m.n; i++ {
		buf[i] = byte(i)
	}
	return m.n
}

func (m *sizeFastMsg) FastRead([]byte) (int, error) { return 0, nil }

// ackWriter is a minimal slice-backed bufiox.Writer that also implements the
// NocopyWrite surface. MallocAck truncates the committed length, which is what
// the direct response path relies on to discard an oversized reservation. The
// scratch path always mallocs the exact used size, so its ack is a no-op.
type ackWriter struct {
	buf []byte
	wl  int
}

func newAckWriter() *ackWriter { return &ackWriter{buf: make([]byte, 0, 4096)} }

func (w *ackWriter) Malloc(n int) ([]byte, error) {
	if n < 0 {
		return nil, fmt.Errorf("negative malloc %d", n)
	}
	if w.wl+n > len(w.buf) {
		nb := make([]byte, w.wl+n)
		copy(nb, w.buf[:w.wl])
		w.buf = nb
	}
	b := w.buf[w.wl : w.wl+n]
	w.wl += n
	return b, nil
}

func (w *ackWriter) WriteBinary(bs []byte) (int, error) {
	b, err := w.Malloc(len(bs))
	if err != nil {
		return 0, err
	}
	copy(b, bs)
	return len(bs), nil
}

func (w *ackWriter) WrittenLen() int { return w.wl }
func (w *ackWriter) Flush() error    { return nil }

func (w *ackWriter) MallocAck(n int) error {
	if n < 0 || n > w.wl {
		return fmt.Errorf("bad ack %d (written %d)", n, w.wl)
	}
	w.wl = n
	return nil
}

// WriteDirect inserts the linked bytes at the position implied by the
// remaining reservation, matching the link buffer's splice semantics.
func (w *ackWriter) WriteDirect(buf []byte, remainCap int) error {
	pos := w.wl - remainCap
	if pos < 0 || pos > w.wl {
		return fmt.Errorf("bad direct position %d (written %d remain %d)", pos, w.wl, remainCap)
	}
	if w.wl+len(buf) > len(w.buf) {
		nb := make([]byte, w.wl+len(buf))
		copy(nb, w.buf[:w.wl])
		w.buf = nb
	}
	copy(w.buf[pos+len(buf):], w.buf[pos:w.wl])
	copy(w.buf[pos:], buf)
	w.wl += len(buf)
	return nil
}

func (w *ackWriter) Bytes() []byte { return w.buf[:w.wl] }

func (w *ackWriter) FastMarshalDirectSafe() {}

var (
	_ remote.NocopyWrite             = (*ackWriter)(nil)
	_ remote.FastMarshalDirectWriter = (*ackWriter)(nil)
)

// unmarkedWriter implements NocopyWrite without opting into the direct path.
type unmarkedWriter struct{ w *ackWriter }

func (w *unmarkedWriter) Malloc(n int) ([]byte, error) { return w.w.Malloc(n) }
func (w *unmarkedWriter) WriteBinary(bs []byte) (int, error) {
	return w.w.WriteBinary(bs)
}
func (w *unmarkedWriter) WrittenLen() int       { return w.w.WrittenLen() }
func (w *unmarkedWriter) Flush() error          { return nil }
func (w *unmarkedWriter) MallocAck(n int) error { return w.w.MallocAck(n) }
func (w *unmarkedWriter) WriteDirect(b []byte, r int) error {
	return w.w.WriteDirect(b, r)
}

var _ remote.NocopyWrite = (*unmarkedWriter)(nil)

func marshalFastMsg(t *testing.T, msg thrift.FastCodec) []byte {
	t.Helper()
	w := newAckWriter()
	if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
		t.Fatalf("fastMarshal: %v", err)
	}
	return append([]byte(nil), w.Bytes()...)
}

func resetFastMarshalHints() {
	fastMarshalHints = sync.Map{}
	fastMarshalRecent.Store(nil)
	atomic.StoreInt64(&fastMarshalHits, 0)
	atomic.StoreInt64(&fastMarshalFallbacks, 0)
	atomic.StoreInt64(&fastMarshalRetries, 0)
}

// setFastMarshalMode resets the process-wide env cache so one test can select
// the exact or direct path regardless of test order.
func setFastMarshalMode(t *testing.T, direct bool) {
	t.Helper()
	fastMarshalDirectOnce = sync.Once{}
	fastMarshalDirectEnabled = false
	if direct {
		t.Setenv("KITEX_FAST_MARSHAL_DIRECT", "1")
	} else {
		t.Setenv("KITEX_FAST_MARSHAL_DIRECT", "0")
	}
	t.Cleanup(func() {
		fastMarshalDirectOnce = sync.Once{}
		fastMarshalDirectEnabled = false
	})
}

// nocopyStringMsg mimics a generated FastCodec that emits one large string
// field: with a nocopy writer the body is linked instead of copied into the
// reservation, so the committed length must include the linked bytes.
type nocopyStringMsg struct {
	s string
}

func (m *nocopyStringMsg) BLength() int { return thrift.Binary.StringLengthNocopy(m.s) }

func (m *nocopyStringMsg) FastWriteNocopy(buf []byte, w thrift.NocopyWriter) int {
	return thrift.Binary.WriteStringNocopy(buf, w, m.s)
}

func (m *nocopyStringMsg) FastRead([]byte) (int, error) { return 0, nil }

func TestFastMarshalDirectLinksLargeStrings(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	msg := &nocopyStringMsg{s: string(bytes.Repeat([]byte("z"), 32<<10))}
	// The first call seeds the hint through the exact path.
	exact := marshalFastMsg(t, msg)
	if len(exact) <= msg.BLength() {
		t.Fatalf("exact marshal wrote %d bytes, want more than payload %d", len(exact), msg.BLength())
	}
	got := marshalFastMsg(t, msg)
	if !bytes.Equal(exact, got) {
		t.Fatalf("direct path differs for linked string: exact %d bytes, direct %d bytes", len(exact), len(got))
	}
	if atomic.LoadInt64(&fastMarshalHits) == 0 {
		t.Fatalf("direct path was not used")
	}
	if n := atomic.LoadInt64(&fastMarshalFallbacks); n != 0 {
		t.Fatalf("unexpected fallbacks: %d", n)
	}
}

func TestFastMarshalDirectFallsBackOnGrowth(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	// Seed a tiny hint, then grow the inline payload far beyond the
	// reservation; the direct encode panics and must fall back to one exact
	// BLength encode without leaving a duplicate prefix.
	if _, err := marshalFastMsgErr(&sizeFastMsg{n: 16}); err != nil {
		t.Fatal(err)
	}
	big := marshalFastMsg(t, &sizeFastMsg{n: 1 << 20})
	if len(big) == 0 {
		t.Fatal("empty direct fallback output")
	}
	if atomic.LoadInt64(&fastMarshalFallbacks) == 0 {
		t.Fatalf("expected an exact-path fallback")
	}
}

func marshalFastMsgErr(msg thrift.FastCodec) ([]byte, error) {
	w := newAckWriter()
	if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
		return nil, err
	}
	return append([]byte(nil), w.Bytes()...), nil
}

// TestFastMarshalDirectRecoversAfterLarge covers the P2 regression: a
// response just over the 1 MiB estimate used to disable the fast path for the
// same type, so the next small responses always paid the BLength walk.
func TestFastMarshalDirectRecoversAfterLarge(t *testing.T) {
	for _, large := range []int{(1 << 20) - 1, 1 << 20, (1 << 20) + 1} {
		setFastMarshalMode(t, true)
		resetFastMarshalHints()
		const small = 128
		marshalFastMsg(t, &sizeFastMsg{n: small})
		marshalFastMsg(t, &sizeFastMsg{n: small})
		before := atomic.LoadInt64(&fastMarshalHits)
		marshalFastMsg(t, &sizeFastMsg{n: large})
		for i := 0; i < 8*fastMarshalBaseRecoverHits; i++ {
			got := marshalFastMsg(t, &sizeFastMsg{n: small})
			if want := thrift.Binary.MessageBeginLength("size") + small; len(got) != want {
				t.Fatalf("large=%d small response = %d bytes, want %d", large, len(got), want)
			}
		}
		hits := atomic.LoadInt64(&fastMarshalHits) - before
		if hits < 8*fastMarshalBaseRecoverHits {
			t.Fatalf("large=%d: small responses hit %d/%d times after the large response", large, hits, 8*fastMarshalBaseRecoverHits)
		}
		key := reflect.TypeOf(&sizeFastMsg{})
		if _, h, ok := fastMarshalHint(key); !ok || h > fastMarshalMinDecaySize {
			t.Fatalf("large=%d: hint = %d, want <= %d", large, h, fastMarshalMinDecaySize)
		}
	}
}

func TestFastMarshalDirectSustainedLarge(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	const n = (1 << 20) + 1
	begin := thrift.Binary.MessageBeginLength("size")
	for i := 0; i < 8; i++ {
		got := marshalFastMsg(t, &sizeFastMsg{n: n})
		if len(got) != begin+n {
			t.Fatalf("iteration %d: %d bytes, want %d", i, len(got), begin+n)
		}
		if got[begin] != 0 || got[begin+n-1] != byte((n-1)&0xff) {
			t.Fatalf("iteration %d: payload bytes were not preserved", i)
		}
	}
}

func TestFastMarshalDirectAlternatingSizes(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	const small = 128
	const large = (1 << 20) + 1
	begin := thrift.Binary.MessageBeginLength("size")
	for i := 0; i < 8; i++ {
		if got := marshalFastMsg(t, &sizeFastMsg{n: small}); len(got) != begin+small {
			t.Fatalf("iteration %d: small = %d bytes, want %d", i, len(got), begin+small)
		}
		if got := marshalFastMsg(t, &sizeFastMsg{n: large}); len(got) != begin+large {
			t.Fatalf("iteration %d: large = %d bytes, want %d", i, len(got), begin+large)
		}
	}
}

func TestFastMarshalDirectDefaultOn(t *testing.T) {
	fastMarshalDirectOnce = sync.Once{}
	fastMarshalDirectEnabled = false
	t.Setenv("KITEX_FAST_MARSHAL_DIRECT", "")
	t.Cleanup(func() {
		fastMarshalDirectOnce = sync.Once{}
		fastMarshalDirectEnabled = false
	})
	if !fastMarshalDirectOn() {
		t.Fatal("direct marshal must be enabled by default")
	}
}

func TestFastMarshalDirectRequiresVerifiedWriter(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	msg := &nocopyStringMsg{s: string(bytes.Repeat([]byte("y"), 32<<10))}
	encode := func() []byte {
		w := &unmarkedWriter{w: newAckWriter()}
		if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
			t.Fatalf("fastMarshal: %v", err)
		}
		return append([]byte(nil), w.w.Bytes()...)
	}
	first := encode()
	second := encode()
	if !bytes.Equal(first, second) {
		t.Fatalf("unmarked writer encode differs: %d vs %d bytes", len(first), len(second))
	}
	if hits := atomic.LoadInt64(&fastMarshalHits); hits != 0 {
		t.Fatalf("unmarked NocopyWrite used direct path %d times", hits)
	}
	if _, h, ok := fastMarshalHint(reflect.TypeOf(msg)); ok {
		t.Fatalf("unmarked NocopyWrite stored direct hint %d", h)
	}
}

func TestFastMarshalDirectSmallSteadyAnd8KiBDecay(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	const small = 1024
	key := reflect.TypeOf(&sizeFastMsg{})
	for i := 0; i < 64; i++ {
		marshalFastMsg(t, &sizeFastMsg{n: small})
	}
	e, hint, ok := fastMarshalHint(key)
	if !ok || hint <= 0 {
		t.Fatalf("hint missing after steady small: ok=%v hint=%d", ok, hint)
	}
	if got := atomic.LoadInt32(&e.smallStreak); got != 0 {
		t.Fatalf("steady small streak = %d, want 0", got)
	}
	const large = 16 << 10
	marshalFastMsg(t, &sizeFastMsg{n: large})
	for i := 0; i < fastMarshalBaseRecoverHits; i++ {
		marshalFastMsg(t, &sizeFastMsg{n: small})
	}
	e, hint, ok = fastMarshalHint(key)
	if !ok || hint > fastMarshalMinDecaySize {
		t.Fatalf("hint = %d after >8KiB decay, want <= %d", hint, fastMarshalMinDecaySize)
	}
	if got := atomic.LoadInt32(&e.smallStreak); got != 0 {
		t.Fatalf("decayed streak = %d, want 0", got)
	}
}

// capAckWriter models a writer backed by a pre-allocated reusable block (like
// ingressio.writeBuffer's 256 KiB block) and implements the optional
// fastMarshalDirectCapWriter extension.
type capAckWriter struct {
	*ackWriter
	blockCap    int
	extraAllocs int
}

func newCapAckWriter() *capAckWriter {
	return &capAckWriter{ackWriter: newAckWriter(), blockCap: 256 << 10}
}

func (w *capAckWriter) DirectFreeCap() int {
	if rem := w.blockCap - w.wl; rem > 0 {
		return rem
	}
	return 0
}

func (w *capAckWriter) Malloc(n int) ([]byte, error) {
	if n > 0 && w.wl+n > w.blockCap {
		w.extraAllocs++
	}
	return w.ackWriter.Malloc(n)
}

var _ fastMarshalDirectCapWriter = (*capAckWriter)(nil)

// exactFastMarshal builds the expected wire bytes without any estimate path.
func exactFastMarshal(t *testing.T, msg thrift.FastCodec) []byte {
	t.Helper()
	begin := thrift.Binary.MessageBeginLength("size")
	buf := make([]byte, begin+msg.BLength())
	off := thrift.Binary.WriteMessageBegin(buf, "size", thrift.TMessageType(remote.Reply), 7)
	if n := msg.FastWriteNocopy(buf[off:], nil); n != msg.BLength() {
		t.Fatalf("exact encode wrote %d bytes, want %d", n, msg.BLength())
	}
	return buf
}

// TestFastMarshalDirectCapWriterZeroPanicBimodal covers Layer 1: a writer that
// advertises its zero-cost free capacity serves a bimodal workload (including
// the cold first request and zero-copy linked strings) with zero retries,
// zero fallbacks and zero cross-block allocations.
func TestFastMarshalDirectCapWriterZeroPanicBimodal(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	w := newCapAckWriter()
	const (
		small = 1024
		large = 24 << 10
	)
	smallStr := string(bytes.Repeat([]byte("a"), small))
	largeStr := string(bytes.Repeat([]byte("b"), large))
	for i := 0; i < 1000; i++ {
		size := small
		if i%10 >= 7 {
			size = large
		}
		var msg thrift.FastCodec
		if i%2 == 0 {
			msg = &sizeFastMsg{n: size}
		} else if size == small {
			msg = &nocopyStringMsg{s: smallStr}
		} else {
			msg = &nocopyStringMsg{s: largeStr}
		}
		w.wl = 0
		if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
			t.Fatalf("iteration %d: fastMarshal: %v", i, err)
		}
		got := append([]byte(nil), w.Bytes()...)
		want := exactFastMarshal(t, msg)
		if !bytes.Equal(got, want) {
			t.Fatalf("iteration %d: output differs: got %d bytes, want %d bytes", i, len(got), len(want))
		}
	}
	if n := atomic.LoadInt64(&fastMarshalRetries); n != 0 {
		t.Fatalf("retries = %d, want 0", n)
	}
	if n := atomic.LoadInt64(&fastMarshalFallbacks); n != 0 {
		t.Fatalf("fallbacks = %d, want 0", n)
	}
	if w.extraAllocs != 0 {
		t.Fatalf("extraAllocs = %d, want 0", w.extraAllocs)
	}
	for _, msg := range []thrift.FastCodec{&sizeFastMsg{}, &nocopyStringMsg{}} {
		e, hint, ok := fastMarshalHint(reflect.TypeOf(msg))
		if !ok || hint <= 0 {
			t.Fatalf("%T hint missing after bimodal run: ok=%v hint=%d", msg, ok, hint)
		}
		if got := atomic.LoadInt32(&e.smallStreak); got != 0 {
			t.Fatalf("%T smallStreak = %d, want 0", msg, got)
		}
	}
}

// TestFastMarshalDirectCapWriterLargeDecaysToFreeCap covers the handoff
// between Layer 1 and Layer 2: after an oversized response crosses the block,
// an adaptive streak halves the hint back to the writer's free capacity and
// stops there instead of decaying all the way to the observed 1 KiB payload.
func TestFastMarshalDirectCapWriterLargeDecaysToFreeCap(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	w := newCapAckWriter()
	const (
		blockCap = 256 << 10
		small    = 1024
	)
	encode := func(msg thrift.FastCodec) []byte {
		w.wl = 0
		if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
			t.Fatalf("fastMarshal: %v", err)
		}
		got := append([]byte(nil), w.Bytes()...)
		if want := exactFastMarshal(t, msg); !bytes.Equal(got, want) {
			t.Fatalf("output differs: got %d bytes, want %d bytes", len(got), len(want))
		}
		return got
	}
	encode(&sizeFastMsg{n: 400 << 10})
	for i := 0; i < fastMarshalBaseRecoverHits; i++ {
		encode(&sizeFastMsg{n: small})
	}
	key := reflect.TypeOf(&sizeFastMsg{})
	_, hint, ok := fastMarshalHint(key)
	if !ok {
		t.Fatalf("hint missing")
	}
	if hint > blockCap {
		t.Fatalf("hint = %d after decay, want <= %d", hint, blockCap)
	}
	if hint < blockCap-128 {
		t.Fatalf("hint = %d decayed below free cap, want >= %d", hint, blockCap-128)
	}
	allocsBefore := w.extraAllocs
	retries := atomic.LoadInt64(&fastMarshalRetries)
	encode(&sizeFastMsg{n: 40 << 10})
	encode(&sizeFastMsg{n: small})
	if got := atomic.LoadInt64(&fastMarshalRetries); got != retries {
		t.Fatalf("40 KiB response retried: %d -> %d", retries, got)
	}
	if w.extraAllocs != allocsBefore {
		t.Fatalf("post-decay extraAllocs = %d -> %d, want no cross-block spill", allocsBefore, w.extraAllocs)
	}
}

// TestFastMarshalDirectCapWriterNearBlockNoSpill verifies that a payload near
// freePayload (where payload + slack > freePayload) stays within the pre-allocated
// block and does not spill subsequent responses into extra allocations.
func TestFastMarshalDirectCapWriterNearBlockNoSpill(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	w := newCapAckWriter()
	const (
		nearBlock = 254 << 10
		small     = 1024
		mid       = 100 << 10
	)
	encode := func(msg thrift.FastCodec) {
		w.wl = 0
		if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
			t.Fatalf("fastMarshal: %v", err)
		}
		got := append([]byte(nil), w.Bytes()...)
		if want := exactFastMarshal(t, msg); !bytes.Equal(got, want) {
			t.Fatalf("output differs for payload %d: got %d bytes, want %d bytes", msg.BLength(), len(got), len(want))
		}
	}
	encode(&sizeFastMsg{n: nearBlock})
	encode(&sizeFastMsg{n: small})
	encode(&sizeFastMsg{n: mid})
	if w.extraAllocs != 0 {
		t.Fatalf("extraAllocs = %d, want 0", w.extraAllocs)
	}
	if n := atomic.LoadInt64(&fastMarshalRetries); n != 0 {
		t.Fatalf("retries = %d, want 0", n)
	}
	if n := atomic.LoadInt64(&fastMarshalFallbacks); n != 0 {
		t.Fatalf("fallbacks = %d, want 0", n)
	}
}

// TestFastMarshalDirectConcurrentDecay verifies that concurrent goroutines
// hitting small responses still deterministically trigger hint decay without
// skipping the threshold on counter races.
func TestFastMarshalDirectConcurrentDecay(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	const (
		large = 64 << 10
		small = 1024
	)
	w0 := newAckWriter()
	if err := fastMarshal(w0, "size", remote.Reply, 7, &sizeFastMsg{n: large}, true); err != nil {
		t.Fatal(err)
	}
	const goroutines = 16
	iters := 4 * fastMarshalBaseRecoverHits
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			w := newAckWriter()
			msg := &sizeFastMsg{n: small}
			for i := 0; i < iters; i++ {
				w.wl = 0
				if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
					t.Errorf("fastMarshal: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	key := reflect.TypeOf(&sizeFastMsg{})
	_, hint, ok := fastMarshalHint(key)
	if !ok || hint > fastMarshalMinDecaySize {
		t.Fatalf("hint after concurrent small hits = %d (ok=%v), want <= %d", hint, ok, fastMarshalMinDecaySize)
	}
}

// TestFastMarshalDirectBimodalRetryBackoff covers Layer 2 on writers without
// free capacity: a bounds-panic retry after a decay backs off recoverHits so a
// bimodal workload converges to near-zero retries without manual tuning.
func TestFastMarshalDirectBimodalRetryBackoff(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	w := newAckWriter()
	const (
		small = 1024
		large = 24 << 10
	)
	encode := func(msg thrift.FastCodec) {
		w.wl = 0
		if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
			t.Fatalf("fastMarshal: %v", err)
		}
		got := append([]byte(nil), w.Bytes()...)
		if want := exactFastMarshal(t, msg); !bytes.Equal(got, want) {
			t.Fatalf("output differs for payload %d: got %d bytes, want %d bytes", msg.BLength(), len(got), len(want))
		}
	}
	for round := 0; round < 20; round++ {
		for i := 0; i < 40; i++ {
			encode(&sizeFastMsg{n: small})
		}
		encode(&sizeFastMsg{n: large})
	}
	key := reflect.TypeOf(&sizeFastMsg{})
	e, _, ok := fastMarshalHint(key)
	if !ok {
		t.Fatalf("hint missing")
	}
	if got := atomic.LoadInt32(&e.recoverHits); got <= fastMarshalBaseRecoverHits {
		t.Fatalf("recoverHits = %d, want > %d", got, fastMarshalBaseRecoverHits)
	}
	if got := atomic.LoadInt64(&fastMarshalRetries); got > 3 {
		t.Fatalf("retries = %d, want <= 3", got)
	}
}

// TestFastMarshalDirectCapWriterOversizeAnd2MiBNoThrash verifies that:
// (a) >fastMarshalMaxEstimate (2 MiB) retries never falsely double recoverHits, and
// (b) on a 256 KiB cap writer, spilling hints (500 KiB / 1 MiB) decay back inside
// the primary block in <= 16 small hits (ahead of ingressio's writeSmallStreak).
func TestFastMarshalDirectCapWriterOversizeAnd2MiBNoThrash(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	w := newCapAckWriter()
	const (
		blockCap = 256 << 10
		small    = 1024
	)
	encode := func(msg thrift.FastCodec) {
		w.wl = 0
		if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
			t.Fatalf("fastMarshal: %v", err)
		}
		got := append([]byte(nil), w.Bytes()...)
		if want := exactFastMarshal(t, msg); !bytes.Equal(got, want) {
			t.Fatalf("output differs for payload %d: got %d bytes, want %d bytes", msg.BLength(), len(got), len(want))
		}
	}
	key := reflect.TypeOf(&sizeFastMsg{})
	// Repeat 2 MiB + small responses; recoverHits must stay at base (32).
	for round := 0; round < 6; round++ {
		encode(&sizeFastMsg{n: 2 << 20})
		for i := 0; i < 16; i++ {
			encode(&sizeFastMsg{n: small})
		}
	}
	e, hint, ok := fastMarshalHint(key)
	if !ok {
		t.Fatal("hint missing")
	}
	if got := atomic.LoadInt32(&e.recoverHits); got != fastMarshalBaseRecoverHits {
		t.Fatalf("2 MiB retries doubled recoverHits: got %d, want %d", got, fastMarshalBaseRecoverHits)
	}
	if hint > blockCap {
		t.Fatalf("hint after 16 small hits = %d, want <= %d", hint, blockCap)
	}
	allocsBefore := w.extraAllocs
	encode(&sizeFastMsg{n: small})
	if w.extraAllocs != allocsBefore {
		t.Fatalf("post-decay extraAllocs = %d -> %d, want 0", allocsBefore, w.extraAllocs)
	}
	// Fresh 500 KiB spill decays back within 16 small hits even if recoverHits is maxed.
	atomic.StoreInt32(&e.recoverHits, fastMarshalMaxRecoverHits)
	encode(&sizeFastMsg{n: 500 << 10})
	for i := 0; i < 16; i++ {
		encode(&sizeFastMsg{n: small})
	}
	_, hint, ok = fastMarshalHint(key)
	if !ok || hint > blockCap {
		t.Fatalf("500 KiB spill did not decay within 16 hits: hint=%d ok=%v", hint, ok)
	}
}

func TestFastMarshalDirectDecayDoesNotClobberConcurrentGrow(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	e := newFastMarshalEntry(reflect.TypeOf(&sizeFastMsg{}))
	atomic.StoreInt64(&e.value, 512<<10)
	atomic.StoreInt32(&e.smallStreak, fastMarshalBaseRecoverHits-1)
	// Simulate a concurrent grow raising e.value from stale hint (512 KiB) to 900 KiB.
	atomic.StoreInt64(&e.value, 900<<10)
	noteFastMarshalHit(e, 512<<10, 512<<10, 1024, 0)
	if got := atomic.LoadInt64(&e.value); got != 900<<10 {
		t.Fatalf("stale decay clobbered concurrent grow: got %d, want %d", got, 900<<10)
	}
}

type fastMarshalTestWriter interface {
	Malloc(n int) ([]byte, error)
	WriteBinary(bs []byte) (int, error)
	WrittenLen() int
	Flush() error
}

func BenchmarkFastMarshalDirectBimodal(b *testing.B) {
	const (
		small = 1024
		large = 24 << 10
	)
	benches := []struct {
		name   string
		writer func() fastMarshalTestWriter
		reset  func(w fastMarshalTestWriter)
	}{
		{
			name:   "CapWriter_256K",
			writer: func() fastMarshalTestWriter { return newCapAckWriter() },
			reset:  func(w fastMarshalTestWriter) { w.(*capAckWriter).wl = 0 },
		},
		{
			name:   "NoCapWriter",
			writer: func() fastMarshalTestWriter { return newAckWriter() },
			reset:  func(w fastMarshalTestWriter) { w.(*ackWriter).wl = 0 },
		},
	}
	smallMsg := &sizeFastMsg{n: small}
	largeMsg := &sizeFastMsg{n: large}
	for _, bc := range benches {
		b.Run(bc.name, func(b *testing.B) {
			fastMarshalDirectOnce = sync.Once{}
			fastMarshalDirectEnabled = false
			b.Setenv("KITEX_FAST_MARSHAL_DIRECT", "1")
			resetFastMarshalHints()
			w := bc.writer()
			before := atomic.LoadInt64(&fastMarshalRetries)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				bc.reset(w)
				msg := smallMsg
				if i&7 == 7 {
					msg = largeMsg
				}
				if err := fastMarshal(w, "size", remote.Reply, 7, msg, true); err != nil {
					b.Fatal(err)
				}
			}
			retries := atomic.LoadInt64(&fastMarshalRetries) - before
			b.ReportMetric(float64(retries)/float64(b.N), "retries/op")
		})
	}
}
