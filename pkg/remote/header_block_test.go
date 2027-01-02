package remote

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"strings"
	"testing"

	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

type nativeBlockEntry struct {
	Kind, ID   uint16
	Op         uint32
	Key, Value string
}

func nativeBlockSpan(data, span []byte) string {
	offset, size := binary.LittleEndian.Uint32(span), binary.LittleEndian.Uint32(span[4:])
	return string(data[offset : offset+size])
}

func nativeBlockEntries(data []byte) []nativeBlockEntry {
	count := int(binary.LittleEndian.Uint32(data[12:]))
	entries := make([]nativeBlockEntry, count)
	for i := range entries {
		p := data[len(data)-(i+1)*headerBlockEntrySize:]
		entries[i] = nativeBlockEntry{binary.LittleEndian.Uint16(p), binary.LittleEndian.Uint16(p[2:]), binary.LittleEndian.Uint32(p[4:]), nativeBlockSpan(data, p[8:]), nativeBlockSpan(data, p[16:])}
	}
	return entries
}

func nativeBlockSlot(data []byte, slot int) int {
	return int(binary.LittleEndian.Uint16(data[headerBlockSlots+2*slot:]))
}

func nativeBlockMetadata(h HeaderAccess, field int) string {
	data, _ := h.NativeBlock()
	return nativeBlockSpan(data, data[headerBlockMetadata+8*field:])
}

func TestNativeBlockMirrorsWritesAsAppendOnlyLog(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := AccessHeaders(ti)
	if data, pinned := h.NativeBlock(); data != nil || pinned {
		t.Fatal("plain headers exposed a block")
	}
	h = enableShared(ti, false)
	h.SetInt(3, "caller")
	h.SetInt(3, "caller")
	h.SetString("key", "value")
	h.SetInt(7, "cluster")
	h.SetInt(7, "other")
	h.DeleteString("key")
	h.DeleteString("missing")
	h.SetString("RPC_TRANSIT_secondary-acl-token", "secondary")
	h.SetInt(21, "")
	data, _ := h.NativeBlock()
	if len(data) < headerBlockInitialSize {
		t.Fatalf("block storage: size=%d", len(data))
	}
	if binary.LittleEndian.Uint32(data) != headerBlockVersion || int(binary.LittleEndian.Uint32(data[4:])) != len(data) {
		t.Fatal("block head")
	}
	want := []nativeBlockEntry{{3, 3, 0, "", "caller"}, {2, 0, 1, "key", ""}, {3, 7, 0, "", "other"}, {2, 0, 0, "RPC_TRANSIT_secondary-acl-token", "secondary"}, {3, 21, 0, "", ""}}
	got := nativeBlockEntries(data)
	if len(got) != len(want) {
		t.Fatalf("entries: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d: %+v", i, got[i])
		}
	}
	if end := int(binary.LittleEndian.Uint32(data[8:])); end < headerBlockHeadSize || end > len(data) {
		t.Fatalf("data end: %d", end)
	}
	for field, value := range map[int]string{0: "caller", 3: "other", 16: "secondary", 17: "", 1: "", 15: ""} {
		if nativeBlockMetadata(h, field) != value {
			t.Fatalf("metadata %d: %q", field, nativeBlockMetadata(h, field))
		}
	}
	h.DeleteInt(3)
	if data, _ = h.NativeBlock(); nativeBlockMetadata(h, 0) != "" || accessLen(h) != 3 || len(nativeBlockEntries(data)) != 5 {
		t.Fatal("delete did not clear metadata or update the tombstone")
	}
	for slot, entry := range map[int]int{3: 1, 7: 3, 21: 5, headerBlockIntSlots + 3: 4, 2: 0, 31: 0, headerBlockIntSlots: 0, headerBlockSlotCount - 1: 0} {
		if nativeBlockSlot(data, slot) != entry {
			t.Fatalf("slot %d: %d", slot, nativeBlockSlot(data, slot))
		}
	}
	if !h.SetNativeMetadata(0, "fallback") || !h.SetNativeMetadata(18, "10.0.0.1") || h.SetNativeMetadata(19, "x") || h.SetNativeMetadata(-1, "x") {
		t.Fatal("native metadata bounds")
	}
	if nativeBlockMetadata(h, 0) != "fallback" || nativeBlockMetadata(h, 18) != "10.0.0.1" || len(nativeBlockEntries(data)) != 5 {
		t.Fatal("native metadata was not stored outside entries")
	}
	if got := accessLen(h); got != 3 {
		t.Fatalf("native metadata changed Go entries: %d", got)
	}
}

