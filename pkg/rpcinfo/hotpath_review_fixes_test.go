package rpcinfo

import (
	"testing"

	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/pkg/stats"
)

func TestRPCStatsResetSetLevelStaysClean(t *testing.T) {
	st := NewRPCStats()
	ms := AsMutableRPCStats(st)
	r := st.(*rpcStats)

	ms.SetLevel(stats.LevelDetailed)
	st.Record(nil, stats.RPCStart, stats.StatusInfo, "start")
	if !r.dirty.Load() {
		t.Fatal("expected dirty=true after Record")
	}
	ms.Reset()
	if r.dirty.Load() {
		t.Fatal("expected dirty=false after Reset")
	}
	if r.Level() != stats.LevelDisabled {
		t.Fatalf("expected LevelDisabled after Reset, got %v", r.Level())
	}
	ms.SetLevel(stats.LevelDetailed)
	if r.dirty.Load() {
		t.Fatal("SetLevel must not re-dirty rpcStats and defeat double-Reset skip")
	}
	ms.Reset()
	if r.Level() != stats.LevelDisabled || r.dirty.Load() {
		t.Fatalf("expected level=0 dirty=false after second Reset, got level=%v dirty=%v", r.Level(), r.dirty.Load())
	}
}

func TestInvocationSetExtraServiceInfoReconcile(t *testing.T) {
	ink := NewInvocation("svc", "m")
	svc := &serviceinfo.ServiceInfo{ServiceName: "svc"}

	// Non-ServiceInfo -> nil must clear the map fallback.
	ink.SetExtra(InvocationServiceInfoKey, "non-svc")
	if got := ink.Extra(InvocationServiceInfoKey); got != "non-svc" {
		t.Fatalf("got %v, want non-svc", got)
	}
	ink.SetExtra(InvocationServiceInfoKey, nil)
	if got := ink.Extra(InvocationServiceInfoKey); got != nil {
		t.Fatalf("expected nil after clearing non-svc, got %v", got)
	}

	// ServiceInfo -> non-ServiceInfo must clear the dedicated svcInfo slot.
	ink.SetExtra(InvocationServiceInfoKey, svc)
	if got := ink.Extra(InvocationServiceInfoKey); got != svc {
		t.Fatalf("got %v, want svc", got)
	}
	ink.SetExtra(InvocationServiceInfoKey, "override")
	if got := ink.Extra(InvocationServiceInfoKey); got != "override" {
		t.Fatalf("got %v, want override", got)
	}

	// Non-ServiceInfo -> ServiceInfo must clear the map fallback so later nil returns nil.
	ink.SetExtra(InvocationServiceInfoKey, svc)
	ink.SetExtra(InvocationServiceInfoKey, nil)
	if got := ink.Extra(InvocationServiceInfoKey); got != nil {
		t.Fatalf("expected nil after svc->nil, got %v", got)
	}

	// Typed nil ServiceInfo must preserve typed nil instead of untyped nil.
	var typedNil *serviceinfo.ServiceInfo
	ink.SetExtra(InvocationServiceInfoKey, typedNil)
	got := ink.Extra(InvocationServiceInfoKey)
	gotSvc, ok := got.(*serviceinfo.ServiceInfo)
	if !ok || gotSvc != nil {
		t.Fatalf("expected typed nil *ServiceInfo, got %#v (ok=%v)", got, ok)
	}

	ink.Reset()
	if got := ink.Extra(InvocationServiceInfoKey); got != nil {
		t.Fatalf("expected nil after Reset, got %#v", got)
	}
}
