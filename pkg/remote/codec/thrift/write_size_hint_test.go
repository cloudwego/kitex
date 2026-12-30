package thrift

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

type hintAckWriter struct {
	remote.ByteBuffer
	buf         []byte
	wl          int
	sizeHint    int
	firstCap    int
	extraAllocs int
	lastHint    int
}

func (w *hintAckWriter) reset() {
	w.buf = nil
	w.wl = 0
	w.sizeHint = 0
	w.firstCap = 0
	w.extraAllocs = 0
	w.lastHint = 0
}

func (w *hintAckWriter) SetWriteSizeHint(n int) {
	if n > 0 {
		w.sizeHint = n
		w.lastHint = n
	} else {
		w.sizeHint = 0
	}
}

func (w *hintAckWriter) FastMarshalDirectSafe() {}

func (w *hintAckWriter) DirectFreeCap() int {
	if w.firstCap > 0 {
		if rem := w.firstCap - w.wl; rem > 0 {
			return rem
		}
		return 0
	}
	if w.sizeHint > 0 {
		return w.sizeHint
	}
	return 16 << 10
}

func (w *hintAckWriter) Malloc(n int) ([]byte, error) {
	if w.firstCap == 0 {
		need := n
		if w.sizeHint > 0 {
			need += w.sizeHint
			w.sizeHint = 0
		}
		if need < 16<<10 {
			need = 16 << 10
		}
		w.firstCap = need
		w.buf = make([]byte, need)
	} else if w.wl+n > w.firstCap {
		w.extraAllocs++
		grow := make([]byte, w.wl+n)
		copy(grow, w.buf[:w.wl])
		w.buf = grow
		w.firstCap = len(grow)
	}
	p := w.buf[w.wl : w.wl+n]
	w.wl += n
	return p, nil
}

func (w *hintAckWriter) MallocAck(n int) error {
	w.wl = n
	return nil
}

func (w *hintAckWriter) WrittenLen() int { return w.wl }

func (w *hintAckWriter) WriteDirect(p []byte, remainCap int) error {
	// Match writeBuffer.WriteDirect: do not subtract remainCap from WrittenLen.
	// MallocAck trims the unused reservation tail afterwards.
	w.wl += len(p)
	return nil
}

func (w *hintAckWriter) WriteBinary(p []byte) (int, error) {
	dst, err := w.Malloc(len(p))
	if err != nil {
		return 0, err
	}
	return copy(dst, p), nil
}

type directStringFastMsg struct {
	s string
}

func (m *directStringFastMsg) BLength() int {
	return 3 + 4 + len(m.s) + 1
}

func (m *directStringFastMsg) FastWriteNocopy(buf []byte, w thrift.NocopyWriter) int {
	off := thrift.Binary.WriteFieldBegin(buf, thrift.STRING, 1)
	off += thrift.Binary.WriteStringNocopy(buf[off:], w, m.s)
	off += thrift.Binary.WriteFieldStop(buf[off:])
	return off
}

func (m *directStringFastMsg) FastRead([]byte) (int, error) { return 0, nil }

type frugalHintStruct struct {
	Body string `frugal:"1,default,string"`
}

func makeHintTestMessage(data interface{}, pc remote.PayloadCodec, tp transport.Protocol) remote.Message {
	cfg := rpcinfo.NewRPCConfig()
	mcfg := rpcinfo.AsMutableRPCConfig(cfg)
	_ = mcfg.SetTransportProtocol(tp)
	mcfg.SetPayloadCodec(serviceinfo.Thrift)
	ri := rpcinfo.NewRPCInfo(nil, nil, rpcinfo.NewInvocation("TestSvc", "Echo"), cfg, rpcinfo.NewRPCStats())
	msg := remote.NewMessage(data, ri, remote.Reply, remote.Server)
	msg.SetPayloadCodec(pc)
	remote.MarkProxylessMessage(msg)
	return msg
}

func TestEncodeMetaAndPayloadWriteSizeHint(t *testing.T) {
	setFastMarshalMode(t, true)
	dc := codec.NewDefaultCodec().(interface {
		EncodeMetaAndPayload(context.Context, remote.Message, remote.ByteBuffer, remote.MetaEncoder) error
	})
	me := dc.(remote.MetaEncoder)
	ctx := context.Background()

	t.Run("fastcodec_inline_80k_single_block_on_second_encode", func(t *testing.T) {
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		msg := makeHintTestMessage(&sizeFastMsg{n: 80 << 10}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		// First encode populates fastMarshalTable.
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("first encode: %v", err)
		}
		// Second encode must supply >= 80 KiB hint before TTHeader Malloc so it stays in 1 block.
		w.reset()
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("second encode: %v", err)
		}
		if w.lastHint < 80<<10 {
			t.Fatalf("lastHint = %d, want >= %d", w.lastHint, 80<<10)
		}
		if w.extraAllocs != 0 {
			t.Fatalf("extraAllocs = %d, want 0 (single contiguous block)", w.extraAllocs)
		}
	})

	t.Run("fastcodec_direct_16k_string_keeps_small_hint", func(t *testing.T) {
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		msg := makeHintTestMessage(&directStringFastMsg{s: strings.Repeat("a", 16<<10)}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("first encode: %v", err)
		}
		w.reset()
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("second encode: %v", err)
		}
		if w.lastHint >= 1024 {
			t.Fatalf("WriteDirect 16 KiB string inflated hint to %d, want < 1024", w.lastHint)
		}
	})

	t.Run("frugal_80k_records_hint_for_second_encode", func(t *testing.T) {
		resetFastMarshalHints()
		pc := NewThriftCodecWithConfig(FrugalWrite | FrugalRead)
		msg := makeHintTestMessage(&frugalHintStruct{Body: strings.Repeat("b", 80<<10)}, pc, transport.TTHeaderFramed)
		w := &hintAckWriter{}
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("first encode: %v", err)
		}
		w.reset()
		if err := dc.EncodeMetaAndPayload(ctx, msg, w, me); err != nil {
			t.Fatalf("second encode: %v", err)
		}
		if w.lastHint < 80<<10 {
			t.Fatalf("frugal lastHint = %d, want >= %d", w.lastHint, 80<<10)
		}
		if w.extraAllocs != 0 {
			t.Fatalf("frugal extraAllocs = %d, want 0", w.extraAllocs)
		}
	})

	t.Run("fastmarshal_exact_fallback_records_hint", func(t *testing.T) {
		resetFastMarshalHints()
		prev := fastMarshalDirectEnabled
		fastMarshalDirectEnabled = false
		defer func() { fastMarshalDirectEnabled = prev }()
		pc := NewThriftCodecWithConfig(FastWrite | FastRead)
		w := newAckWriter()
		if err := fastMarshal(w, "Echo", remote.Reply, 1, &sizeFastMsg{n: 80 << 10}, true); err != nil {
			t.Fatalf("fastMarshal exact: %v", err)
		}
		msg := makeHintTestMessage(&sizeFastMsg{n: 80 << 10}, pc, transport.TTHeaderFramed)
		got := pc.(interface{ PayloadWriteSizeHint(remote.Message) int }).PayloadWriteSizeHint(msg)
		if got < 80<<10 {
			t.Fatalf("PayloadWriteSizeHint after exact fallback = %d, want >= %d", got, 80<<10)
		}
	})
}