func TestNativeBlockResponseKindsAndReuse(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, true)
	h.SetInt(3, "caller")
	h.SetString("sc", "1606")
	data, _ := h.NativeBlock()
	got := nativeBlockEntries(data)
	if len(got) != 2 || got[0] != (nativeBlockEntry{10, 3, 0, "", "caller"}) || got[1] != (nativeBlockEntry{4, 0, 0, "sc", "1606"}) || nativeBlockMetadata(h, 0) != "" {
		t.Fatalf("response block: %+v", got)
	}
	first := &data[0]
	ti.zero()
	h = enableShared(ti, false)
	if data, _ = h.NativeBlock(); &data[0] != first || len(nativeBlockEntries(data)) != 0 || binary.LittleEndian.Uint32(data[8:]) != headerBlockHeadSize {
		t.Fatal("block was not reused empty")
	}
	for field := 0; field < headerBlockMetadataSize; field++ {
		if nativeBlockMetadata(h, field) != "" {
			t.Fatalf("stale metadata %d", field)
		}
	}
	h.SetInt(6, "callee")
	if nativeBlockMetadata(h, 1) != "callee" || nativeBlockEntries(data)[0] != (nativeBlockEntry{3, 6, 0, "", "callee"}) {
		t.Fatal("reused block content")
	}
	expectLegacyPanic(t, func() { _ = ti.TransIntInfo() })
	if h.Int(6) != "callee" || !h.SharedFields() {
		t.Fatal("legacy access changed the shared block")
	}
}

func TestNativeBlockGrowthKeepsOffsetsAndEarlierStorage(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetInt(3, "caller")
	before, _ := h.NativeBlock()
	snapshot := append([]byte(nil), before...)
	large := strings.Repeat("v", 8*headerBlockInitialSize)
	h.SetString("large", large)
	for i := 0; i < 64; i++ {
		h.SetInt(uint16(100+i), "x")
	}
	after, _ := h.NativeBlock()
	if &after[0] == &before[0] || len(after) <= len(before) || !bytes.Equal(before[16:], snapshot[16:]) {
		t.Fatal("growth reused or rewrote the earlier block")
	}
	got := nativeBlockEntries(after)
	if len(got) != 66 || got[0] != (nativeBlockEntry{3, 3, 0, "", "caller"}) || got[1].Value != large || got[65] != (nativeBlockEntry{3, 163, 0, "", "x"}) || nativeBlockMetadata(h, 0) != "caller" {
		t.Fatal("growth lost entries")
	}
	if binary.LittleEndian.Uint32(after[headerBlockMetadata:]) != binary.LittleEndian.Uint32(snapshot[headerBlockMetadata:]) {
		t.Fatal("growth moved data offsets")
	}
	ti.zero()
	h = enableShared(ti, false)
	if again, _ := h.NativeBlock(); &again[0] != &after[0] {
		t.Fatal("grown block was not retained for reuse")
	}
}

