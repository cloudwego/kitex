package remote

import (
	"context"
	"encoding/binary"
	"fmt"
	"reflect"
	"testing"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

func buildMetaWire(t *testing.T, strs map[string]string) []byte {
	t.Helper()
	var wire []byte
	out := bufiox.NewBytesWriter(&wire)
	field, err := ttheader.Encode(context.Background(), ttheader.EncodeParam{
		ProtocolID: ttheader.ProtocolIDThriftBinary,
		StrInfo:    strs,
	}, out)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err = out.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	binary.BigEndian.PutUint32(field, uint32(len(wire)-4))
	return wire
}

func decodeMetaWire(t *testing.T, strs map[string]string) (*transInfo, HeaderAccess) {
	t.Helper()
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	r := testBlockReader{bufiox.NewBytesReader(buildMetaWire(t, strs))}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r.Release(nil)
	return ti, h
}

func TestMetaKeyCategoryBytes(t *testing.T) {
	cases := []struct {
		key      string
		category uint8
		prefix   int
		ok       bool
	}{
		{metainfo.PrefixPersistent + "k", metainfo.CategoryPersistent, 12, true},
		{metainfo.PrefixTransient + "k", metainfo.CategoryTransient, 12, true},
		{metainfo.PrefixTransientUpstream + "k", metainfo.CategoryStale, 21, true},
		{"RPC_OTHER_k", 0, 0, false},
		{"rpc_persist_k", 0, 0, false},
		{"RPC_PERSIS", 0, 0, false},
		{"", 0, 0, false},
	}
	for _, tc := range cases {
		category, prefix, ok := metaKeyCategoryBytes([]byte(tc.key))
		if ok != tc.ok || category != tc.category || prefix != tc.prefix {
			t.Fatalf("metaKeyCategoryBytes(%q) = (%d,%d,%v), want (%d,%d,%v)",
				tc.key, category, prefix, ok, tc.category, tc.prefix, tc.ok)
		}
	}
}

func TestReadServerMetaInfoMatchesEntryPath(t *testing.T) {
	oldDiag := wireHeaderDiagEnabled
	wireHeaderDiagEnabled = true
	defer func() { wireHeaderDiagEnabled = oldDiag }()

	strs := map[string]string{
		"K_plain":                              "not-metainfo",
		metainfo.PrefixPersistent + "p":        "pv",
		metainfo.PrefixTransient + "t":         "tv",
		metainfo.PrefixTransientUpstream + "s": "sv",
	}
	_, h := decodeMetaWire(t, strs)
	entries := h.AppendMetaEntries(nil)
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	gotCtx, ok := h.ReadServerMetaInfo(context.Background())
	if !ok {
		t.Fatal("ReadServerMetaInfo reported no entries")
	}
	wantCtx := metainfo.SetServerMetaInfoFromEntries(context.Background(), entries)
	if !reflect.DeepEqual(metainfo.GetAllValues(gotCtx), metainfo.GetAllValues(wantCtx)) {
		t.Fatalf("all values = %v, want %v", metainfo.GetAllValues(gotCtx), metainfo.GetAllValues(wantCtx))
	}
	if !reflect.DeepEqual(metainfo.GetAllPersistentValues(gotCtx), metainfo.GetAllPersistentValues(wantCtx)) {
		t.Fatalf("persistent values = %v, want %v",
			metainfo.GetAllPersistentValues(gotCtx), metainfo.GetAllPersistentValues(wantCtx))
	}
	for _, k := range []string{"p", "t", "s"} {
		gv, gok := metainfo.GetValue(gotCtx, k)
		wv, wok := metainfo.GetValue(wantCtx, k)
		if gv != wv || gok != wok {
			t.Fatalf("GetValue(%q) = %q,%v want %q,%v", k, gv, gok, wv, wok)
		}
	}
}

func TestReadServerMetaInfoSlowPathAndEmpty(t *testing.T) {
	strs := map[string]string{
		metainfo.PrefixPersistent + "p": "pv",
	}
	_, h := decodeMetaWire(t, strs)
	entries := h.AppendMetaEntries(nil)

	// Existing node forces the generic merge path; it must match
	// SetServerMetaInfoFromEntries exactly.
	base := metainfo.WithPersistentValue(context.Background(), "old", "kept")
	gotCtx, ok := h.ReadServerMetaInfo(base)
	if !ok {
		t.Fatal("slow path reported no entries")
	}
	wantCtx := metainfo.SetServerMetaInfoFromEntries(base, entries)
	if !reflect.DeepEqual(metainfo.GetAllValues(gotCtx), metainfo.GetAllValues(wantCtx)) {
		t.Fatalf("merged values = %v, want %v", metainfo.GetAllValues(gotCtx), metainfo.GetAllValues(wantCtx))
	}
	if v, ok := metainfo.GetPersistentValue(gotCtx, "old"); !ok || v != "kept" {
		t.Fatalf("existing value lost: %q, %v", v, ok)
	}

	// No metainfo entries: return the input context unchanged.
	_, empty := decodeMetaWire(t, map[string]string{"K_plain": "v"})
	ctx := context.Background()
	got, ok := empty.ReadServerMetaInfo(ctx)
	if ok || got != ctx {
		t.Fatalf("empty ReadServerMetaInfo = %v, %v", got, ok)
	}
}

func TestReadServerMetaInfoManyEntries(t *testing.T) {
	strs := make(map[string]string, 80)
	for i := 0; i < 80; i++ {
		strs[fmt.Sprintf("%ssia_%03d", metainfo.PrefixPersistent, i)] = fmt.Sprintf("v%03d", i)
	}
	_, h := decodeMetaWire(t, strs)
	gotCtx, ok := h.ReadServerMetaInfo(context.Background())
	if !ok {
		t.Fatal("no entries")
	}
	if got := len(metainfo.GetAllPersistentValues(gotCtx)); got != 80 {
		t.Fatalf("persistent values = %d, want 80", got)
	}
	if v, ok := metainfo.GetPersistentValue(gotCtx, "sia_079"); !ok || v != "v079" {
		t.Fatalf("sia_079 = %q, %v", v, ok)
	}
}

func TestReadServerMetaInfoSlabImmutabilityAndTailCap(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	const cycles = 60
	ctxs := make([]context.Context, 0, cycles)
	wants := make([]string, 0, cycles)
	for c := 0; c < cycles; c++ {
		ti.shared.reset()
		strs := make(map[string]string, 40)
		for i := 0; i < 40; i++ {
			strs[fmt.Sprintf("%sk_%02d", metainfo.PrefixPersistent, i)] = fmt.Sprintf("cycle_%02d_val_%02d_padding_bytes", c, i)
		}
		var wire []byte
		out := bufiox.NewBytesWriter(&wire)
		field, err := ttheader.Encode(context.Background(), ttheader.EncodeParam{
			ProtocolID: ttheader.ProtocolIDThriftBinary,
			StrInfo:    strs,
			IntInfo:    map[uint16]string{3: fmt.Sprintf("caller_%02d", c)},
		}, out)
		if err != nil {
			t.Fatalf("cycle %d encode: %v", c, err)
		}
		if err = out.Flush(); err != nil {
			t.Fatalf("cycle %d flush: %v", c, err)
		}
		binary.BigEndian.PutUint32(field, uint32(len(wire)-4))
		r := testBlockReader{bufiox.NewBytesReader(wire)}
		if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
			t.Fatalf("cycle %d decode: %v", c, err)
		}
		r.Release(nil)

		gotCtx, ok := h.ReadServerMetaInfo(context.Background())
		if !ok {
			t.Fatalf("cycle %d ReadServerMetaInfo returned false", c)
		}
		if gotCap := cap(ti.shared.ownedArena); gotCap > 256 {
			t.Fatalf("cycle %d cap(ownedArena) = %d, want <= 256", c, gotCap)
		}
		caller, vok := h.IntValue(3)
		wantCaller := fmt.Sprintf("caller_%02d", c)
		if !vok || caller != wantCaller {
			t.Fatalf("cycle %d IntValue(3) = %q, %v want %q", c, caller, vok, wantCaller)
		}
		ctxs = append(ctxs, gotCtx)
		wants = append(wants, fmt.Sprintf("cycle_%02d_val_39_padding_bytes", c))
	}
	for c := 0; c < cycles; c++ {
		if v, ok := metainfo.GetPersistentValue(ctxs[c], "k_39"); !ok || v != wants[c] {
			t.Fatalf("cycle %d k_39 mutated to %q, %v want %q", c, v, ok, wants[c])
		}
	}
}

