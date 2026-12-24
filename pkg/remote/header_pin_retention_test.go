//go:build go1.24

package remote_test

import (
	"runtime"
	"testing"
	"weak"

	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

func TestSharedHeaderPinRetentionBounded(t *testing.T) {
	ri := rpcinfo.NewRPCInfo(nil, nil, rpcinfo.NewInvocation("", ""), rpcinfo.NewRPCConfig(), nil)
	newMsg := func() remote.Message {
		return remote.NewMessageWithSharedHeaders(nil, ri, remote.Call, remote.Server, true)
	}
	orig := newMsg()
	defer remote.RecycleMessage(orig)
	remote.Headers(orig).SetString("a", "value")
	buf, _ := remote.Headers(orig).NativeBlock()
	native := append([]byte(nil), buf...)
	var slot remote.MessageReuseSlot
	defer slot.Release()
	m := newMsg()
	var refs []weak.Pointer[byte]
	for i := 0; i < 64; i++ {
		remote.Headers(m).SetString("k", "data")
		b, pinned := remote.Headers(m).NativeBlock()
		if !pinned {
			t.Fatal("not pinned")
		}
		refs = append(refs, weak.Make(&b[0]))
		if !slot.Put(m) {
			t.Fatal("put")
		}
		m = slot.Take(nil, ri, remote.Call, remote.Server)
		if !remote.BindFusedRequestBlock(m, native, 0, 0, 0, [3]uint64{}, false, false, -1, false) {
			t.Fatal("bind")
		}
		if !slot.Put(m) {
			t.Fatal("put")
		}
		m = slot.Take(nil, ri, remote.Call, remote.Server)
	}
	defer remote.RecycleMessage(m)
	count := func() int {
		runtime.GC()
		runtime.GC()
		live := 0
		for _, p := range refs {
			if p.Value() != nil {
				live++
			}
		}
		return live
	}
	alive := count()
	if !remote.Headers(m).BindArenaRequestBlock(make([]byte, 8192)) {
		t.Fatal("arena")
	}
	control := count()
	if alive > 1 {
		t.Errorf("old Go request blocks live after recycle=%d/%d, after explicit release by BindArenaRequestBlock=%d",
			alive, len(refs), control)
	}
	runtime.KeepAlive(m)
}