func TestNativeBlockPinnedOnceAndReleasedWithOwner(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	first, pinned := h.NativeBlock()
	if !pinned || ti.sharedBuffer.block.pins == nil || ti.sharedBuffer.block.grown {
		t.Skip("header blocks are pinned by their owner only on go1.21 and later")
	}
	pins := ti.sharedBuffer.block.pins
	for i := 0; i < 3; i++ {
		ti.zero()
		h = enableShared(ti, i%2 == 1)
		h.SetInt(3, "caller")
		if again, pinned := h.NativeBlock(); &again[0] != &first[0] || !pinned || ti.sharedBuffer.block.pins != pins || ti.sharedBuffer.block.grown {
			t.Fatal("reuse replaced the pinned block")
		}
	}
	h.SetString("large", strings.Repeat("v", 4*headerBlockRequestInitialSize))
	grown, _ := h.NativeBlock()
	if &grown[0] == &first[0] || !ti.sharedBuffer.block.grown || ti.sharedBuffer.block.pins != pins {
		t.Fatal("growth did not keep both blocks under the same pins")
	}
	expectLegacyPanic(t, func() { _ = ti.TransIntInfo() })
	if !ti.sharedBuffer.block.grown || &ti.sharedBuffer.block.data[0] != &grown[0] {
		t.Fatal("legacy map call released blocks that native may still borrow")
	}
	ti.zero()
	h = enableShared(ti, false)
	if again, pinned := h.NativeBlock(); &again[0] != &grown[0] || !pinned || ti.sharedBuffer.block.grown {
		t.Fatal("recycle did not keep the grown block pinned for reuse")
	}
	h.SetString("huge", strings.Repeat("v", 2*headerBlockRetainedSize))
	if huge, _ := h.NativeBlock(); len(huge) <= headerBlockRetainedSize || h.String("huge") == "" {
		t.Fatal("oversized block")
	}
	ti.zero()
	if ti.sharedBuffer.block.data != nil || ti.sharedBuffer.block.grown {
		t.Fatal("recycle retained an oversized block")
	}
	h = enableShared(ti, false)
	h.SetInt(3, "caller")
	if small, pinned := h.NativeBlock(); len(small) < headerBlockInitialSize || !pinned || nativeBlockMetadata(h, 0) != "caller" || len(nativeBlockEntries(small)) != 1 {
		t.Fatal("store did not restart from a fresh pinned block")
	}
	for i := 0; i < 64; i++ {
		dropped := newTransInfo().(*transInfo)
		a := enableShared(dropped, false)
		a.SetString("large", strings.Repeat("v", 4*headerBlockInitialSize))
		if _, pinned := a.NativeBlock(); !pinned {
			t.Fatal("dropped store was not pinned")
		}
	}
	for i := 0; i < 4; i++ {
		runtime.GC()
	}
}

func TestNativeBlockDecodeFillsEntriesAndMetadata(t *testing.T) {
	var frame []byte
	w := bufiox.NewBytesWriter(&frame)
	if _, err := ttheader.Encode(context.Background(), ttheader.EncodeParam{IntInfo: map[uint16]string{3: "caller", 9: "Method"}, StrInfo: map[string]string{"tail": "value", ttheader.GDPRToken: "token"}}, w); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(frame, uint32(len(frame)-4))
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	if _, err := h.DecodeTTHeader(context.Background(), bufiox.NewBytesReader(frame)); err != nil {
		t.Fatal(err)
	}
	data, _ := h.NativeBlock()
	found := map[nativeBlockEntry]bool{}
	for _, e := range nativeBlockEntries(data) {
		found[e] = true
	}
	for _, e := range []nativeBlockEntry{{3, 3, 0, "", "caller"}, {3, 9, 0, "", "Method"}, {2, 0, 0, "tail", "value"}, {2, 0, 0, ttheader.GDPRToken, "token"}} {
		if !found[e] {
			t.Fatalf("missing %+v in %+v", e, found)
		}
	}
	if len(found) != 4 || nativeBlockMetadata(h, 0) != "caller" || nativeBlockMetadata(h, 8) != "Method" || nativeBlockMetadata(h, 15) != "token" {
		t.Fatal("decoded metadata")
	}
}

