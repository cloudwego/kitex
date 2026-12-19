package remote

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/gopkg/bufiox"
)

func build80HeaderWire(t testing.TB) ([]byte, int) {
	t.Helper()
	strs := map[string]string{
		"RPC_PERSIST_SERVICE_LEVEL": "level",
		"RPC_PERSIST_":              "prefix-only",
		"RPC_PERSIST_empty":         "",
		"RPC_TRANSIT_":              "prefix-only",
		"RPC_TRANSIT_t":             "transient",
		"RPC_TRANSIT_UPSTREAM_":     "prefix-only",
		"RPC_TRANSIT_UPSTREAM_u":    "stale",
		"sc":                        "fixed",
	}
	for i := 0; i < 60; i++ {
		key := fmt.Sprintf("RPC_PERSIST_pad_%03d", i)
		strs[key] = fmt.Sprintf("value-%03d-%s", i, strings.Repeat("x", 64))
	}
	for i := 0; i < 8; i++ {
		strs[fmt.Sprintf("plain-%02d", i)] = "plain-value"
	}
	ints := map[uint16]string{3: "caller", 6: "other", 9: "GetImpr", 16: "1"}
	wire := primaryTestWire(t, ints, strs)
	return wire, 63
}

func TestAppendMetaEntries80HeadersOwnedLifetime(t *testing.T) {
	wire, wantEntries := build80HeaderWire(t)
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r.Release(nil)
	if ti.shared.block.count != 80 {
		t.Fatalf("entry count = %d, want 80", ti.shared.block.count)
	}

	// Bind the decoded block as a native request block, then read through the
	// owning path and the borrowed path.
	native := append([]byte(nil), ti.shared.block.data...)
	ti2 := newTransInfo().(*transInfo)
	h2 := enableShared(ti2, false)
	if !ti2.shared.bindNative(native, len(wire), ti.shared.block.shortKeys,
		ti.shared.block.metaMask, ti.shared.block.metaMaskExt,
		ti.shared.block.metaMaskValid, ti.shared.block.metaMaskExtValid, -1, false) {
		t.Fatal("bindNative failed")
	}
	owned := h2.AppendMetaEntries(nil)
	if len(owned) != wantEntries {
		t.Fatalf("owned entries = %d, want %d", len(owned), wantEntries)
	}
	var small [128]metainfo.Entry
	borrowed := h2.AppendMetaEntriesBorrowed(small[:0])
	if len(borrowed) != len(owned) {
		t.Fatalf("borrowed entries = %d, want %d", len(borrowed), len(owned))
	}
	for i := range owned {
		if owned[i] != borrowed[i] {
			t.Fatalf("entry %d owned=%+v borrowed=%+v", i, owned[i], borrowed[i])
		}
	}
	seen := map[string]metainfo.Entry{}
	for _, e := range owned {
		seen[e.Key] = e
		if strings.HasPrefix(e.Key, "RPC_PERSIST_") || strings.HasPrefix(e.Key, "RPC_TRANSIT_") {
			t.Fatalf("entry %q kept its category prefix", e.Key)
		}
		if e.Value == "" {
			t.Fatalf("empty value entry %q was emitted", e.Key)
		}
	}
	if _, ok := seen["SERVICE_LEVEL"]; !ok {
		t.Fatal("missing SERVICE_LEVEL")
	}
	if e, ok := seen["pad_000"]; !ok || e.Category != metainfo.CategoryPersistent ||
		e.Value != fmt.Sprintf("value-%03d-%s", 0, strings.Repeat("x", 64)) {
		t.Fatalf("pad_000 = %+v, %v", e, ok)
	}
	if e, ok := seen["t"]; !ok || e.Category != metainfo.CategoryTransient || e.Value != "transient" {
		t.Fatalf("t = %+v, %v", e, ok)
	}
	if e, ok := seen["u"]; !ok || e.Category != metainfo.CategoryStale || e.Value != "stale" {
		t.Fatalf("u = %+v, %v", e, ok)
	}
	if _, ok := seen[""]; ok {
		t.Fatal("prefix-only key was emitted")
	}
	if _, ok := seen["empty"]; ok {
		t.Fatal("empty value was emitted")
	}

	// The returned entries must not borrow the native block. Reset the shared
	// fields and overwrite the original block bytes.
	before := append([]metainfo.Entry(nil), owned...)
	ti2.shared.reset()
	for i := range native {
		native[i] = 0xff
	}
	for i := range owned {
		if owned[i] != before[i] {
			t.Fatalf("entry %d changed after reset/overwrite: %+v -> %+v", i, before[i], owned[i])
		}
		if strings.ContainsRune(owned[i].Key, '\xff') || strings.ContainsRune(owned[i].Value, '\xff') {
			t.Fatalf("entry %d references overwritten block: %+v", i, owned[i])
		}
	}
}

