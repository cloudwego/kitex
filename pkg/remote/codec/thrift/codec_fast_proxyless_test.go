package thrift

import (
	"context"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/gopkg/protocol/thrift"
	"github.com/cloudwego/netpoll"

	"github.com/cloudwego/kitex/pkg/remote"
	netpolltrans "github.com/cloudwego/kitex/pkg/remote/trans/netpoll"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

func TestFastMarshalDirectRequiresProxylessMessage(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	msg := &sizeFastMsg{n: 256}
	// Seed the hint through an explicitly allowed direct encode.
	seed := newAckWriter()
	if err := fastMarshal(seed, "size", remote.Reply, 7, msg, true); err != nil {
		t.Fatal(err)
	}
	ri := rpcinfo.NewRPCInfo(nil, rpcinfo.EmptyEndpointInfo(), rpcinfo.NewInvocation("", "size"),
		rpcinfo.NewRPCConfig(), rpcinfo.NewRPCStats())
	codec := &thriftCodec{FastWrite | FastRead}

	plain := remote.NewMessage(msg, ri, remote.Reply, remote.Client)
	defer remote.RecycleMessage(plain)
	before := atomic.LoadInt64(&fastMarshalHits)
	w := netpolltrans.NewReaderWriterByteBuffer(netpoll.NewLinkBuffer(4096))
	if err := codec.Marshal(context.Background(), plain, w); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt64(&fastMarshalHits) != before {
		t.Fatal("non-proxyless message entered fastMarshalDirect")
	}

	proxy := remote.NewMessage(msg, ri, remote.Reply, remote.Client)
	defer remote.RecycleMessage(proxy)
	remote.MarkProxylessMessage(proxy)
	w = netpolltrans.NewReaderWriterByteBuffer(netpoll.NewLinkBuffer(4096))
	if err := codec.Marshal(context.Background(), proxy, w); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt64(&fastMarshalHits) != before+1 {
		t.Fatalf("proxyless message did not enter fastMarshalDirect: hits=%d want=%d", atomic.LoadInt64(&fastMarshalHits), before+1)
	}
}

type panicFastMsg struct{}

func (m *panicFastMsg) BLength() int { return 64 }
func (m *panicFastMsg) FastWriteNocopy([]byte, thrift.NocopyWriter) int {
	panic("custom codec failure")
}
func (m *panicFastMsg) FastRead([]byte) (int, error) { return 0, nil }

type panicNilFastMsg struct{}

func (m *panicNilFastMsg) BLength() int { return 64 }
func (m *panicNilFastMsg) FastWriteNocopy([]byte, thrift.NocopyWriter) int {
	var p *int
	return *p
}
func (m *panicNilFastMsg) FastRead([]byte) (int, error) { return 0, nil }

type sliceBoundsFastMsg struct {
	n int
}

func (m *sliceBoundsFastMsg) BLength() int { return m.n }
func (m *sliceBoundsFastMsg) FastWriteNocopy(buf []byte, _ thrift.NocopyWriter) int {
	if len(buf) < m.n {
		_ = buf[:m.n]
	}
	for i := 0; i < m.n; i++ {
		buf[i] = byte(i)
	}
	return m.n
}
func (m *sliceBoundsFastMsg) FastRead([]byte) (int, error) { return 0, nil }

func TestFastMarshalDirectRethrowsNonBoundsPanic(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	storeFastMarshalHint(reflect.TypeOf(&panicFastMsg{}), 64)
	defer func() {
		if r := recover(); r != "custom codec failure" {
			t.Fatalf("recovered %v, want original panic", r)
		}
		if got := atomic.LoadInt64(&fastMarshalRetries); got != 0 {
			t.Fatalf("non-bounds panic retried %d times, want 0", got)
		}
	}()
	_, _ = marshalFastMsgErr(&panicFastMsg{})
	t.Fatal("expected panic")
}

func TestFastMarshalDirectRethrowsNilDerefPanic(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	storeFastMarshalHint(reflect.TypeOf(&panicNilFastMsg{}), 64)
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic")
		}
		if _, ok := r.(runtime.Error); !ok {
			t.Fatalf("recovered %T %v, want runtime.Error", r, r)
		}
		if got := atomic.LoadInt64(&fastMarshalRetries); got != 0 {
			t.Fatalf("nil deref retried %d times, want 0", got)
		}
	}()
	_, _ = marshalFastMsgErr(&panicNilFastMsg{})
	t.Fatal("expected panic")
}

func TestFastMarshalDirectRecoversBoundsPanics(t *testing.T) {
	setFastMarshalMode(t, true)
	resetFastMarshalHints()
	// index out of range
	storeFastMarshalHint(reflect.TypeOf(&sizeFastMsg{}), 8)
	if _, err := marshalFastMsgErr(&sizeFastMsg{n: 4096}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&fastMarshalRetries); got == 0 {
		t.Fatal("index out of range did not fall back")
	}
	// slice bounds out of range
	resetFastMarshalHints()
	storeFastMarshalHint(reflect.TypeOf(&sliceBoundsFastMsg{}), 8)
	if _, err := marshalFastMsgErr(&sliceBoundsFastMsg{n: 4096}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&fastMarshalRetries); got == 0 {
		t.Fatal("slice bounds out of range did not fall back")
	}
}
