package thrift

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

func testSizeClass(minSize int) int {
	switch {
	case minSize <= 16<<10:
		return 16 << 10
	case minSize <= 64<<10:
		return 64 << 10
	case minSize <= 256<<10:
		return 256 << 10
	default:
		return minSize
	}
}

type hintAckWriter struct {
	remote.ByteBuffer
	buf           []byte
	wl            int
	exactSize     int
	estimatedSize int
	prepSize      int
	hasPrep       bool
	prepFastEntry any
	prepFastHint  int
	setFastCalls  int
	takeFastCalls int
	firstCap      int
	extraAllocs   int
	gotExact      bool
	gotEstimated  bool
	lastExact     int
	lastEstimated int
}

var _ codec.FastDirectWriteBuffer = (*hintAckWriter)(nil)

func (w *hintAckWriter) reset() {
	w.buf = nil
	w.wl = 0
	w.exactSize = 0
	w.estimatedSize = 0
	w.prepSize = 0
	w.hasPrep = false
	w.prepFastEntry = nil
	w.prepFastHint = 0
	w.setFastCalls = 0
	w.takeFastCalls = 0
	w.firstCap = 0
	w.extraAllocs = 0
	w.gotExact = false
	w.gotEstimated = false
	w.lastExact = 0
	w.lastEstimated = 0
}

func (w *hintAckWriter) resetReuse() {
	w.wl = 0
	w.exactSize = 0
	w.estimatedSize = 0
	w.prepSize = 0
	w.hasPrep = false
	w.prepFastEntry = nil
	w.prepFastHint = 0
	w.setFastCalls = 0
	w.takeFastCalls = 0
	w.extraAllocs = 0
	w.gotExact = false
	w.gotEstimated = false
	w.lastExact = 0
	w.lastEstimated = 0
}

func (w *hintAckWriter) Malloc(n int) ([]byte, error) {
	if w.firstCap == 0 {
		need := n
		planned := w.exactSize
		if planned <= 0 {
			planned = w.estimatedSize
		}
		if planned > 0 {
			need += planned
		}
		w.exactSize = 0
		w.estimatedSize = 0
		w.firstCap = testSizeClass(need)
		if cap(w.buf) >= w.firstCap {
			w.buf = w.buf[:w.firstCap]
		} else {
			w.buf = make([]byte, w.firstCap)
		}
	} else if w.wl+n > w.firstCap {
		w.extraAllocs++
		grow := make([]byte, w.wl+n)
		copy(grow, w.buf[:w.wl])
		w.buf = grow
		w.firstCap = len(grow)
	}
	p := w.buf[w.wl : w.wl+n]
	w.wl += n
	return p, nil
}

func (w *hintAckWriter) SetExactWriteSize(n int) {
	w.gotExact = true
	w.lastExact = n
	if n > 0 {
		w.exactSize = n
	} else {
		w.exactSize = 0
	}
	w.estimatedSize = 0
}

func (w *hintAckWriter) SetEstimatedWriteSize(n int) {
	w.gotEstimated = true
	w.lastEstimated = n
	if n > 0 {
		w.estimatedSize = n
	} else {
		w.estimatedSize = 0
	}
	w.exactSize = 0
}

func (w *hintAckWriter) SetPreparedPayloadSize(n int) {
	if n >= 0 {
		w.prepSize = n
		w.hasPrep = true
		return
	}
	w.prepSize = 0
	w.hasPrep = false
	w.prepFastEntry = nil
	w.prepFastHint = 0
}

func (w *hintAckWriter) SetPreparedFastMarshal(entry any, hint int) {
	w.setFastCalls++
	w.prepFastEntry = entry
	w.prepFastHint = hint
}

func (w *hintAckWriter) TakePreparedFastMarshal() (any, int, bool) {
	if w.prepFastEntry == nil {
		return nil, 0, false
	}
	w.takeFastCalls++
	e, h := w.prepFastEntry, w.prepFastHint
	w.prepFastEntry = nil
	w.prepFastHint = 0
	return e, h, true
}

func (w *hintAckWriter) TakePreparedPayloadSize() (int, bool) {
	if !w.hasPrep {
		return 0, false
	}
	n := w.prepSize
	w.prepSize = 0
	w.hasPrep = false
	return n, true
}

func (w *hintAckWriter) FastMarshalDirectSafe() {}

func (w *hintAckWriter) DirectBaselineCap() int {
	if rem := (16 << 10) - w.wl; rem > 0 {
		return rem
	}
	return 0
}

