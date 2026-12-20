package remote

import (
	"context"
	"encoding/binary"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

func appendWireString(dst []byte, value string) []byte {
	return append(binary.BigEndian.AppendUint16(dst, uint16(len(value))), value...)
}

func testWireInfo(count int) []byte {
	info := []byte{byte(ttheader.ProtocolIDThriftBinary), 0, byte(ttheader.InfoIDIntKeyValue), 0, 4}
	for _, id := range []uint16{3, 6, 9, 16} {
		info = appendWireString(binary.BigEndian.AppendUint16(info, id), "int-val")
	}
	info = append(info, byte(ttheader.InfoIDKeyValue))
	info = binary.BigEndian.AppendUint16(info, uint16(count))
	known := []string{"sc", "RPC_PERSIST_SERVICE_LEVEL", "RPC_TRANSIT_secondary-acl-token"}
	for i := 0; i < count; i++ {
		key := fmt.Sprintf("RPC_PERSIST_sia_hdr_%03d", i)
		if i < len(known) {
			key = known[i]
		}
		info = appendWireString(appendWireString(info, key), strings.Repeat(string(rune('a'+i%26)), 70))
	}
	return info
}

func testWireFrame(info []byte) []byte {
	headerSize := (len(info) + 3) &^ 3
	frame := make([]byte, ttheader.TTHeaderMetaSize+headerSize+3)
	binary.BigEndian.PutUint32(frame, uint32(len(frame)-4))
	binary.BigEndian.PutUint32(frame[4:], ttheader.TTHeaderMagic|uint32(ttheader.HeaderFlagSupportOutOfOrder))
	binary.BigEndian.PutUint32(frame[8:], 27)
	binary.BigEndian.PutUint16(frame[12:], uint16(headerSize/4))
	copy(frame[ttheader.TTHeaderMetaSize:], info)
	return frame
}

type wireObservation struct {
	param    ttheader.DecodeParam
	err      string
	read     int
	shared   bool
	entries  []nativeBlockEntry
	slots    [headerBlockSlotCount]int
	metadata [headerBlockMetadataSize]string
	ints     map[uint16]string
	strs     map[string]string
}

type testBlockReader struct{ bufiox.Reader }

func (r testBlockReader) ReadBinaryFull(dst []byte) (bool, error) {
	b, err := r.Next(len(dst))
	if err == nil {
		copy(dst, b)
	}
	return true, err
}

func observeWireHeader(t *testing.T, frame []byte, prepare func(HeaderAccess)) wireObservation {
	t.Helper()
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	if prepare != nil {
		prepare(h)
	}
	wire := append([]byte(nil), frame...)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	param, err := h.DecodeTTHeader(context.Background(), r)
	o := wireObservation{param: param, read: r.ReadLen(), shared: h.SharedFields()}
	if err != nil {
		o.err = err.Error()
	}
	r.Release(nil)
	for i := range wire {
		wire[i] = 0
	}
	if o.shared {
		data, _ := h.NativeBlock()
		o.entries = nativeBlockEntries(data)
		for i := range o.slots {
			o.slots[i] = nativeBlockSlot(data, i)
		}
		for i := range o.metadata {
			o.metadata[i] = nativeBlockMetadata(h, i)
		}
	} else {
		o.ints, o.strs = snapshotHeaderMaps(h)
	}
	if ti.sharedBuffer != nil && ti.sharedBuffer.block.pins != nil {
		ti.sharedBuffer.block.pins.release()
	}
	return o
}

// observeWireDecode drives one gopkg decoder directly so the whole-section
// block path can be compared with the per-entry path on the same wire.
func observeWireDecode(t *testing.T, frame []byte, block, response bool, prepare func(HeaderAccess)) wireObservation {
	t.Helper()
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, response)
	if prepare != nil {
		prepare(h)
	}
	wire := append([]byte(nil), frame...)
	r := testBlockReader{bufiox.NewBytesReader(wire)}
	var (
		param ttheader.DecodeParam
		err   error
	)
	if block {
		param, err = ttheader.DecodeToBlock(context.Background(), r, ti)
	} else {
		param, err = ttheader.DecodeTo(context.Background(), r, ti)
	}
	o := wireObservation{param: param, read: r.ReadLen(), shared: h.SharedFields()}
	if err != nil {
		o.err = err.Error()
	}
	r.Release(nil)
	for i := range wire {
		wire[i] = 0
	}
	data, _ := h.NativeBlock()
	o.entries = nativeBlockEntries(data)
	for i := range o.slots {
		o.slots[i] = nativeBlockSlot(data, i)
	}
	for i := range o.metadata {
		o.metadata[i] = nativeBlockMetadata(h, i)
	}
	if ti.sharedBuffer != nil && ti.sharedBuffer.block.pins != nil {
		ti.sharedBuffer.block.pins.release()
	}
	return o
}

