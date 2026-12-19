package remote

import (
	"testing"
	"unsafe"
)

func TestMetaHitLayout(t *testing.T) {
	if got := unsafe.Sizeof(metaHit{}); got > 16 {
		t.Fatalf("metaHit size = %d, want <= 16 pointer-free bytes", got)
	}
}

func buildExtMetaBlock(t *testing.T, entries int, metaAt map[int]bool) ([]byte, *transInfo, HeaderAccess) {
	t.Helper()
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	ti.shared.block.shortKeysKnown = true
	ti.shared.block.metaMaskValid = true
	ti.shared.block.metaMaskExtValid = true
	for i := 0; i < entries; i++ {
		key := "k" + itoa(i)
		if metaAt[i] {
			key = "RPC_PERSIST_" + key
		}
		h.SetString(key, "v"+itoa(i))
	}
	native := append([]byte(nil), ti.shared.block.data...)
	return native, ti, h
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestAppendMetaEntriesExtMask256(t *testing.T) {
	metaAt := map[int]bool{10: true, 70: true, 130: true, 199: true}
	native, src, _ := buildExtMetaBlock(t, 200, metaAt)
	if src.shared.block.count != 200 {
		t.Fatalf("entry count = %d, want 200", src.shared.block.count)
	}
	if !src.shared.block.metaMaskExtValid {
		t.Fatal("source block metaMaskExtValid = false")
	}
	if src.shared.block.metaMaskExt[0]&(1<<(70-64)) == 0 ||
		src.shared.block.metaMaskExt[1]&(1<<(130-128)) == 0 ||
		src.shared.block.metaMaskExt[2]&(1<<(199-192)) == 0 {
		t.Fatalf("source ext mask missing bits: %#x", src.shared.block.metaMaskExt)
	}

	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	if !ti.shared.bindNative(native, len(native), src.shared.block.shortKeys,
		src.shared.block.metaMask, src.shared.block.metaMaskExt,
		src.shared.block.metaMaskValid, src.shared.block.metaMaskExtValid, -1, false) {
		t.Fatal("bindNative failed")
	}
	owned := h.AppendMetaEntries(nil)
	if len(owned) != len(metaAt) {
		t.Fatalf("owned entries = %d, want %d: %+v", len(owned), len(metaAt), owned)
	}
	seen := map[string]string{}
	for _, e := range owned {
		seen[e.Key] = e.Value
	}
	for i := range metaAt {
		key := "k" + itoa(i)
		if seen[key] != "v"+itoa(i) {
			t.Fatalf("entry %d = %q, want %q (all=%v)", i, seen[key], "v"+itoa(i), seen)
		}
	}

	// Old-SO compatibility: without the ext-valid bit the linear scan must
	// still produce the same entries.
	tiOld := newTransInfo().(*transInfo)
	hOld := enableShared(tiOld, false)
	if !tiOld.shared.bindNative(native, len(native), src.shared.block.shortKeys,
		src.shared.block.metaMask, [3]uint64{}, false, false, -1, false) {
		t.Fatal("bindNative old-SO failed")
	}
	oldOwned := hOld.AppendMetaEntries(nil)
	if len(oldOwned) != len(owned) {
		t.Fatalf("old-SO entries = %d, want %d", len(oldOwned), len(owned))
	}
}

func TestFusedIDLServiceEntryFastPath(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	ti.shared.block.shortKeysKnown = true
	const count = 100
	const serviceIdx = 75
	for i := 0; i < count; i++ {
		key := "k" + itoa(i)
		if i == serviceIdx {
			key = "isn"
		}
		h.SetString(key, "v"+itoa(i))
	}
	native := append([]byte(nil), ti.shared.block.data...)

	ti2 := newTransInfo().(*transInfo)
	h2 := enableShared(ti2, false)
	if !ti2.shared.bindNative(native, len(native), ti.shared.block.shortKeys,
		ti.shared.block.metaMask, ti.shared.block.metaMaskExt,
		ti.shared.block.metaMaskValid, ti.shared.block.metaMaskExtValid,
		serviceIdx, true) {
		t.Fatal("bindNative failed")
	}
	if got := ti2.shared.block.idlServiceEntry; got != serviceIdx+1 {
		t.Fatalf("cached service entry = %d, want %d", got, serviceIdx+1)
	}
	if v, ok := h2.StringValueBorrowed("isn"); !ok || v != "v"+itoa(serviceIdx) {
		t.Fatalf("borrowed isn = %q, %v", v, ok)
	}
	if v, ok := h2.StringValue("isn"); !ok || v != "v"+itoa(serviceIdx) {
		t.Fatalf("owned isn = %q, %v", v, ok)
	}

	// Without the native hint the scan must still locate "isn" and cache it.
	ti3 := newTransInfo().(*transInfo)
	h3 := enableShared(ti3, false)
	if !ti3.shared.bindNative(native, len(native), ti.shared.block.shortKeys,
		ti.shared.block.metaMask, ti.shared.block.metaMaskExt,
		ti.shared.block.metaMaskValid, ti.shared.block.metaMaskExtValid, -1, false) {
		t.Fatal("bindNative fallback failed")
	}
	if v, ok := h3.StringValueBorrowed("isn"); !ok || v != "v"+itoa(serviceIdx) {
		t.Fatalf("fallback isn = %q, %v", v, ok)
	}
	if got := ti3.shared.block.idlServiceEntry; got != serviceIdx+1 {
		t.Fatalf("fallback cached service entry = %d, want %d", got, serviceIdx+1)
	}
}