var benchServerMetaSink context.Context

func BenchmarkReadServerMetaInfo_80Headers(b *testing.B) {
	strs := make(map[string]string, 80)
	for i := 0; i < 80; i++ {
		strs[fmt.Sprintf("%ssia_%03d", metainfo.PrefixPersistent, i)] = fmt.Sprintf("val-%03d", i)
	}
	var wire []byte
	out := bufiox.NewBytesWriter(&wire)
	field, err := ttheader.Encode(context.Background(), ttheader.EncodeParam{
		ProtocolID: ttheader.ProtocolIDThriftBinary,
		StrInfo:    strs,
	}, out)
	if err != nil {
		b.Fatalf("encode: %v", err)
	}
	if err = out.Flush(); err != nil {
		b.Fatalf("flush: %v", err)
	}
	binary.BigEndian.PutUint32(field, uint32(len(wire)-4))

	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		b.Fatalf("decode: %v", err)
	}
	r.Release(nil)
	native := append([]byte(nil), ti.shared.block.data...)
	sk := ti.shared.block.shortKeys
	mm := ti.shared.block.metaMask
	mme := ti.shared.block.metaMaskExt
	mmv := ti.shared.block.metaMaskValid
	mmev := ti.shared.block.metaMaskExtValid
	base := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ti.shared.reset()
		if !ti.shared.bindNative(native, len(native), sk, mm, mme, mmv, mmev, -1, false) {
			b.Fatal("bindNative failed")
		}
		ctx, ok := h.ReadServerMetaInfo(base)
		if !ok {
			b.Fatal("ReadServerMetaInfo failed")
		}
		benchServerMetaSink = ctx
	}
}