// DecodeToBlock is the default request path. Keep the per-entry decoder as
// the reference and compare results, cursors and error text on the same wire.
func TestTTHeaderDecodeToBlockEquivalence(t *testing.T) {
	compare := func(t *testing.T, frame []byte, response bool, prepare func(HeaderAccess)) {
		t.Helper()
		want := observeWireDecode(t, frame, false, response, prepare)
		if got := observeWireDecode(t, frame, true, response, prepare); !reflect.DeepEqual(got, want) {
			t.Fatalf("different observations for %d bytes: got %+v; want %+v", len(frame), got, want)
		}
	}
	mixed := testWireInfo(35)
	small := testWireInfo(4)
	acl := appendWireString(append(append([]byte(nil), mixed...), byte(ttheader.InfoIDACLToken)), "token")
	withI32 := func(info []byte) []byte {
		ret := append(append([]byte(nil), info...), byte(ttheader.InfoIDIntKeyValue), 0, 4)
		for _, id := range []uint16{32, 160, 65535, 32} {
			ret = appendWireString(binary.BigEndian.AppendUint16(ret, id), fmt.Sprint(len(ret)))
		}
		return ret
	}
	both := withI32(acl)
	dup := append(append([]byte(nil), both...), byte(ttheader.InfoIDKeyValue), 0, 3)
	dup = appendWireString(appendWireString(dup, ttheader.GDPRToken), "last")
	dup = appendWireString(appendWireString(dup, ""), "")
	dup = appendWireString(appendWireString(dup, "sc"), "second")
	collide := append(append([]byte(nil), small...), byte(ttheader.InfoIDKeyValue), 0, 3)
	first, second := "wire-collision-0", ""
	for i := 1; second == ""; i++ {
		key := fmt.Sprintf("wire-collision-%d", i)
		if headerStrHash(first)&(wireBlockStrSlots-1) == headerStrHash(key)&(wireBlockStrSlots-1) {
			second = key
		}
	}
	for _, key := range []string{first, second, first} {
		collide = appendWireString(appendWireString(collide, key), fmt.Sprint(len(collide)))
	}
	bad := append(append([]byte(nil), both...), byte(ttheader.InfoIDKeyValue), 0, 1, 255, 255)
	for _, c := range []struct {
		name string
		info []byte
	}{
		{"small", small}, {"large", mixed}, {"pair-limit", testWireInfo(wireBlockMaxPairs - 4)}, {"above-pair-limit", testWireInfo(wireBlockMaxPairs - 3)},
		{"above-byte-limit", testWireInfo(100)}, {"collision", collide}, {"high-ids", withI32(mixed)}, {"acl", acl},
		{"id-then-acl", appendWireString(append(withI32(mixed), byte(ttheader.InfoIDACLToken)), "token")}, {"acl-then-id", both},
		{"late-duplicates", dup}, {"bad-after-acl", bad}, {"unknown-group", []byte{0, 0, 255}},
	} {
		t.Run(c.name, func(t *testing.T) { compare(t, testWireFrame(c.info), false, nil) })
		t.Run("response/"+c.name, func(t *testing.T) { compare(t, testWireFrame(c.info), true, nil) })
	}
	// Exercise the original error text and input cursor both when the outer
	// header is truncated and when a field inside a complete header is truncated.
	frame := testWireFrame(small)
	for end := 0; end < len(frame); end++ {
		compare(t, frame[:end], false, nil)
		compare(t, frame[:end], true, nil)
	}
	for end := 2; end < len(small); end++ {
		compare(t, testWireFrame(small[:end]), false, nil)
		compare(t, testWireFrame(small[:end]), true, nil)
	}
	compare(t, testWireFrame(mixed), false, func(h HeaderAccess) { h.SetNativeMetadata(1, "prior-metadata") })
	compare(t, testWireFrame(mixed), true, func(h HeaderAccess) { h.SetNativeMetadata(1, "prior-metadata") })
	compare(t, testWireFrame(bad), false, func(h HeaderAccess) { h.SetString("existing", "prior-entry") })
	compare(t, testWireFrame(bad), true, func(h HeaderAccess) { h.SetString("existing", "prior-entry") })
}