func TestNativeBlockFirstGrowOversizedNotRetained(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetString("huge", strings.Repeat("v", 2*headerBlockRetainedSize))
	huge, _ := h.NativeBlock()
	if len(huge) <= headerBlockRetainedSize {
		t.Fatalf("expected oversized block > %d, got %d", headerBlockRetainedSize, len(huge))
	}
	if !ti.sharedBuffer.block.grown {
		t.Fatal("expected first grow > headerBlockRetainedSize to mark grown=true")
	}
	ti.zero()
	if ti.sharedBuffer.block.data != nil || ti.sharedBuffer.block.grown {
		t.Fatalf("recycle retained oversized first-grow block: len=%d grown=%v", len(ti.sharedBuffer.block.data), ti.sharedBuffer.block.grown)
	}
}

func TestNativeBlockSlotsIndexKnownFields(t *testing.T) {
	keys := []string{"RPC_PERSIST_SERVICE_LEVEL", "RPC_PERSIST_ori_psm", "RPC_PERSIST_SAMPLE_REQUEST", "RPC_TRANSIT_secondary-acl-token", "Rpc-Persist-Lane-P-Did", "RPC_TRANSIT_EGRESS_SENT_TS", "sc", "crrst", "RPC_PERSIST_crrst", "K_ProcessAtTime", "rip", ttheader.GDPRToken, "serv_level", "scpu", "s_scpu", "mct", "mtt", "pss", "tc", "ti", "tvr", "to_env"}
	if headerBlockSlots+2*headerBlockSlotCount != headerBlockHeadSize || headerBlockIntSlots+len(keys) > headerBlockSlotCount {
		t.Fatal("slot table layout")
	}
	for _, response := range []bool{false, true} {
		ti := newTransInfo().(*transInfo)
		h := enableShared(ti, response)
		for id := uint16(0); id < 40; id++ {
			if id != 32 {
				h.SetInt(id, "v")
			}
		}
		for _, key := range keys {
			h.SetString(key, "value")
		}
		h.SetString("tail", "value")
		data, _ := h.NativeBlock()
		entries := nativeBlockEntries(data)
		stringKind, intKind := uint16(2), uint16(3)
		if response {
			stringKind, intKind = 4, 10
		}
		for slot := 0; slot < headerBlockSlotCount; slot++ {
			at := nativeBlockSlot(data, slot)
			switch {
			case slot < headerBlockIntSlots:
				if at == 0 || entries[at-1] != (nativeBlockEntry{intKind, uint16(slot), 0, "", "v"}) {
					t.Fatalf("int slot %d: %d", slot, at)
				}
			case slot < headerBlockIntSlots+len(keys):
				if at == 0 || entries[at-1] != (nativeBlockEntry{stringKind, 0, 0, keys[slot-headerBlockIntSlots], "value"}) || headerBlockStringSlot(keys[slot-headerBlockIntSlots]) != slot {
					t.Fatalf("string slot %d: %d", slot, at)
				}
			default:
				if at != 0 {
					t.Fatalf("reserved slot %d: %d", slot, at)
				}
			}
		}
		if headerBlockStringSlot("tail") != -1 || headerBlockStringSlot("") != -1 ||
			headerBlockStringSlot(ttheader.GDPRToken) != headerBlockIntSlots+11 {
			t.Fatal("long-tail keys were given slots")
		}
		h.SetString("sc", "changed")
		h.DeleteInt(7)
		h.SetString("crrst", "")
		data, _ = h.NativeBlock()
		entries = nativeBlockEntries(data)
		if at := nativeBlockSlot(data, headerBlockIntSlots+6); at == 0 || entries[at-1] != (nativeBlockEntry{stringKind, 0, 0, "sc", "changed"}) {
			t.Fatal("replaced slot does not point at the updated entry")
		}
		if at := nativeBlockSlot(data, 7); at == 0 || entries[at-1] != (nativeBlockEntry{intKind, 7, 1, "", ""}) {
			t.Fatal("deleted slot does not point at the tombstone")
		}
		if at := nativeBlockSlot(data, headerBlockIntSlots+7); at == 0 || entries[at-1] != (nativeBlockEntry{stringKind, 0, 0, "crrst", ""}) {
			t.Fatal("empty value is not distinguishable from a missing slot")
		}
		ti.zero()
		h = enableShared(ti, response)
		data, _ = h.NativeBlock()
		for slot := 0; slot < headerBlockSlotCount; slot++ {
			if nativeBlockSlot(data, slot) != 0 {
				t.Fatalf("stale slot %d", slot)
			}
		}
	}
}

