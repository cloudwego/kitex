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
		for i := 0; i < 32; i++ {
			got := marshalFastMsg(t, &sizeFastMsg{n: small})
			if want := thrift.Binary.MessageBeginLength("size") + small; len(got) != want {
				t.Fatalf("large=%d small response = %d bytes, want %d", large, len(got), want)
			}
		}
		hits := atomic.LoadInt64(&fastMarshalHits) - before
		if hits < 32 {
			t.Fatalf("large=%d: small responses hit %d/32 times after the large response", large, hits)
		}
		key := reflect.TypeOf(&sizeFastMsg{})
		if _, h, ok := fastMarshalHint(key); !ok || h > 4*small {
			t.Fatalf("large=%d: hint = %d, want <= %d", large, h, 4*small)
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
	for i := 0; i < fastMarshalRecoverHits; i++ {
		marshalFastMsg(t, &sizeFastMsg{n: small})
	}
	e, hint, ok = fastMarshalHint(key)
	if !ok || hint > 4*small {
		t.Fatalf("hint = %d after >8KiB decay, want <= %d", hint, 4*small)
	}
	if got := atomic.LoadInt32(&e.smallStreak); got != 0 {
		t.Fatalf("decayed streak = %d, want 0", got)
	}
}