// TestTTHeaderResponseBlockKinds proves the whole-section decoder stores the
// response kinds and leaves the request metadata slots empty.
func TestTTHeaderResponseBlockKinds(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, true)
	defer func() { ti.sharedBuffer.block.pins.release() }()
	if !ti.DecodeHeaderBlock(testWireInfo(4), 2) {
		t.Fatal("response whole-section decode rejected")
	}
	var sawStr, sawInt bool
	for i := 0; i < ti.shared.block.count; i++ {
		switch binary.LittleEndian.Uint16(ti.shared.entry(i)) {
		case 4:
			sawStr = true
		case 10:
			sawInt = true
		default:
			t.Fatalf("entry %d has non-response kind %d", i, binary.LittleEndian.Uint16(ti.shared.entry(i)))
		}
	}
	if !sawStr || !sawInt {
		t.Fatalf("response kinds missing: str=%t int=%t", sawStr, sawInt)
	}
	for i := 0; i < headerBlockMetadataSize; i++ {
		if value := nativeBlockMetadata(h, i); value != "" {
			t.Fatalf("response metadata slot %d was written: %q", i, value)
		}
	}
	if h.String("sc") == "" {
		t.Fatal("response string header missing")
	}
	if _, ok := h.IntValue(3); !ok {
		t.Fatal("response int header missing")
	}
}

func TestTTHeaderWireBlockAdmission(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	info := testWireInfo(35)
	if !ti.DecodeHeaderBlock(info, 2) {
		t.Fatal("valid common header fell back")
	}
	for i := range info {
		info[i] = 0
	}
	if h.String("sc") != strings.Repeat("a", 70) {
		t.Fatal("block retained reader bytes")
	}
	h.SetString("sc", "after-governance")
	h.DeleteString("RPC_PERSIST_sia_hdr_005")
	if h.String("sc") != "after-governance" || h.String("RPC_PERSIST_sia_hdr_005") != "" {
		t.Fatal("mutation after block decode")
	}
	if ti.DecodeHeaderBlock(testWireInfo(4), 2) {
		t.Fatal("overwrote initialized header")
	}
	ti.shared.reset()
	if ti.DecodeHeaderBlock(testWireInfo(wireBlockMaxPairs-3), 2) || ti.shared.block.used {
		t.Fatal("partial header after count fallback")
	}
	if ti.DecodeHeaderBlock(testWireInfo(250), 2) || ti.shared.block.used {
		t.Fatal("partial header after size fallback")
	}
	h.SetNativeMetadata(1, "prior")
	if ti.DecodeHeaderBlock(testWireInfo(4), 2) || nativeBlockMetadata(h, 1) != "prior" {
		t.Fatal("overwrote existing metadata")
	}
	enableShared(ti, true)
	if !ti.DecodeHeaderBlock(testWireInfo(4), 2) {
		t.Fatal("response whole-section decode rejected")
	}
	ti.sharedBuffer.block.pins.release()
}