func TestNativeBlockReadOnlyKeepsSizeAndShortKeys(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetString("abc", "def")
	data, _ := h.NativeBlock()
	if len(data) < 4096 {
		t.Fatalf("writable block = %d bytes, want >= 4096 after native headroom", len(data))
	}
	ti.shared.block.shortKeysKnown = true
	size := len(ti.shared.block.data)
	readOnly, _ := h.NativeBlockReadOnly()
	if len(readOnly) != size {
		t.Fatalf("read-only block grew %d -> %d bytes", size, len(readOnly))
	}
	if !ti.shared.block.shortKeysKnown {
		t.Fatal("read-only block invalidated shortKeys")
	}
	if _, _ = h.NativeBlock(); !ti.shared.block.shortKeysPending {
		t.Fatal("writable block did not arm the short-key sync")
	}
}

func TestNativeBlockSyncAddsShortKeysForNativeEntries(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetString("abc", "def")
	// The wire decoder marks the bitmap known; a Go-only block starts
	// unknown because nothing built it.
	ti.shared.block.shortKeysKnown = true
	if _, _ = h.NativeBlock(); !ti.shared.block.shortKeysKnown {
		t.Fatal("writable handoff dropped shortKeys")
	}
	b := &ti.shared.block
	// Simulate the native appending "isn" to the append-only block: write the
	// key/value and entry at the tail, then publish the new header counts.
	key, value := "probe", "native"
	keyAt := b.dataEnd
	kn := copy(b.data[keyAt:], key)
	b.dataEnd += kn
	valueAt := b.dataEnd
	vn := copy(b.data[valueAt:], value)
	b.dataEnd += vn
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
	if got := h.String("probe"); got != "native" {
		t.Fatalf("probe = %q, want native", got)
	}
	if b.shortKeys&shortKeyBit("probe") == 0 {
		t.Fatal("native short key was not folded into the bitmap")
	}
	if b.shortKeysPending {
		t.Fatal("short-key sync was not consumed")
	}
}

func TestHeaderBlockInitialSizes(t *testing.T) {
	request := &headerBlock{initial: headerBlockRequestInitialSize}
	if !request.ensure(0) {
		t.Fatal("request block allocation failed")
	}
	if len(request.data) != headerBlockRequestInitialSize {
		t.Fatalf("request initial = %d, want %d", len(request.data), headerBlockRequestInitialSize)
	}
	response := &headerBlock{}
	if !response.ensure(0) {
		t.Fatal("response block allocation failed")
	}
	if len(response.data) != headerBlockInitialSize {
		t.Fatalf("response initial = %d, want %d", len(response.data), headerBlockInitialSize)
	}
}