func TestAppendMetaEntriesDoesNotFillOwnedArena(t *testing.T) {
	wire, wantEntries := build80HeaderWire(t)
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r.Release(nil)
	if ti.shared.block.count != 80 {
		t.Fatalf("entry count = %d, want 80", ti.shared.block.count)
	}

	native := append([]byte(nil), ti.shared.block.data...)
	ti2 := newTransInfo().(*transInfo)
	h2 := enableShared(ti2, false)
	if !ti2.shared.bindNative(native, len(wire), ti.shared.block.shortKeys,
		ti.shared.block.metaMask, ti.shared.block.metaMaskExt,
		ti.shared.block.metaMaskValid, ti.shared.block.metaMaskExtValid, -1, false) {
		t.Fatal("bindNative failed")
	}
	owned := h2.AppendMetaEntries(nil)
	if len(owned) != wantEntries {
		t.Fatalf("owned entries = %d, want %d", len(owned), wantEntries)
	}
	if got := cap(ti2.shared.ownedArena); got > 512 {
		t.Fatalf("appendMetaEntries grew ownedArena to cap %d", got)
	}
	ints := []struct {
		id   uint16
		want string
	}{
		{3, "caller"},
		{6, "other"},
		{9, "GetImpr"},
		{16, "1"},
	}
	values := make([]string, len(ints))
	for i, tt := range ints {
		v, ok := h2.IntValue(tt.id)
		if !ok || v != tt.want {
			t.Fatalf("int %d = %q, %v; want %q", tt.id, v, ok, tt.want)
		}
		values[i] = v
	}
	if got := cap(ti2.shared.ownedArena); got > 512 {
		t.Fatalf("ownedArena cap = %d after Int reads, want <= 512", got)
	}

	before := append([]metainfo.Entry(nil), owned...)
	ti2.shared.reset()
	for i := range native {
		native[i] = 0xff
	}
	for i := range owned {
		if owned[i] != before[i] {
			t.Fatalf("entry %d changed after reset/overwrite: %+v -> %+v", i, before[i], owned[i])
		}
	}
	for i, tt := range ints {
		if values[i] != tt.want {
			t.Fatalf("int %d changed after reset/overwrite: %q -> %q", tt.id, tt.want, values[i])
		}
	}
}

func BenchmarkAppendMetaEntries_80Headers(b *testing.B) {
	wire, _ := build80HeaderWire(b)
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		b.Fatalf("decode: %v", err)
	}
	r.Release(nil)
	var dst [128]metainfo.Entry
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ti.shared.ownedArena = nil
		_ = h.AppendMetaEntries(dst[:0])
	}
}

func TestSharedFieldsResetClearsMetaEntriesScratch(t *testing.T) {
	wire, wantEntries := build80HeaderWire(t)
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r.Release(nil)

	native := append([]byte(nil), ti.shared.block.data...)
	ti2 := newTransInfo().(*transInfo)
	h2 := enableShared(ti2, false)
	if !ti2.shared.bindNative(native, len(wire), ti.shared.block.shortKeys,
		ti.shared.block.metaMask, ti.shared.block.metaMaskExt,
		ti.shared.block.metaMaskValid, ti.shared.block.metaMaskExtValid, -1, false) {
		t.Fatal("bindNative failed")
	}

	entries := h2.AppendMetaEntriesScratch()
	if len(entries) != wantEntries {
		t.Fatalf("scratch entries = %d, want %d", len(entries), wantEntries)
	}
	if len(ti2.shared.metaEntries) != wantEntries {
		t.Fatalf("shared.metaEntries len = %d, want %d", len(ti2.shared.metaEntries), wantEntries)
	}
	saved := append([]metainfo.Entry(nil), entries...)
	want := make([]metainfo.Entry, len(entries))
	for i, e := range entries {
		want[i] = metainfo.Entry{
			Key:      strings.Clone(e.Key),
			Value:    strings.Clone(e.Value),
			Category: e.Category,
		}
	}

	ti2.shared.reset()
	if len(ti2.shared.metaEntries) != 0 {
		t.Fatalf("shared.metaEntries len after reset = %d, want 0", len(ti2.shared.metaEntries))
	}
	if cap(ti2.shared.metaEntries) < wantEntries {
		t.Fatalf("shared.metaEntries cap after reset = %d, want >= %d", cap(ti2.shared.metaEntries), wantEntries)
	}
	backed := ti2.shared.metaEntries[:cap(ti2.shared.metaEntries)]
	for i, e := range backed {
		if e != (metainfo.Entry{}) {
			t.Fatalf("shared.metaEntries backing slot %d not zeroed after reset: %+v", i, e)
		}
	}

	for i := range native {
		native[i] = 0xff
	}
	for i := range saved {
		if saved[i] != want[i] {
			t.Fatalf("saved entry %d changed after reset/overwrite: got %+v, want %+v", i, saved[i], want[i])
		}
	}
}
