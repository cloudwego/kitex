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

func TestSharedFieldsRoundTripAndOwnership(t *testing.T) {
	for _, response := range []bool{false, true} {
		ti := newTransInfo().(*transInfo)
		h := enableShared(ti, response)
		if ti.shared == nil || ti.intInfo != nil || ti.strInfo != nil {
			t.Fatal("shared mode allocated maps")
		}
		ints := map[uint16]string{3: "caller", 9: "Echo", 65535: "extension"}
		strs := map[string]string{"opaque": "binary\x00value", ttheader.GDPRToken: "token"}
		wire := primaryTestWire(t, ints, strs)
		if _, err := h.DecodeTTHeader(context.Background(), bufiox.NewBytesReader(wire)); err != nil {
			t.Fatal(err)
		}
		// Reader storage and future message blocks can be reused independently.
		for i := range wire {
			wire[i] = 0xff
		}
		saved := h.Int(3)
		h.SetInt(3, "new-caller")
		h.DeleteInt(9)
		h.SetInt(11, "")
		h.SetString("added", "extra")
		ints[3] = "new-caller"
		delete(ints, 9)
		ints[11] = ""
		strs["added"] = "extra"
		var out []byte
		w := bufiox.NewBytesWriter(&out)
		size, err := h.EncodeTTHeader(context.Background(), ttheader.EncodeParam{}, w)
		if err != nil {
			t.Fatal(err)
		}
		if err = w.Flush(); err != nil {
			t.Fatal(err)
		}
		binary.BigEndian.PutUint32(size, uint32(len(out)-4))
		decoded, err := ttheader.Decode(context.Background(), bufiox.NewBytesReader(out))
		if err != nil || !reflect.DeepEqual(decoded.IntInfo, ints) || !reflect.DeepEqual(decoded.StrInfo, strs) {
			t.Fatalf("wire mismatch: %v %+v", err, decoded)
		}
		a, b := snapshotHeaderMaps(h)
		if !reflect.DeepEqual(a, ints) || !reflect.DeepEqual(b, strs) {
			t.Fatal("materialized maps differ")
		}
		ti.zero()
		h = enableShared(ti, response)
		h.SetString("reuse", strings.Repeat("z", 8192))
		if saved != "caller" {
			t.Fatal("saved Go string changed after recycle")
		}
	}
}

func TestSharedFieldsReadsNativeWrites(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	h.SetInt(6, "default")
	data, _ := h.NativeBlock()
	index := binary.LittleEndian.Uint16(data[headerBlockSlots+12:])
	entry := data[len(data)-int(index)*headerBlockEntrySize:]
	end := binary.LittleEndian.Uint32(data[8:])
	copy(data[end:], "gray")
	binary.LittleEndian.PutUint32(entry[16:], end)
	binary.LittleEndian.PutUint32(entry[20:], 4)
	binary.LittleEndian.PutUint32(data[8:], end+4)
	if got := h.Int(6); got != "gray" {
		t.Fatalf("Native change invisible: %q", got)
	}
	h.SetInt(9, "AfterNative")
	if got := h.Int(6); got != "gray" {
		t.Fatal("Go write discarded Native change")
	}
	h.DeleteInt(6)
	if _, ok := h.IntValue(6); ok {
		t.Fatal("deletion invisible")
	}
}

func TestSharedFieldsBatchAppend(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	values := make(map[string]string, 128)
	for i := 0; i < 128; i++ {
		values[fmt.Sprintf("bench-extra-%03d", i)] = "value"
	}
	if !h.MergeStringNew(values) {
		t.Fatal("batch append failed")
	}
	for key, want := range values {
		if got, ok := h.StringValue(key); !ok || got != want {
			t.Fatalf("dynamic key %q: %q %v", key, got, ok)
		}
	}
	h.SetString("bench-extra-000", "updated")
	if got, _ := h.StringValue("bench-extra-000"); got != "updated" {
		t.Fatalf("update after batch: %q", got)
	}
	h.DeleteString("bench-extra-001")
	if _, ok := h.StringValue("bench-extra-001"); ok {
		t.Fatal("delete after batch failed")
	}
	ti.zero()
	h = enableShared(ti, false)
	h.SetString("bench-extra-000", "again")
	if got, ok := h.StringValue("bench-extra-000"); !ok || got != "again" {
		t.Fatalf("after reset: %q %v", got, ok)
	}
}

func TestSharedFieldsAppendStringPairs(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	pairs := make([]HeaderPair, 128)
	for i := range pairs {
		pairs[i] = HeaderPair{Key: fmt.Sprintf("bench-extra-%03d", i), Value: "value"}
	}
	if !h.AppendStringPairs(pairs) {
		t.Fatal("batch append failed")
	}
	for _, pair := range pairs {
		if got, ok := h.StringValue(pair.Key); !ok || got != pair.Value {
			t.Fatalf("dynamic key %q: %q %v", pair.Key, got, ok)
		}
	}
}

// A duplicate wire header must resolve to the last occurrence. The native
// response block keeps both entries in wire order (the C++ side marks the old
// one deleted, but a block written by an older native library may not), so the
// linear scan has to walk backwards instead of returning the first match.
func TestSharedFieldsDuplicateStringKeyLastWins(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, true)
	h.SetString("biz-status", "0")
	data, _ := h.NativeBlock()
	strKind, _ := ti.shared.kinds()

	capacity := int(binary.LittleEndian.Uint32(data[4:]))
	count := int(binary.LittleEndian.Uint32(data[12:]))
	end := int(binary.LittleEndian.Uint32(data[8:]))
	key, val := "biz-status", "731"
	keyAt := end
	end += copy(data[keyAt:], key)
	valAt := end
	end += copy(data[valAt:], val)
	binary.LittleEndian.PutUint32(data[8:], uint32(end))
	binary.LittleEndian.PutUint32(data[12:], uint32(count+1))

	entryAt := capacity - (count+1)*headerBlockEntrySize
	p := data[entryAt : entryAt+headerBlockEntrySize]
	binary.LittleEndian.PutUint16(p[0:], strKind)
	binary.LittleEndian.PutUint16(p[2:], 0)
	binary.LittleEndian.PutUint32(p[4:], 0)
	binary.LittleEndian.PutUint32(p[8:], uint32(keyAt))
	binary.LittleEndian.PutUint32(p[12:], uint32(len(key)))
	binary.LittleEndian.PutUint32(p[16:], uint32(valAt))
	binary.LittleEndian.PutUint32(p[20:], uint32(len(val)))

	if got := h.String("biz-status"); got != "731" {
		t.Fatalf("duplicate header = %q, want last value 731", got)
	}
}