func TestShortKeyFilterVisibility(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	defer func() { ti.sharedBuffer.block.pins.release() }()
	info := []byte{0, 0, byte(ttheader.InfoIDKeyValue), 0, 2}
	for _, key := range []string{"abc", "long-key-before-native"} {
		info = appendWireString(appendWireString(info, key), "value")
	}
	if !ti.DecodeHeaderBlock(info, 2) || !ti.shared.block.shortKeysKnown {
		t.Fatal("expected completed index")
	}
	// Middle bytes do not enter the bit. A colliding key must still miss.
	if h.String("abc") != "value" || h.String("axc") != "" || h.String("isn") != "" {
		t.Fatal("incorrect wire key lookup")
	}
	h.SetString("rip", "added")
	if h.String("rip") != "added" {
		t.Fatal("missed Go insertion")
	}
	h.DeleteString("rip")
	if _, ok := h.StringValue("rip"); ok {
		t.Fatal("missed tombstone")
	}
	if _, _ = h.NativeBlock(); !ti.shared.block.shortKeysKnown {
		t.Fatal("writable native access dropped the short-key index")
	}
	// The native block is append-only: a new key arrives as a new entry and
	// the next sync folds it into the bitmap. In-place key rewrites are not
	// part of the native contract. TestNativeBlockSyncAddsShortKeysForNativeEntries
	// covers the append visibility.
	ti.shared.reset()
	if ti.DecodeHeaderBlock(info[:len(info)-1], 2) || ti.shared.block.shortKeysKnown {
		t.Fatal("published a partial index on replay")
	}
}

func BenchmarkTTHeaderDirectoryLookup(b *testing.B) {
	ti := newTransInfo().(*transInfo)
	enableShared(ti, false)
	if !ti.DecodeHeaderBlock(testWireInfo(49), 2) {
		b.Fatal("expected wire decode")
	}
	defer ti.sharedBuffer.block.pins.release()
	for _, query := range []struct {
		name string
		key  string
		hit  bool
	}{
		{"short-absent", "isn", false},
		{"same-length-absent", "RPC_PERSIST_sia_hdr_099", false},
		{"last-present", "RPC_PERSIST_sia_hdr_048", true},
		{"fixed-present", "sc", true},
	} {
		b.Run(query.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if hit := ti.shared.find(false, 0, query.key) != nil; hit != query.hit {
					b.Fatalf("lookup %q: hit=%t", query.key, hit)
				}
			}
		})
	}
}

func BenchmarkTTHeaderWireBlock(b *testing.B) {
	for _, n := range []int{4, 35, 55} {
		wire := testWireFrame(testWireInfo(n))
		{
			b.Run(fmt.Sprintf("str%d", n), func(b *testing.B) {
				ti := newTransInfo().(*transInfo)
				h := enableShared(ti, false)
				defer func() { ti.sharedBuffer.block.pins.release() }()
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					ti.shared.reset()
					r := bufiox.NewBytesReader(wire)
					if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
						b.Fatal(err)
					}
					if data, _ := h.NativeBlock(); len(data) == 0 {
						b.Fatal("empty block")
					}
					r.Release(nil)
				}
			})
		}
	}
}

// wireInfoWithPadding builds one string group whose last value is padded, so
// testWireInfoCompact builds a large header with short keys/values so the
// 80/200/256-pair cases stay inside the 16 KiB wire-block limit.
func testWireInfoCompact(intCount, strCount int) []byte {
	info := []byte{byte(ttheader.ProtocolIDThriftBinary), 0, byte(ttheader.InfoIDIntKeyValue)}
	info = binary.BigEndian.AppendUint16(info, uint16(intCount))
	fixed := []uint16{3, 4, 5, 6, 7, 8, 9, 10, 11, 14, 16, 19, 25, 40}
	for i := 0; i < intCount; i++ {
		id := uint16(40 + i)
		if i < len(fixed) {
			id = fixed[i]
		}
		value := fmt.Sprintf("i%02d", i)
		if i == intCount-2 {
			id, value = 9, "first-method"
		}
		if i == intCount-1 {
			id, value = 9, "GetImpr"
		}
		info = appendWireString(binary.BigEndian.AppendUint16(info, id), value)
	}
	info = append(info, byte(ttheader.InfoIDKeyValue))
	info = binary.BigEndian.AppendUint16(info, uint16(strCount))
	for i := 0; i < strCount; i++ {
		key := fmt.Sprintf("k%03d", i)
		value := fmt.Sprintf("v%03d", i)
		if i == strCount-2 {
			key, value = "dup", "first"
		}
		if i == strCount-1 {
			key, value = "dup", "last"
		}
		info = appendWireString(appendWireString(info, key), value)
	}
	return info
}

