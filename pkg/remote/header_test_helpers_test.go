package remote

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

func primaryTestWire(t testing.TB, ints map[uint16]string, strs map[string]string) []byte {
	t.Helper()
	var wire []byte
	out := bufiox.NewBytesWriter(&wire)
	field, err := ttheader.Encode(context.Background(), ttheader.EncodeParam{ProtocolID: ttheader.ProtocolIDThriftBinary, IntInfo: ints, StrInfo: strs}, out)
	if err != nil {
		t.Fatal(err)
	}
	if err = out.Flush(); err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(field, uint32(len(wire)-4))
	return wire
}

func enableShared(ti *transInfo, response bool) HeaderAccess {
	if ti.sharedBuffer == nil {
		ti.sharedBuffer = new(sharedFields)
	}
	ti.shared = ti.sharedBuffer
	ti.shared.response = response
	if response {
		ti.shared.block.initial = headerBlockInitialSize
	} else {
		ti.shared.block.initial = headerBlockRequestInitialSize
	}
	ti.shared.reset()
	return AccessHeaders(ti)
}

func accessLen(h HeaderAccess) int {
	count := 0
	h.RangeInt(func(uint16, string) bool { count++; return true })
	h.RangeString(func(string, string) bool { count++; return true })
	return count
}
