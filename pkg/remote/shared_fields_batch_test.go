package remote

import (
	"bytes"
	"context"
	"encoding/binary"
	"reflect"
	"strconv"
	"testing"

	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

const (
	requestStringKind = 2
	requestIntKind    = 3
)

func encodeEntriesWire(t *testing.T, entries []ttheader.HeaderEntry, ints, strs int) []byte {
	t.Helper()
	var wire []byte
	out := bufiox.NewBytesWriter(&wire)
	field, err := ttheader.EncodeEntries(context.Background(), ttheader.EncodeParam{
		ProtocolID: ttheader.ProtocolIDThriftBinary,
	}, ttheader.HeaderEntries{
		Entries: entries, IntCount: ints, StrCount: strs,
		StringKind: requestStringKind, IntKind: requestIntKind,
	}, out)
	if err != nil {
		t.Fatal(err)
	}
	if err = out.Flush(); err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(field, uint32(len(wire)-4))
	return wire
}

func intEntry(id uint16, value string) ttheader.HeaderEntry {
	return ttheader.HeaderEntry{Kind: requestIntKind, ID: id, Value: value}
}

func stringEntry(key, value string) ttheader.HeaderEntry {
	return ttheader.HeaderEntry{Kind: requestStringKind, Key: key, Value: value}
}

// The batch sink must preserve fixed int slots, dynamic ids, empty values and
// last-wins duplicate keys, and must produce the same wire on re-encode.
func TestSharedFieldsIntBatchFixedDynamicDuplicate(t *testing.T) {
	entries := []ttheader.HeaderEntry{
		intEntry(3, "caller"),
		intEntry(9, "first"),
		intEntry(9, "second"),
		intEntry(65535, "extension"),
		intEntry(11, ""),
		stringEntry("opaque", "value"),
	}
	wire := encodeEntriesWire(t, entries, 5, 1)

	ti := newTransInfo().(*transInfo)
	h := AccessHeaders(ti)
	ti.shared = &sharedFields{}
	if _, err := h.DecodeTTHeader(context.Background(), bufiox.NewBytesReader(wire)); err != nil {
		t.Fatal(err)
	}
	if got := h.Int(3); got != "caller" {
		t.Fatalf("fixed id 3: %q", got)
	}
	if got := h.Int(9); got != "second" {
		t.Fatalf("duplicate id 9: %q", got)
	}
	if got := h.Int(65535); got != "extension" {
		t.Fatalf("dynamic id: %q", got)
	}
	if got, ok := h.IntValue(11); !ok || got != "" {
		t.Fatalf("empty value: %q %v", got, ok)
	}
	if got := h.String("opaque"); got != "value" {
		t.Fatalf("string header: %q", got)
	}
	wantInts := map[uint16]string{3: "caller", 9: "second", 65535: "extension", 11: ""}
	wantStrs := map[string]string{"opaque": "value"}
	gotInts, gotStrs := snapshotHeaderMaps(h)
	if !reflect.DeepEqual(gotInts, wantInts) || !reflect.DeepEqual(gotStrs, wantStrs) {
		t.Fatalf("decoded headers: %+v %+v", gotInts, gotStrs)
	}

	// Deletion after a batch decode must disappear from the re-encoded wire.
	h.DeleteInt(9)
	var out []byte
	w := bufiox.NewBytesWriter(&out)
	size, err := h.EncodeTTHeader(context.Background(), ttheader.EncodeParam{
		ProtocolID: ttheader.ProtocolIDThriftBinary,
	}, w)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.Flush(); err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(size, uint32(len(out)-4))
	decoded, err := ttheader.Decode(context.Background(), bufiox.NewBytesReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded.IntInfo[9]; ok {
		t.Fatal("deleted id survived re-encode")
	}
	if decoded.IntInfo[3] != "caller" || decoded.IntInfo[65535] != "extension" {
		t.Fatalf("re-encoded ints: %+v", decoded.IntInfo)
	}
}

// A value larger than the native block and TTHeader field limits is rejected.
func TestSharedFieldsIntBatchCapacityLimit(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	ti.BeginIntBatch()
	ti.AddIntRaw(3, []byte("caller"))
	defer func() {
		if r := recover(); r != sharedHeaderFull || !h.SharedFields() || ti.intInfo != nil || ti.strInfo != nil {
			t.Fatalf("oversize value panic = %v, shared = %v", r, h.SharedFields())
		}
	}()
	ti.AddIntRaw(9, bytes.Repeat([]byte("x"), (16<<20)+1))
}

// A truncated batch must not leave partial values behind.
func TestSharedFieldsIntBatchMalformed(t *testing.T) {
	wire := encodeEntriesWire(t, []ttheader.HeaderEntry{
		intEntry(3, "caller"),
		intEntry(9, "Echo"),
		stringEntry("opaque", "value"),
	}, 2, 1)
	broken := wire[:len(wire)-2]

	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	if _, err := h.DecodeTTHeader(context.Background(), bufiox.NewBytesReader(broken)); err == nil {
		t.Fatal("expected decode error")
	}
	if got, ok := h.IntValue(3); ok {
		t.Fatalf("partial int survived failed decode: %q", got)
	}
	if got, ok := h.StringValue("opaque"); ok {
		t.Fatalf("partial string survived failed decode: %q", got)
	}
	if !h.SharedFields() || ti.intInfo != nil || ti.strInfo != nil || accessLen(h) != 0 {
		t.Fatal("failed decode kept partial fields or allocated a map")
	}
}

// A clean batch decode and re-encode must be byte-identical for the header
// bytes (the total length field is patched by the caller).
func TestSharedFieldsIntBatchWireBytes(t *testing.T) {
	entries := []ttheader.HeaderEntry{
		intEntry(3, "caller"),
		intEntry(9, "Echo"),
		intEntry(65535, "extension"),
		stringEntry("opaque", "value"),
	}
	wire := encodeEntriesWire(t, entries, 3, 1)

	ti := newTransInfo().(*transInfo)
	h := AccessHeaders(ti)
	ti.shared = &sharedFields{}
	if _, err := h.DecodeTTHeader(context.Background(), bufiox.NewBytesReader(wire)); err != nil {
		t.Fatal(err)
	}
	var out []byte
	w := bufiox.NewBytesWriter(&out)
	size, err := h.EncodeTTHeader(context.Background(), ttheader.EncodeParam{
		ProtocolID: ttheader.ProtocolIDThriftBinary,
	}, w)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.Flush(); err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(size, uint32(len(out)-4))
	if !bytes.Equal(wire, out) {
		t.Fatalf("wire mismatch\nwant %x\n got %x", wire, out)
	}
}

func TestSharedFieldsStrBatchPerEntryDecode(t *testing.T) {
	entries := make([]ttheader.HeaderEntry, 0, 44)
	for i := 0; i < 40; i++ {
		entries = append(entries, stringEntry("k"+strconv.Itoa(i), "v"+strconv.Itoa(i)))
	}
	entries = append(entries,
		stringEntry("dup", "first"),
		stringEntry("dup", "last"),
		stringEntry("empty", ""),
		stringEntry("RPC_PERSIST_probe", "p"),
	)
	wire := encodeEntriesWire(t, entries, 0, len(entries))

	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	// A pre-existing entry forces the per-entry DecodeTo sink path instead of
	// the whole-section DecodeHeaderBlock fast path.
	h.SetString("pre", "x")
	if _, err := h.DecodeTTHeader(context.Background(), bufiox.NewBytesReader(wire)); err != nil {
		t.Fatal(err)
	}
	if ti.shared.strIndex != nil {
		t.Fatal("strIndex survived decode")
	}
	for i := 0; i < 40; i++ {
		if got := h.String("k" + strconv.Itoa(i)); got != "v"+strconv.Itoa(i) {
			t.Fatalf("k%d = %q", i, got)
		}
	}
	if got := h.String("dup"); got != "last" {
		t.Fatalf("dup = %q, want last", got)
	}
	if got, ok := h.StringValue("empty"); !ok || got != "" {
		t.Fatalf("empty = %q, %v", got, ok)
	}
	if got := h.String("pre"); got != "x" {
		t.Fatalf("pre = %q", got)
	}
	if got := h.String("RPC_PERSIST_probe"); got != "p" {
		t.Fatalf("probe = %q", got)
	}
}
