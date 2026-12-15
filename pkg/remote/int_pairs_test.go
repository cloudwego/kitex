package remote

import (
	"bytes"
	"strings"
	"testing"
)

func TestSharedFieldsSetIntPairs(t *testing.T) {
	for _, response := range []bool{false, true} {
		one, batch := newTransInfo().(*transInfo), newTransInfo().(*transInfo)
		a, b := enableShared(one, response), enableShared(batch, response)
		for _, h := range []HeaderAccess{a, b} {
			h.SetInt(3, "caller")
			h.SetInt(9, "old")
			h.DeleteInt(9)
			h.SetString("opaque", "keep")
		}
		pairs := []IntHeaderPair{{3, "caller"}, {9, ""}, {31, "x"}, {32, "y"}, {65535, "ext"}, {3, strings.Repeat("z", 8192)}, {9, "last"}, {65535, "new"}}
		for _, p := range pairs {
			a.SetInt(p.ID, p.Value)
		}
		b.SetIntPairs(pairs)
		// Compare the sealed block including its metadata and slot table,
		// without calling NativeBlock, which would seal again.
		if !bytes.Equal(one.shared.block.data, batch.shared.block.data) || b.Int(9) != "last" || b.Int(65535) != "new" || b.String("opaque") != "keep" {
			t.Fatal("batch differs from ordered updates", response)
		}
	}
	plain := HeaderAccess{info: newTransInfo().(*transInfo)}
	plain.SetIntPairs([]IntHeaderPair{{3, "old"}, {3, "last"}})
	if plain.Int(3) != "last" {
		t.Fatal("map fallback")
	}
}

func TestSharedFieldsSetIntPairsLimit(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetInt(3, "seed")
	func() {
		defer func() {
			if recover() != sharedHeaderFull {
				t.Fatal("missing size error")
			}
		}()
		h.SetIntPairs([]IntHeaderPair{{9, "keep"}, {4, strings.Repeat("v", 16<<20+1)}, {3, "never"}})
	}()
	if h.Int(9) != "keep" || h.Int(3) != "seed" || ti.shared.intBatch || ti.shared.intBatchFailed {
		t.Fatal("failed batch did not preserve its prefix")
	}
	h.SetIntPairs([]IntHeaderPair{{3, "next"}})
	if h.Int(3) != "next" {
		t.Fatal("failed batch poisoned next update")
	}
}

func BenchmarkSharedFieldsRequestInts(b *testing.B) {
	first := []IntHeaderPair{{3, "caller"}, {6, "Method"}, {7, "callee"}, {9, "Echo"}, {22, "1"}, {20, "framed"}, {1, "250"}, {2, "50"}}
	next := []IntHeaderPair{{3, "caller"}, {6, "Method"}, {7, "callee"}, {9, "Echo"}, {10, "1"}, {15, "0123456789abcdef"}, {12, "prod"}, {4, "default"}, {5, "dc"}, {8, "cluster"}, {25, "trace"}}
	for _, mode := range []string{"single", "batch"} {
		b.Run(mode, func(b *testing.B) {
			ti := newTransInfo().(*transInfo)
			h := enableShared(ti, false)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ti.shared.reset()
				if mode == "single" {
					for _, p := range first {
						h.SetInt(p.ID, p.Value)
					}
					for _, p := range next {
						h.SetInt(p.ID, p.Value)
					}
				} else {
					h.SetIntPairs(first)
					h.SetIntPairs(next)
				}
			}
		})
	}
}