func (w *hintAckWriter) DirectFreeCap() int {
	if w.firstCap > 0 {
		if rem := w.firstCap - w.wl; rem > 0 {
			return rem
		}
		return 0
	}
	if w.exactSize > 0 {
		return testSizeClass(w.exactSize)
	}
	if w.estimatedSize > 0 {
		return testSizeClass(w.estimatedSize)
	}
	return 16 << 10
}

func (w *hintAckWriter) MallocAck(n int) error {
	w.wl = n
	return nil
}

func (w *hintAckWriter) WrittenLen() int { return w.wl }

func (w *hintAckWriter) WriteDirect(p []byte, remainCap int) error {
	// Match writeBuffer.WriteDirect: do not subtract remainCap from WrittenLen.
	// MallocAck trims the unused reservation tail afterwards.
	w.wl += len(p)
	return nil
}

func (w *hintAckWriter) WriteBinary(p []byte) (int, error) {
	dst, err := w.Malloc(len(p))
	if err != nil {
		return 0, err
	}
	return copy(dst, p), nil
}

type directStringFastMsg struct {
	s string
}

func (m *directStringFastMsg) BLength() int {
	return 3 + 4 + len(m.s) + 1
}

func (m *directStringFastMsg) FastWriteNocopy(buf []byte, w thrift.NocopyWriter) int {
	off := thrift.Binary.WriteFieldBegin(buf, thrift.STRING, 1)
	off += thrift.Binary.WriteStringNocopy(buf[off:], w, m.s)
	off += thrift.Binary.WriteFieldStop(buf[off:])
	return off
}

func (m *directStringFastMsg) FastRead([]byte) (int, error) { return 0, nil }

type countingFastMsg struct {
	n       int
	blCalls int
}

func (m *countingFastMsg) BLength() int {
	m.blCalls++
	return m.n
}

func (m *countingFastMsg) FastWriteNocopy(buf []byte, _ thrift.NocopyWriter) int {
	for i := 0; i < m.n; i++ {
		buf[i] = byte(i)
	}
	return m.n
}

func (m *countingFastMsg) FastRead([]byte) (int, error) { return 0, nil }

type frugalHintStruct struct {
	Body string `frugal:"1,default,string"`
}

func makeHintTestMessage(data interface{}, pc remote.PayloadCodec, tp transport.Protocol) remote.Message {
	cfg := rpcinfo.NewRPCConfig()
	mcfg := rpcinfo.AsMutableRPCConfig(cfg)
	_ = mcfg.SetTransportProtocol(tp)
	mcfg.SetPayloadCodec(serviceinfo.Thrift)
	ri := rpcinfo.NewRPCInfo(nil, nil, rpcinfo.NewInvocation("TestSvc", "Echo"), cfg, rpcinfo.NewRPCStats())
	msg := remote.NewMessage(data, ri, remote.Reply, remote.Server)
	msg.SetPayloadCodec(pc)
	remote.MarkProxylessMessage(msg)
	return msg
}