func TestTTHeaderWireBlockLargePairCounts(t *testing.T) {
	compare := func(t *testing.T, frame []byte, response bool) wireObservation {
		t.Helper()
		want := observeWireDecode(t, frame, false, response, nil)
		got := observeWireDecode(t, frame, true, response, nil)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("different observations for %d bytes", len(frame))
		}
		return got
	}
	for _, tc := range []struct {
		name     string
		ints     int
		strs     int
		accepted bool
	}{
		{"80-pairs", 15, 65, true},
		{"200-pairs", 15, 185, true},
		{"256-pairs", 15, 241, true},
		{"257-pairs", 15, 242, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := testWireInfoCompact(tc.ints, tc.strs)
			if len(info) > wireBlockMaxInfo {
				t.Fatalf("info = %d bytes, exceeds limit %d", len(info), wireBlockMaxInfo)
			}
			ti := newTransInfo().(*transInfo)
			h := enableShared(ti, false)
			if ok := ti.DecodeHeaderBlock(info, 2); ok != tc.accepted {
				t.Fatalf("DecodeHeaderBlock = %v, want %v", ok, tc.accepted)
			}
			if tc.accepted {
				if got := h.String("dup"); got != "last" {
					t.Fatalf("dup = %q, want last", got)
				}
				if got, ok := h.IntValue(9); !ok || got != "GetImpr" {
					t.Fatalf("int 9 = %q, %v", got, ok)
				}
				if ti.shared.block.count != tc.ints+tc.strs-3 {
					t.Fatalf("entry count = %d, want %d", ti.shared.block.count, tc.ints+tc.strs-3)
				}
				ti.shared.reset()
			}
			compare(t, testWireFrame(info), false)
			compare(t, testWireFrame(info), true)
		})
	}
}

// wireInfoWithPadding builds one string group whose last value is padded, so
// the caller can hit the exact 16 KiB fast-path limit.
func wireInfoWithPadding(pairs, pad int) []byte {
	info := []byte{byte(ttheader.ProtocolIDThriftBinary), 0, byte(ttheader.InfoIDKeyValue)}
	info = binary.BigEndian.AppendUint16(info, uint16(pairs))
	for i := 0; i < pairs; i++ {
		key := fmt.Sprintf("RPC_PERSIST_pad_%04d", i)
		value := strings.Repeat("v", 70)
		if i == pairs-1 {
			value = strings.Repeat("v", 70+pad)
		}
		info = appendWireString(appendWireString(info, key), value)
	}
	return info
}

func TestTTHeaderWireBlockSizeBoundary(t *testing.T) {
	const limit = wireBlockMaxInfo
	base := wireInfoWithPadding(80, 0)
	pad := limit - len(base)
	if pad < 0 {
		t.Fatalf("base info already exceeds the limit: %d", len(base))
	}
	exact := wireInfoWithPadding(80, pad)
	if len(exact) != limit {
		t.Fatalf("exact info = %d bytes, want %d", len(exact), limit)
	}
	// Exactly 16 KiB stays on the bounded block decoder; one byte more takes
	// the generic decoder. Both must produce the same headers.
	compare := func(frame []byte, response bool) {
		t.Helper()
		want := observeWireDecode(t, frame, false, response, nil)
		if got := observeWireDecode(t, frame, true, response, nil); !reflect.DeepEqual(got, want) {
			t.Fatalf("different observations for %d bytes: got %+v; want %+v", len(frame), got, want)
		}
	}
	compare(testWireFrame(exact), false)
	compare(testWireFrame(exact), true)
	over := wireInfoWithPadding(80, pad+1)
	if len(over) <= limit {
		t.Fatalf("over info = %d bytes, want > %d", len(over), limit)
	}
	compare(testWireFrame(over), false)
	compare(testWireFrame(over), true)
}
