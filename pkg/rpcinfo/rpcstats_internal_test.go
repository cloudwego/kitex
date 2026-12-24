package rpcinfo

import (
	"testing"

	"github.com/cloudwego/kitex/pkg/stats"
)

func TestResetClearsCopiedFlag(t *testing.T) {
	st := NewRPCStats()
	AsMutableRPCStats(st).SetLevel(stats.LevelDetailed)
	st.Record(nil, stats.RPCStart, stats.StatusInfo, "start")
	copied := st.CopyForRetry()
	internal, ok := copied.(*rpcStats)
	if !ok {
		t.Fatal("CopyForRetry did not return *rpcStats")
	}
	if !internal.copied {
		t.Fatal("copied flag not set by CopyForRetry")
	}
	AsMutableRPCStats(copied).Reset()
	if internal.copied {
		t.Fatal("Reset did not clear copied flag")
	}
}