func TestEncodeMetaAndPayloadWriteSizePlan(t *testing.T) {
	dc := codec.NewDefaultCodec().(interface {
		EncodeMetaAndPayload(context.Context, remote.Message, remote.ByteBuffer, remote.MetaEncoder) error
	})
	me := dc.(remote.MetaEncoder)
	ctx := context.Background()

	t.Run("fastcodec_direct_inline_80k_estimated_and_decays_to_16k", func(t *testing.T) {
		setFastMarshalMode(t, true)
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		msg80 := makeHintTestMessage(&sizeFastMsg{n: 80 << 10}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		// First encode populates fastMarshalTable.
		if err := dc.EncodeMetaAndPayload(ctx, msg80, w, me); err != nil {
			t.Fatalf("first encode: %v", err)
		}
		// Second encode must route through estimated channel, pass the planned
		// fastMarshal entry on the stack (zero buffer stash calls), and borrow
		// one 256 KiB block.
		w.reset()
		if err := dc.EncodeMetaAndPayload(ctx, msg80, w, me); err != nil {
			t.Fatalf("second encode: %v", err)
		}
		if w.setFastCalls != 0 || w.takeFastCalls != 0 || w.prepFastEntry != nil {
			t.Fatalf("prepared fastMarshal buffer stash unexpectedly used calls=(set:%d take:%d) leaked=%v, want (0,0,false)",
				w.setFastCalls, w.takeFastCalls, w.prepFastEntry != nil)
		}
		if !w.gotEstimated || w.gotExact {
			t.Fatalf("channel flags gotEstimated=%v gotExact=%v, want true/false", w.gotEstimated, w.gotExact)
		}
		if w.lastEstimated < 80<<10 {
			t.Fatalf("lastEstimated = %d, want >= %d", w.lastEstimated, 80<<10)
		}
		if w.firstCap != 256<<10 {
			t.Fatalf("firstCap = %d, want %d", w.firstCap, 256<<10)
		}
		if w.extraAllocs != 0 {
			t.Fatalf("extraAllocs = %d, want 0 (single contiguous block)", w.extraAllocs)
		}
		// Following small responses must decay through 64 KiB back to 16 KiB;
		// the 96th hit lowers the hint to 10 KiB and the 97th observes 16 KiB.
		msg1 := makeHintTestMessage(&sizeFastMsg{n: 1024}, pc, transport.TTHeaderFramed)
		for i := 0; i < 3*fastMarshalBaseRecoverHits+1; i++ {
			w.reset()
			if err := dc.EncodeMetaAndPayload(ctx, msg1, w, me); err != nil {
				t.Fatalf("small encode %d: %v", i, err)
			}
		}
		if w.firstCap != 16<<10 {
			t.Fatalf("post-decay firstCap = %d, want %d", w.firstCap, 16<<10)
		}
		if w.extraAllocs != 0 {
			t.Fatalf("post-decay extraAllocs = %d, want 0", w.extraAllocs)
		}
	})

	t.Run("fastcodec_direct_16k_string_keeps_16k_class", func(t *testing.T) {
		setFastMarshalMode(t, true)
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		msg := makeHintTestMessage(&directStringFastMsg{s: strings.Repeat("a", 16<<10)}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("first encode: %v", err)
		}
		w.reset()
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("second encode: %v", err)
		}
		if !w.gotEstimated || w.gotExact {
			t.Fatalf("channel flags gotEstimated=%v gotExact=%v, want true/false", w.gotEstimated, w.gotExact)
		}
		if w.lastEstimated >= 1024 {
			t.Fatalf("WriteDirect 16 KiB string inflated estimate to %d, want < 1024", w.lastEstimated)
		}
		if w.firstCap != 16<<10 {
			t.Fatalf("firstCap = %d, want %d", w.firstCap, 16<<10)
		}
	})

	t.Run("frugal_80k_exact_on_first_encode_and_isolated_from_estimate_table", func(t *testing.T) {
		setFastMarshalMode(t, true)
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FrugalWrite | FrugalRead)
		msg80 := makeHintTestMessage(&frugalHintStruct{Body: strings.Repeat("b", 80<<10)}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		if err := dc.EncodeMetaAndPayload(ctx, msg80, w, me); err != nil {
			t.Fatalf("first encode: %v", err)
		}
		if !w.gotExact || w.gotEstimated {
			t.Fatalf("frugal channel flags gotExact=%v gotEstimated=%v, want true/false", w.gotExact, w.gotEstimated)
		}
		if w.firstCap != 256<<10 {
			t.Fatalf("frugal firstCap = %d, want %d", w.firstCap, 256<<10)
		}
		if w.extraAllocs != 0 {
			t.Fatalf("frugal extraAllocs = %d, want 0", w.extraAllocs)
		}
		key := reflect.TypeOf(&frugalHintStruct{})
		if _, h, ok := fastMarshalHint(key); ok {
			t.Fatalf("frugal polluted fastMarshalTable: hint=%d", h)
		}
		// Pre-seeding fastMarshalTable must not affect Frugal exact sizing.
		storeFastMarshalHint(key, 200<<10)
		msg1 := makeHintTestMessage(&frugalHintStruct{Body: strings.Repeat("b", 1024)}, pc, transport.TTHeaderFramed)
		w.reset()
		if err := dc.EncodeMetaAndPayload(ctx, msg1, w, me); err != nil {
			t.Fatalf("small frugal encode: %v", err)
		}
		if !w.gotExact || w.gotEstimated {
			t.Fatalf("small frugal flags gotExact=%v gotEstimated=%v, want true/false", w.gotExact, w.gotEstimated)
		}
		if w.firstCap != 16<<10 {
			t.Fatalf("small frugal firstCap = %d, want %d (must ignore estimate table)", w.firstCap, 16<<10)
		}
		if w.extraAllocs != 0 {
			t.Fatalf("small frugal extraAllocs = %d, want 0", w.extraAllocs)
		}
	})

	t.Run("fastcodec_exact_mode_single_blength_and_isolated_from_estimate_table", func(t *testing.T) {
		setFastMarshalMode(t, false)
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		m80 := &countingFastMsg{n: 80 << 10}
		msg80 := makeHintTestMessage(m80, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		if err := dc.EncodeMetaAndPayload(ctx, msg80, w, me); err != nil {
			t.Fatalf("exact 80 KiB encode: %v", err)
		}
		if !w.gotExact || w.gotEstimated {
			t.Fatalf("exact mode flags gotExact=%v gotEstimated=%v, want true/false", w.gotExact, w.gotEstimated)
		}
		if w.firstCap != 256<<10 {
			t.Fatalf("exact mode firstCap = %d, want %d", w.firstCap, 256<<10)
		}
		if w.extraAllocs != 0 {
			t.Fatalf("exact mode extraAllocs = %d, want 0", w.extraAllocs)
		}
		if m80.blCalls != 1 {
			t.Fatalf("m80.blCalls = %d, want 1", m80.blCalls)
		}
		key := reflect.TypeOf(&countingFastMsg{})
		if _, h, ok := fastMarshalHint(key); ok {
			t.Fatalf("exact mode polluted fastMarshalTable: hint=%d", h)
		}
		// Pre-seeding fastMarshalTable must not affect exact FastCodec sizing.
		storeFastMarshalHint(key, 200<<10)
		m1 := &countingFastMsg{n: 1024}
		msg1 := makeHintTestMessage(m1, pc, transport.TTHeaderFramed)
		w.reset()
		if err := dc.EncodeMetaAndPayload(ctx, msg1, w, me); err != nil {
			t.Fatalf("exact 1 KiB encode: %v", err)
		}
		if !w.gotExact || w.gotEstimated {
			t.Fatalf("exact 1 KiB flags gotExact=%v gotEstimated=%v, want true/false", w.gotExact, w.gotEstimated)
		}
		if w.firstCap != 16<<10 {
			t.Fatalf("exact 1 KiB firstCap = %d, want %d (must ignore estimate table)", w.firstCap, 16<<10)
		}
		if w.extraAllocs != 0 {
			t.Fatalf("exact 1 KiB extraAllocs = %d, want 0", w.extraAllocs)
		}
		if m1.blCalls != 1 {
			t.Fatalf("m1.blCalls = %d, want 1", m1.blCalls)
		}
	})

	t.Run("exact_mode_meta_encoder_error_clears_prepared_size", func(t *testing.T) {
		setFastMarshalMode(t, false)
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		msg := makeHintTestMessage(&countingFastMsg{n: 80 << 10}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		wantErr := errors.New("boom before marshal")
		err := dc.EncodeMetaAndPayload(ctx, msg, w, failMetaEncoder{err: wantErr})
		if !errors.Is(err, wantErr) {
			t.Fatalf("EncodeMetaAndPayload err = %v, want %v", err, wantErr)
		}
		if n, ok := w.TakePreparedPayloadSize(); ok {
			t.Fatalf("preparedPayloadSize leaked after MetaEncoder error: %d", n)
		}
	})

	t.Run("direct_mode_meta_encoder_error_clears_prepared_fast_marshal", func(t *testing.T) {
		setFastMarshalMode(t, true)
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		msg := makeHintTestMessage(&sizeFastMsg{n: 80 << 10}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("warmup encode: %v", err)
		}
		w.reset()
		wantErr := errors.New("boom direct")
		err := dc.EncodeMetaAndPayload(ctx, msg, w, failMetaEncoder{err: wantErr})
		if !errors.Is(err, wantErr) {
			t.Fatalf("EncodeMetaAndPayload err = %v, want %v", err, wantErr)
		}
		if w.setFastCalls != 0 {
			t.Fatalf("setFastCalls = %d, want 0", w.setFastCalls)
		}
		if e, h, ok := w.TakePreparedFastMarshal(); ok {
			t.Fatalf("preparedFastMarshal leaked after MetaEncoder error: (%v, %d)", e, h)
		}
	})

	t.Run("direct_mode_encode_meta_and_payload_zero_alloc", func(t *testing.T) {
		setFastMarshalMode(t, true)
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		msg := makeHintTestMessage(&sizeFastMsg{n: 1024}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		// Pre-allocate buffer once and warm up fastMarshalTable.
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("warmup encode: %v", err)
		}
		allocs := testing.AllocsPerRun(100, func() {
			w.resetReuse()
			if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
				t.Fatalf("encode: %v", err)
			}
		})
		if allocs != 0 {
			t.Fatalf("EncodeMetaAndPayload direct allocs = %v, want 0", allocs)
		}
		rc := dc.(remote.Codec)
		allocsEncode := testing.AllocsPerRun(100, func() {
			w.resetReuse()
			if err := rc.Encode(ctx, msg, w); err != nil {
				t.Fatalf("Encode: %v", err)
			}
		})
		if allocsEncode != 0 {
			t.Fatalf("Encode direct allocs = %v, want 0", allocsEncode)
		}
	})
}

func TestFastMarshalTypeKeyAndCOWTable(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()

	type s1 struct{ sizeFastMsg }
	type s2 struct{ sizeFastMsg }
	type s3 struct{ sizeFastMsg }
	type s4 struct{ sizeFastMsg }
	type s5 struct{ sizeFastMsg }
	type s6 struct{ sizeFastMsg }
	type s7 struct{ sizeFastMsg }
	type s8 struct{ sizeFastMsg }
	type s9 struct{ sizeFastMsg }
	type s10 struct{ sizeFastMsg }
	type s11 struct{ sizeFastMsg }
	type s12 struct{ sizeFastMsg }
	type s13 struct{ sizeFastMsg }
	type s14 struct{ sizeFastMsg }
	type s15 struct{ sizeFastMsg }
	type s16 struct{ sizeFastMsg }
	type s17 struct{ sizeFastMsg }
	type s18 struct{ sizeFastMsg }

	if typeKeyOf(nil) != 0 || reflectTypeKey(nil) != 0 {
		t.Fatal("nil key mismatch")
	}

	samples := []thrift.FastCodec{
		&sizeFastMsg{n: 100}, &s1{}, &s2{}, &s3{}, &s4{}, &s5{}, &s6{},
		&s7{}, &s8{}, &s9{}, &s10{}, &s11{}, &s12{}, &s13{}, &s14{},
		&s15{}, &s16{}, &s17{}, &s18{},
	}
	for i, s := range samples {
		var asAny any = s
		if got, want := typeKeyOf(asAny), reflectTypeKey(reflect.TypeOf(asAny)); got == 0 || got != want {
			t.Fatalf("sample %d: typeKeyOf(any)=%#x != reflectTypeKey=%#x", i, got, want)
		}
		if got, want := typeKeyOf(s), typeKeyOf(asAny); got != want {
			t.Fatalf("sample %d: typeKeyOf(iface)=%#x != typeKeyOf(any)=%#x", i, got, want)
		}
		wantHint := 100 + i*10
		storeFastMarshalHintByKey(typeKeyOf(s), s, wantHint)
	}
	for i, s := range samples {
		wantHint := 100 + i*10
		e1, h1, ok1 := fastMarshalHintByKey(typeKeyOf(s))
		e2, h2, ok2 := fastMarshalHint(reflect.TypeOf(s))
		if !ok1 || !ok2 || e1 != e2 || h1 != wantHint || h2 != wantHint {
			t.Fatalf("lookup mismatch %d: byKey=(%p,%d,%v) byRT=(%p,%d,%v) want=%d",
				i, e1, h1, ok1, e2, h2, ok2, wantHint)
		}
	}
	snap := fastMarshalTable.Load()
	if snap == nil || snap.count != len(samples) || len(snap.slots) < 2*snap.count {
		t.Fatalf("unexpected COW snapshot: %+v", snap)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				s := samples[(id+i)%len(samples)]
				e, h, ok := fastMarshalHintByKey(typeKeyOf(s))
				if !ok || e == nil || h <= 0 {
					t.Errorf("concurrent lookup failed for %T", s)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func BenchmarkEncodeMetaAndPayloadFastDirect(b *testing.B) {
	fastMarshalDirectOnce = sync.Once{}
	fastMarshalDirectEnabled = false
	b.Setenv("KITEX_FAST_MARSHAL_DIRECT", "1")
	resetFastMarshalHints()

	dc := codec.NewDefaultCodec().(interface {
		remote.Codec
		EncodeMetaAndPayload(context.Context, remote.Message, remote.ByteBuffer, remote.MetaEncoder) error
	})
	me := dc.(remote.MetaEncoder)
	pc := NewThriftCodecWithConfig(FastWrite | FastRead)
	msg := makeHintTestMessage(&sizeFastMsg{n: 1024}, pc, transport.TTHeaderFramed)
	ctx := context.Background()

	b.Run("EncodeMetaAndPayload", func(b *testing.B) {
		w := &hintAckWriter{}
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w.resetReuse()
			if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Encode", func(b *testing.B) {
		w := &hintAckWriter{}
		if err := dc.Encode(ctx, msg, w); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			w.resetReuse()
			if err := dc.Encode(ctx, msg, w); err != nil {
				b.Fatal(err)
			}
		}
	})
}

type failMetaEncoder struct {
	remote.MetaEncoder
	err error
}

func (f failMetaEncoder) EncodePayload(context.Context, remote.Message, remote.ByteBuffer) error {
	return f.err
}