func TestBindArenaRequestBlockWithGrowInPlaceAndFallback(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	inlineBuf := make([]byte, 8192)
	var slabs [][]byte
	growCalls := 0
	growFn := func(minCap int, copyInto func(dst []byte)) []byte {
		growCalls++
		size := 16384
		for size < minCap {
			size *= 2
		}
		dst := make([]byte, size)
		copyInto(dst)
		slabs = append(slabs, dst)
		return dst
	}
	if !h.BindArenaRequestBlockWithGrow(inlineBuf, growFn) {
		t.Fatal("BindArenaRequestBlockWithGrow failed")
	}
	// <= 8 KiB stays inline without calling growFn.
	h.SetInt(3, "caller-svc")
	h.SetString(ttheader.GDPRToken, "gdpr-tok")
	h.SetString("x-mid", strings.Repeat("a", 6000))
	if growCalls != 0 {
		t.Fatalf("expected 0 grow calls for <=8K block, got %d", growCalls)
	}
	data, inArena := h.SealArenaRequestBlock()
	if !inArena || &data[0] != &inlineBuf[0] || len(data) != len(inlineBuf) {
		t.Fatalf("expected sealed block inline (inArena=%v len=%d)", inArena, len(data))
	}

	// Cross 8 KiB -> 16 KiB external slab in place, keeping external=true.
	h.SetString("x-big1", strings.Repeat("b", 6000))
	if growCalls != 1 {
		t.Fatalf("expected 1 grow call crossing 8K, got %d", growCalls)
	}
	data, inArena = h.SealArenaRequestBlock()
	if !inArena || len(slabs) != 1 || &data[0] != &slabs[0][0] || len(data) != 16384 {
		t.Fatalf("expected sealed block in 16K external slab (inArena=%v len=%d)", inArena, len(data))
	}
	if h.Int(3) != "caller-svc" || h.String(ttheader.GDPRToken) != "gdpr-tok" || len(h.String("x-mid")) != 6000 || len(h.String("x-big1")) != 6000 {
		t.Fatal("headers corrupted after 8K->16K external grow")
	}

	// Cross 16 KiB -> 64 KiB (multi-step external grow).
	h.SetString("x-big2", strings.Repeat("c", 20000))
	if growCalls != 2 || len(slabs) != 2 {
		t.Fatalf("expected 2nd external grow, got calls=%d slabs=%d", growCalls, len(slabs))
	}
	data, inArena = h.SealArenaRequestBlock()
	if !inArena || &data[0] != &slabs[1][0] || len(data) < 32768 {
		t.Fatalf("expected sealed block in 2nd external slab (inArena=%v len=%d)", inArena, len(data))
	}
	if h.Int(3) != "caller-svc" || h.String(ttheader.GDPRToken) != "gdpr-tok" || len(h.String("x-big2")) != 20000 {
		t.Fatal("headers corrupted after 2nd external grow")
	}

	// Detach clears externalGrow and next request binds inline again.
	h.DetachArenaBlock()
	if ti.shared.block.externalGrow != nil || ti.shared.block.external {
		t.Fatal("DetachArenaBlock did not clear externalGrow")
	}

	// Fallback to Go heap when growFn returns nil.
	nilCalls := 0
	if !h.BindArenaRequestBlockWithGrow(inlineBuf, func(int, func([]byte)) []byte {
		nilCalls++
		return nil
	}) {
		t.Fatal("BindArenaRequestBlockWithGrow nil-fallback bind failed")
	}
	h.SetInt(3, "caller-fb")
	h.SetString("x-overflow", strings.Repeat("d", 10000))
	data, inArena = h.SealArenaRequestBlock()
	if nilCalls != 1 || inArena || &data[0] == &inlineBuf[0] {
		t.Fatalf("expected Go heap fallback (nilCalls=%d inArena=%v)", nilCalls, inArena)
	}
	if h.Int(3) != "caller-fb" || len(h.String("x-overflow")) != 10000 {
		t.Fatal("headers corrupted after nil-fallback grow")
	}
}

