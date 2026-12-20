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
