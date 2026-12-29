package remote

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"github.com/bytedance/gopkg/cloud/metainfo"
	"testing"
)

func forwardSnapshot(n int, fixed bool) *metainfo.ForwardMetaSnapshot {
	ctx := context.Background()
	for i := 0; i < n; i++ {
		ctx = metainfo.WithPersistentValue(ctx, fmt.Sprintf("key-%03d", i), "value")
	}
	if fixed {
		ctx = metainfo.WithPersistentValue(ctx, "crrst", "1")
		ctx = metainfo.WithValue(ctx, "secondary-acl-token", "token")
	}
	_, snap := metainfo.SnapshotForward(ctx)
	return snap
}

func TestSharedFieldsForwardSnapshot(t *testing.T) {
	snap := forwardSnapshot(32, true)
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetInt(3, "caller")
	h.SetString("opaque", "data")
	ref := newTransInfo().(*transInfo)
	other := enableShared(ref, false)
	other.SetInt(3, "caller")
	other.SetString("opaque", "data")
	for _, e := range snap.Entries() {
		other.SetString(e.Key, e.Value)
	}
	if !h.AppendForwardSnapshot(snap) {
		t.Fatal("append failed")
	}
	// Different growth histories can give the data different capacities.
	got, want := &ti.shared.block, &ref.shared.block
	if got.count != want.count || got.dataEnd != want.dataEnd || !bytes.Equal(got.data[8:got.dataEnd], want.data[8:want.dataEnd]) || !bytes.Equal(got.data[len(got.data)-got.count*headerBlockEntrySize:], want.data[len(want.data)-want.count*headerBlockEntrySize:]) {
		t.Fatal("batch differs from SetString, including slots or metadata")
	}
	if h.String("RPC_PERSIST_crrst") != "1" || h.String("RPC_TRANSIT_secondary-acl-token") != "token" {
		t.Fatal("missing fixed slot")
	}
	for _, deleted := range []bool{false, true} {
		ti.zero()
		h = enableShared(ti, false)
		const key = "RPC_PERSIST_key-031"
		h.SetString(key, "existing")
		if deleted {
			h.DeleteString(key)
		}
		before := bytes.Clone(ti.shared.block.data)
		if h.AppendForwardSnapshot(snap) || !bytes.Equal(before, ti.shared.block.data) {
			t.Fatal("conflicting batch modified block")
		}
	}
}

func TestAppendForwardSnapshotTombstoneAndReviveWithMetaMask(t *testing.T) {
	_, snap := metainfo.SnapshotForward(metainfo.WithPersistentValue(context.Background(), "key-031", "v-new"))
	if snap == nil {
		t.Fatal("nil snapshot")
	}
	const key = "RPC_PERSIST_key-031"
	// Case A: delete -> ReadServerMetaInfo (builds metaMask) -> AppendForwardSnapshot must still detect tombstone.
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetString(key, "v1")
	h.DeleteString(key)
	if _, ok := h.ReadServerMetaInfo(context.Background()); ok {
		t.Fatal("ReadServerMetaInfo returned ok for deleted-only entry")
	}
	if !ti.shared.block.metaMaskValid {
		t.Fatal("expected metaMaskValid=true after ReadServerMetaInfo scanned tombstone")
	}
	before := bytes.Clone(ti.shared.block.data)
	if h.AppendForwardSnapshot(snap) || !bytes.Equal(before, ti.shared.block.data) {
		t.Fatal("tombstone conflict bypassed after metaMask built")
	}
	// Case B: revive tombstone in place -> ReadServerMetaInfo must see revived value and AppendForwardSnapshot must fail.
	h.SetString(key, "v2")
	ctx2, ok := h.ReadServerMetaInfo(context.Background())
	if !ok {
		t.Fatal("ReadServerMetaInfo failed after revive")
	}
	if got, exists := metainfo.GetPersistentValue(ctx2, "key-031"); !exists || got != "v2" {
		t.Fatalf("revived metainfo got=(%q,%v), want=(v2,true)", got, exists)
	}
	before = bytes.Clone(ti.shared.block.data)
	if h.AppendForwardSnapshot(snap) || !bytes.Equal(before, ti.shared.block.data) {
		t.Fatal("revived key conflict bypassed")
	}
}