func TestBindArenaResponseBlockExtSlotsCompat(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, true)
	h.SetString("rip", "10.0.0.1:80")
	h.SetString("tc", "c1")
	h.SetString("ti", "idc1")
	h.SetString("tvr", "vr1")
	h.SetString("to_env", "prod")
	src, _ := h.NativeBlock()
	baseCount := len(nativeBlockEntries(src))

	clearExtSlots := func(buf []byte) {
		for s := headerBlockBaseSlotLimit; s < headerBlockBaseSlotLimit+4; s++ {
			off := headerBlockSlots + 2*s
			buf[off] = 0
			buf[off+1] = 0
		}
	}

	// 1. Legacy/old-SO fallback paths: BindArenaResponseBlock (default false) and
	// BindArenaResponseBlockWithExtSlots(buf, false) must still find tc/ti/tvr/to_env
	// and update them in place without creating duplicates.
	for _, useExplicitFalse := range []bool{false, true} {
		buf := append([]byte(nil), src...)
		clearExtSlots(buf)
		tiResp := newTransInfo().(*transInfo)
		hr := enableShared(tiResp, true)
		var bound bool
		if useExplicitFalse {
			bound = hr.BindArenaResponseBlockWithExtSlots(buf, false)
		} else {
			bound = hr.BindArenaResponseBlock(buf)
		}
		if !bound {
			t.Fatalf("bind failed (explicitFalse=%v)", useExplicitFalse)
		}
		for k, want := range map[string]string{
			"rip":    "10.0.0.1:80",
			"tc":     "c1",
			"ti":     "idc1",
			"tvr":    "vr1",
			"to_env": "prod",
		} {
			if got, ok := hr.StringValue(k); !ok || got != want {
				t.Fatalf("legacy fallback %q = (%q, %v), want (%q, true)", k, got, ok, want)
			}
		}
		hr.SetString("tc", "c2")
		hr.SetStringPairs([]string{"ti", "idc2", "tvr", "vr2"})
		if tiResp.shared.block.count != baseCount {
			t.Fatalf("count grew on in-place update: got %d, want %d", tiResp.shared.block.count, baseCount)
		}
		if got := hr.String("tc"); got != "c2" {
			t.Fatalf("updated tc = %q, want c2", got)
		}
		if got := hr.String("ti"); got != "idc2" {
			t.Fatalf("updated ti = %q, want idc2", got)
		}
		if got := hr.String("tvr"); got != "vr2" {
			t.Fatalf("updated tvr = %q, want vr2", got)
		}
	}

	// 2. Authoritative new-SO mode: populated slots hit in O(1), and a cleared
	// extended slot short-circuits without scanning entries.
	authBuf := append([]byte(nil), src...)
	tiAuth := newTransInfo().(*transInfo)
	ha := enableShared(tiAuth, true)
	if !ha.BindArenaResponseBlockWithExtSlots(authBuf, true) {
		t.Fatal("BindArenaResponseBlockWithExtSlots(true) failed")
	}
	for k, want := range map[string]string{
		"tc":     "c1",
		"ti":     "idc1",
		"tvr":    "vr1",
		"to_env": "prod",
	} {
		if got, ok := ha.StringValue(k); !ok || got != want {
			t.Fatalf("authoritative %q = (%q, %v), want (%q, true)", k, got, ok, want)
		}
	}

	missBuf := append([]byte(nil), src...)
	clearExtSlots(missBuf)
	tiMiss := newTransInfo().(*transInfo)
	hm := enableShared(tiMiss, true)
	if !hm.BindArenaResponseBlockWithExtSlots(missBuf, true) {
		t.Fatal("BindArenaResponseBlockWithExtSlots(true) miss-check bind failed")
	}
	for _, k := range []string{"tc", "ti", "tvr", "to_env"} {
		if v, ok := hm.StringValue(k); ok || v != "" {
			t.Fatalf("authoritative cleared slot %q = (%q, %v), want (\"\", false)", k, v, ok)
		}
	}
	if got, ok := hm.StringValue("rip"); !ok || got != "10.0.0.1:80" {
		t.Fatalf("rip = (%q, %v), want (10.0.0.1:80, true)", got, ok)
	}
}
