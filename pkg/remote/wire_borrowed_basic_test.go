package remote

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/gopkg/bufiox"

	"github.com/cloudwego/kitex/pkg/remote/transmeta"
)

// TestBorrowedBasicInfoSkipsWholeWireCopy mirrors the fillBasicInfoOfTTHeader
// reads: FromService/FromMethod/HeaderIDLServiceName are short values inside a
// large wire header section. The borrowed accessors plus a per-field clone must
// not materialize the whole-section wireOwned copy, and the owning accessors
// must still do so (that copy is what the borrowed path avoids).
func TestBorrowedBasicInfoSkipsWholeWireCopy(t *testing.T) {
	oldDiag := wireHeaderDiagEnabled
	wireHeaderDiagEnabled = true
	defer func() { wireHeaderDiagEnabled = oldDiag }()
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	ints := map[uint16]string{
		transmeta.FromService: "upstream.service",
		transmeta.FromMethod:  "upstream.method",
	}
	strs := map[string]string{
		transmeta.HeaderIDLServiceName: "idl.service",
		"pad.big":                      strings.Repeat("x", 3500),
	}
	wire := append([]byte(nil), primaryTestWire(t, ints, strs)...)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r.Release(nil)

	before := wireHeaderStats.wireOwnedBytes.Load()
	fromService, ok := h.IntValueBorrowed(transmeta.FromService)
	if !ok || fromService != "upstream.service" {
		t.Fatalf("borrowed from service = %q/%v", fromService, ok)
	}
	fromMethod, ok := h.IntValueBorrowed(transmeta.FromMethod)
	if !ok || fromMethod != "upstream.method" {
		t.Fatalf("borrowed from method = %q/%v", fromMethod, ok)
	}
	idlService, ok := h.StringValueBorrowed(transmeta.HeaderIDLServiceName)
	if !ok || idlService != "idl.service" {
		t.Fatalf("borrowed idl service = %q/%v", idlService, ok)
	}
	owned := strings.Clone(fromService)
	if got := wireHeaderStats.wireOwnedBytes.Load(); got != before {
		t.Fatalf("borrowed reads materialized the wire section: %d bytes", got-before)
	}

	// The owning accessor copies only the requested entry into the request
	// arena instead of the whole 3.5 KiB wire section.
	before = wireHeaderStats.wireOwnedBytes.Load()
	ownedValue := h.Int(transmeta.FromService)
	if ownedValue != "upstream.service" {
		t.Fatalf("owning from service = %q", ownedValue)
	}
	if got := wireHeaderStats.wireOwnedBytes.Load() - before; got != uint64(len("upstream.service")) {
		t.Fatalf("owning read copied %d bytes, want %d", got, len("upstream.service"))
	}
	if got := h.String(transmeta.HeaderIDLServiceName); got != "idl.service" {
		t.Fatalf("owning idl service = %q", got)
	}

	// Owned strings outlive the block: reset it and check both retained values.
	ti.shared.reset()
	if ownedValue != "upstream.service" {
		t.Fatalf("owned value changed after reset: %q", ownedValue)
	}
	if owned != "upstream.service" {
		t.Fatalf("cloned value changed after reset: %q", owned)
	}
}
