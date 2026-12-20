package remote

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/gopkg/bufiox"
)

// TestWireOwnedMetaEntriesNoClone decodes a 50-entry PT_/TT_ block and checks
// that AppendMetaEntries copies all entries into at most one arena chunk
// instead of cloning each key and value individually.
func TestWireOwnedMetaEntriesNoClone(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	info := testWireInfo(50)
	wire := append([]byte(nil), testWireFrame(info)...)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r.Release(nil)

	dst := make([]metainfo.Entry, 0, 256)
	allocs := testing.AllocsPerRun(100, func() {
		dst = h.AppendMetaEntries(dst[:0])
	})
	if allocs > 1 {
		t.Fatalf("AppendMetaEntries allocs = %v, want <= 1 (one arena chunk)", allocs)
	}
	if len(dst) != 49 {
		t.Fatalf("entries = %d, want 49 (\"sc\" has no metainfo prefix)", len(dst))
	}
	firstKey, firstValue := dst[0].Key, dst[0].Value

	// Reuse the same shared fields for a different wire block. The strings
	// returned by the first decode must stay intact.
	ti.shared.reset()
	info2 := testWireInfo(3)
	wire2 := append([]byte(nil), testWireFrame(info2)...)
	r2 := testBlockReader{bufiox.NewBytesReader(wire2)}
	if _, err := h.DecodeTTHeader(context.Background(), r2); err != nil {
		t.Fatalf("decode2: %v", err)
	}
	r2.Release(nil)
	second := h.AppendMetaEntries(nil)
	if len(second) != 2 {
		t.Fatalf("second entries = %d, want 2", len(second))
	}
	if firstKey != "SERVICE_LEVEL" || firstValue == "" {
		t.Fatalf("retained entry = %q/%q", firstKey, firstValue)
	}
}

// TestAppendMetaEntriesSeesNativeAppendedKeys builds the metainfo bitmap from
// a decoded block, then appends a metainfo key the way the native writer does
// and checks the next sync folds it in.
func TestAppendMetaEntriesSeesNativeAppendedKeys(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetString(metainfo.PrefixPersistent+"probe", "one")
	first := h.AppendMetaEntries(nil)
	if len(first) != 1 || first[0].Key != "probe" || first[0].Value != "one" {
		t.Fatalf("first entries = %+v", first)
	}
	// The native writer may append entries after the writable handoff; the
	// metainfo bitmap must fold them in on the next sync.
	_, _ = h.NativeBlock()
	b := &ti.shared.block
	key, value := metainfo.PrefixTransient+"native", "two"
	keyAt := b.dataEnd
	b.dataEnd += copy(b.data[keyAt:], key)
	valueAt := b.dataEnd
	b.dataEnd += copy(b.data[valueAt:], value)
	b.count++
	at := len(b.data) - b.count*headerBlockEntrySize
	p := b.data[at : at+headerBlockEntrySize]
	binary.LittleEndian.PutUint16(p[0:], 2)
	binary.LittleEndian.PutUint32(p[4:], 0)
	binary.LittleEndian.PutUint32(p[8:], uint32(keyAt))
	binary.LittleEndian.PutUint32(p[12:], uint32(len(key)))
	binary.LittleEndian.PutUint32(p[16:], uint32(valueAt))
	binary.LittleEndian.PutUint32(p[20:], uint32(len(value)))
	binary.LittleEndian.PutUint32(b.data[8:], uint32(b.dataEnd))
	binary.LittleEndian.PutUint32(b.data[12:], uint32(b.count))
	second := h.AppendMetaEntries(nil)
	if len(second) != 2 {
		t.Fatalf("second entries = %d, want 2", len(second))
	}
	seen := map[string]string{}
	for _, entry := range second {
		seen[entry.Key] = entry.Value
	}
	if seen["probe"] != "one" || seen["native"] != "two" {
		t.Fatalf("entries = %+v", seen)
	}
}
