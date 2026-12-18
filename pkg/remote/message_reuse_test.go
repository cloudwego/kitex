package remote

import (
	"sync"
	"testing"

	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
)

func reuseSlotRPCInfo() rpcinfo.RPCInfo {
	cfg := rpcinfo.NewRPCConfig()
	rpcinfo.AsMutableRPCConfig(cfg).SetPayloadCodec(serviceinfo.Thrift)
	return rpcinfo.NewRPCInfo(nil, nil, rpcinfo.NewInvocation("svc", "method"), cfg, rpcinfo.NewRPCStats())
}

// TestMessageReuseSlotConcurrentPutTake exercises the atomic single-slot
// exchange with competing producers and consumers; run with -race and verify
// every message is either cached, borrowed, or recycled exactly once.
func TestMessageReuseSlotConcurrentPutTake(t *testing.T) {
	ri := reuseSlotRPCInfo()
	var slot MessageReuseSlot
	const workers = 4
	const iterations = 5000
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if msg := slot.Take(nil, ri, Call, Server); msg != nil {
					if !slot.Put(msg) {
						msg.Recycle()
					}
					continue
				}
				msg := NewMessageWithSharedHeaders(nil, ri, Call, Server, true)
				if !slot.Put(msg) {
					msg.Recycle()
				}
			}
		}()
	}
	wg.Wait()
	slot.Release()
	if msg := slot.Take(nil, ri, Call, Server); msg != nil {
		t.Fatal("slot not empty after Release")
	}
}
