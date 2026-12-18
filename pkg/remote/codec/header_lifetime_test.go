package codec

import (
	"testing"

	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/transmeta"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

func TestTTHeaderPeerAddrLifetime(t *testing.T) {
	ri := rpcinfo.NewRPCInfo(rpcinfo.NewEndpointInfo("", "", nil, nil), nil,
		rpcinfo.NewInvocation("", ""), rpcinfo.NewRPCConfig(), nil)
	m := remote.NewMessageWithSharedHeaders(nil, ri, remote.Call, remote.Server, true)
	remote.Headers(m).SetString(transmeta.HeaderTransRemoteAddr, "10.0.0.1:88")
	fillBasicInfoOfTTHeader(m)
	addr := ri.From().Address()
	if addr == nil || addr.String() != "10.0.0.1:88" {
		t.Fatal("bad initial addr", addr)
	}
	var slot remote.MessageReuseSlot
	if !slot.Put(m) {
		t.Fatal("put")
	}
	m2 := slot.Take(nil, ri, remote.Call, remote.Server)
	defer remote.RecycleMessage(m2)
	remote.Headers(m2).SetString(transmeta.HeaderTransRemoteAddr, "10.0.0.2:88")
	if addr.String() != "10.0.0.1:88" {
		t.Errorf("previous peer address is now %s", addr.String())
	}
}
