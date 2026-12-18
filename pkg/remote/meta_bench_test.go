package remote

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

func benchMetaWire(b *testing.B) []byte {
	b.Helper()
	strs := map[string]string{"K_plain": "not-metainfo"}
	for i := 0; i < 35; i++ {
		strs[fmt.Sprintf("%ssia_context_%03d", metainfo.PrefixPersistent, i)] = fmt.Sprintf("value-%03d", i)
	}
	var wire []byte
	out := bufiox.NewBytesWriter(&wire)
	field, err := ttheader.Encode(context.Background(), ttheader.EncodeParam{ProtocolID: ttheader.ProtocolIDThriftBinary, StrInfo: strs}, out)
	if err != nil {
		b.Fatal(err)
	}
	if err = out.Flush(); err != nil {
		b.Fatal(err)
	}
	binary.BigEndian.PutUint32(field, uint32(len(wire)-4))
	return wire
}

// benchMetaPerRequest re-decodes a fresh block each iteration, so the wire-owned
// section is materialized (or not) exactly once per simulated request.
func benchMetaPerRequest(b *testing.B, borrowed bool) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	wire := benchMetaWire(b)
	var small [40]metainfo.Entry
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ti.shared.reset()
		r := testBlockReader{bufiox.NewBytesReader(wire)}
		if _, err := h.DecodeTTHeader(context.Background(), r); err != nil {
			b.Fatal(err)
		}
		r.Release(nil)
		if borrowed {
			_ = h.AppendMetaEntriesBorrowed(small[:0])
		} else {
			_ = h.AppendMetaEntries(small[:0])
		}
	}
}

func BenchmarkPerRequestOwned(b *testing.B)    { benchMetaPerRequest(b, false) }
func BenchmarkPerRequestBorrowed(b *testing.B) { benchMetaPerRequest(b, true) }