func BenchmarkSharedForwardSnapshot(b *testing.B) {
	for _, fixed := range []bool{false, true} {
		for _, n := range []int{4, 24} {
			snap := forwardSnapshot(n, fixed)
			var pairs []HeaderPair
			for _, e := range snap.Entries() {
				pairs = append(pairs, HeaderPair{e.Key, e.Value})
			}
			for _, direct := range []bool{false, true} {
				b.Run(fmt.Sprintf("fixed=%t/n=%d/direct=%t", fixed, n, direct), func(b *testing.B) {
					ti := newTransInfo().(*transInfo)
					h := enableShared(ti, false)
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						ti.shared.reset()
						h.SetInt(3, "caller")
						h.SetString("sc", "data")
						if direct {
							if !h.AppendForwardSnapshot(snap) {
								b.Fatal("append")
							}
						} else if !h.AppendStringPairs(pairs) {
							for _, p := range pairs {
								h.SetString(p.Key, p.Value)
							}
						}
					}
				})
			}
		}
	}
}

func TestAppendForwardSnapshotHasForwardMetaFastPath(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	arena := make([]byte, 4096)
	if !h.BindArenaRequestBlock(arena) {
		t.Fatal("BindArenaRequestBlock failed")
	}
	h.SetIntPairs([]IntHeaderPair{
		{ID: 3, Value: "caller-svc"},
		{ID: 9, Value: "callee-svc"},
	})
	h.SetString(idlServiceHeaderKey, "MyIDLService")
	if ti.shared.block.hasForwardMeta {
		t.Fatal("expected hasForwardMeta=false before any RPC_PERSIST_/RPC_TRANSIT_ entry")
	}

	snap := forwardSnapshot(3, false)
	if !h.AppendForwardSnapshot(snap) {
		t.Fatal("AppendForwardSnapshot failed on block without forward metadata")
	}
	if !ti.shared.block.hasForwardMeta {
		t.Fatal("expected hasForwardMeta=true after AppendForwardSnapshot")
	}
	// Duplicate snapshot must still fail via conflict scan.
	if h.AppendForwardSnapshot(snap) {
		t.Fatal("expected conflict after AppendForwardSnapshot")
	}

	// Deleting a forward meta entry leaves a tombstone; hasForwardMeta must stay true
	// so R3 conflict detection still prevents duplicate re-insertion.
	conflictKey := snap.Entries()[0].Key
	h.DeleteString(conflictKey)
	if !ti.shared.block.hasForwardMeta {
		t.Fatal("expected hasForwardMeta to remain true after DeleteString tombstone")
	}
	if h.AppendForwardSnapshot(snap) {
		t.Fatal("expected conflict on tombstoned forward meta key")
	}

	// Native append published into header counts must flip hasForwardMeta via sync().
	ti2 := newTransInfo().(*transInfo)
	h2 := enableShared(ti2, false)
	arena2 := make([]byte, 4096)
	if !h2.BindArenaRequestBlock(arena2) {
		t.Fatal("BindArenaRequestBlock 2 failed")
	}
	h2.SetInt(3, "caller-svc")
	_, _ = h2.SealArenaRequestBlock()
	b := &ti2.shared.block
	nativeKey, nativeVal := "RPC_PERSIST_native_probe", "v1"
	keyAt := b.dataEnd
	copy(arena2[keyAt:], nativeKey)
	valAt := keyAt + len(nativeKey)
	copy(arena2[valAt:], nativeVal)
	newEnd := valAt + len(nativeVal)
	newCount := b.count + 1
	entryAt := len(arena2) - newCount*headerBlockEntrySize
	ep := arena2[entryAt : entryAt+headerBlockEntrySize]
	binary.LittleEndian.PutUint16(ep[0:], 2)
	binary.LittleEndian.PutUint32(ep[4:], 0)
	binary.LittleEndian.PutUint32(ep[8:], uint32(keyAt))
	binary.LittleEndian.PutUint32(ep[12:], uint32(len(nativeKey)))
	binary.LittleEndian.PutUint32(ep[16:], uint32(valAt))
	binary.LittleEndian.PutUint32(ep[20:], uint32(len(nativeVal)))
	binary.LittleEndian.PutUint32(arena2[8:], uint32(newEnd))
	binary.LittleEndian.PutUint32(arena2[12:], uint32(newCount))

	ctxConflict := metainfo.WithPersistentValue(context.Background(), "native_probe", "conflict")
	_, snapConflict := metainfo.SnapshotForward(ctxConflict)
	if h2.AppendForwardSnapshot(snapConflict) {
		t.Fatal("expected conflict against native-appended forward metadata")
	}
	if !b.hasForwardMeta {
		t.Fatal("expected sync() on count growth to set hasForwardMeta=true")
	}

	ctxDisjoint := metainfo.WithPersistentValue(context.Background(), "other_key", "ok")
	_, snapDisjoint := metainfo.SnapshotForward(ctxDisjoint)
	if !h2.AppendForwardSnapshot(snapDisjoint) {
		t.Fatal("expected disjoint snapshot append after sync() to succeed")
	}
}
