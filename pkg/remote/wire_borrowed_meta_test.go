package remote

import (
	"context"
	"testing"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/gopkg/bufiox"
)

// TestAppendMetaEntriesBorrowedSkipsWireCopy checks that the borrowed metainfo
// scan returns the same entries as the cloning scan, allocates nothing for a
// pre-sized destination, and never materializes the whole wire section.
func TestAppendMetaEntriesBorrowedSkipsWireCopy(t *testing.T) {
	oldDiag := wireHeaderDiagEnabled
	wireHeaderDiagEnabled = true
	defer func() { wireHeaderDiagEnabled = oldDiag }()
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	wire := benchMetaWire(&testing.B{})
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r.Release(nil)

	owned := h.AppendMetaEntries(nil)
	if len(owned) != 35 {
		t.Fatalf("owned entries = %d, want 35", len(owned))
	}
	var small [40]metainfo.Entry
	var borrowed []metainfo.Entry
	before := wireHeaderStats.wireOwnedBytes.Load()
	allocs := testing.AllocsPerRun(10, func() {
		borrowed = h.AppendMetaEntriesBorrowed(small[:0])
	})
	if allocs != 0 {
		t.Fatalf("borrowed allocs = %v, want 0", allocs)
	}
	if got := wireHeaderStats.wireOwnedBytes.Load(); got != before {
		t.Fatalf("borrowed scan materialized the wire section: %d bytes", got-before)
	}
	if len(borrowed) != len(owned) {
		t.Fatalf("borrowed entries = %d, want %d", len(borrowed), len(owned))
	}
	for i := range borrowed {
		if borrowed[i] != owned[i] {
			t.Fatalf("entry %d = %+v, want %+v", i, borrowed[i], owned[i])
		}
	}
}
