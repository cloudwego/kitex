package transmeta_test

import (
	"context"
	"testing"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/pkg/transmeta"
)

func lifetimeReviewMsg() (remote.Message, rpcinfo.RPCInfo) {
	cfg := rpcinfo.NewRPCConfig()
	rpcinfo.AsMutableRPCConfig(cfg).SetPayloadCodec(serviceinfo.Thrift)
	ri := rpcinfo.NewRPCInfo(nil, nil, rpcinfo.NewInvocation("", ""), cfg, nil)
	return remote.NewMessageWithSharedHeaders(nil, ri, remote.Call, remote.Server, true), ri
}

func TestMetainfoContextOwnsValues(t *testing.T) {
	m, ri := lifetimeReviewMsg()
	remote.Headers(m).SetString("RPC_PERSIST_trace", "first!")
	ctx, err := transmeta.MetainfoServerHandler.ReadMeta(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := metainfo.GetPersistentValue(ctx, "trace")
	if !ok || v != "first!" {
		t.Fatalf("initial %q", v)
	}
	var slot remote.MessageReuseSlot
	if !slot.Put(m) {
		t.Fatal("put")
	}
	m2 := slot.Take(nil, ri, remote.Call, remote.Server)
	defer remote.RecycleMessage(m2)
	remote.Headers(m2).SetString("RPC_PERSIST_trace", "second")
	again, _ := metainfo.GetPersistentValue(ctx, "trace")
	if v != "first!" || again != "first!" {
		t.Errorf("first value is now %q, first ctx now returns %q", v, again)
	}
}

func TestMetainfoAppendKeepsExistingBits(t *testing.T) {
	for _, how := range []string{"viaGo", "viaNative"} {
		t.Run(how, func(t *testing.T) {
			m, _ := lifetimeReviewMsg()
			defer remote.RecycleMessage(m)
			h := remote.Headers(m)
			h.SetString("ordinary", "xyz")
			h.SetString("RPC_PERSIST_trace", "first!")
			if got := h.AppendMetaEntries(nil); len(got) != 1 {
				t.Fatalf("initial: %v", got)
			}
			if how == "viaGo" {
				h.SetString("another", "123")
			} else {
				data, _ := h.NativeBlock()
				m2, _ := lifetimeReviewMsg()
				defer remote.RecycleMessage(m2)
				if !remote.BindFusedRequestBlock(m2, data, 0, 0, 2, [3]uint64{}, true, false, -1, false) {
					t.Fatal("bind")
				}
				remote.Headers(m2).SetString("another", "123")
			}
			got := h.AppendMetaEntries(nil)
			ctx, _ := transmeta.MetainfoServerHandler.ReadMeta(context.Background(), m)
			v, _ := metainfo.GetPersistentValue(ctx, "trace")
			if len(got) != 1 || v != "first!" {
				t.Errorf("raw header=%q, entries=%v, ctx=%q", h.String("RPC_PERSIST_trace"), got, v)
			}
		})
	}
}
