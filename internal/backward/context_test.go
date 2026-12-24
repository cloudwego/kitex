package backward

import (
	"context"
	"reflect"
	"testing"

	"github.com/bytedance/gopkg/cloud/metainfo"
)

func TestPublishSelectedAttempt(t *testing.T) {
	parent := metainfo.WithBackwardValuesInline(context.Background())
	// Exercise unchanged, changed and explicitly empty values in both
	// the inline slots and the overflow map.
	metainfo.SetBackwardValues(parent, "a", "old", "b", "old", "c", "old", "d", "old", "e", "old", "f", "old")
	attempt := Fork(parent)
	metainfo.SetBackwardValues(parent, "a", "new", "e", "new")
	if v, _ := metainfo.RecvBackwardValue(attempt, "e"); v != "old" {
		t.Fatalf("attempt saw a later parent update: %q", v)
	}
	lost := Fork(attempt)
	metainfo.SetBackwardValue(lost, "lost", "stale")
	worker := Fork(attempt)
	metainfo.SetBackwardValues(worker, "b", "", "f", "winner", "g", "")
	Publish(worker)
	metainfo.SetBackwardValue(worker, "late", "stale")
	if v, _ := metainfo.RecvBackwardValue(parent, "f"); v != "old" {
		t.Fatalf("worker published to the outer caller: %q", v)
	}
	Publish(attempt)
	metainfo.SetBackwardValue(attempt, "b", "late")
	want := map[string]string{"a": "new", "b": "", "c": "old", "d": "old", "e": "new", "f": "winner", "g": ""}
	if got := metainfo.RecvAllBackwardValues(parent); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestForkShadowsOnlyReceiver(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = metainfo.WithValue(ctx, "forward", "in")
	ctx = metainfo.WithBackwardValuesToSend(ctx)
	if Fork(ctx) != ctx {
		t.Fatal("allocated without a receiver")
	}
	ctx = metainfo.WithBackwardValues(ctx)
	child := Fork(ctx)
	metainfo.SendBackwardValue(child, "send", "out")
	metainfo.SetBackwardValue(child, "recv", "")
	if v, ok := metainfo.GetValue(child, "forward"); !ok || v != "in" {
		t.Fatal("lost forward metadata")
	}
	if v, ok := metainfo.GetBackwardValueToSend(ctx, "send"); !ok || v != "out" {
		t.Fatal("lost outgoing metadata")
	}
	if _, ok := metainfo.RecvBackwardValue(ctx, "recv"); ok {
		t.Fatal("unselected value leaked")
	}
	Publish(child)
	if v, ok := metainfo.RecvBackwardValue(ctx, "recv"); !ok || v != "" {
		t.Fatal("empty value was dropped")
	}
	cancel()
	if child.Done() != ctx.Done() || child.Err() != context.Canceled {
		t.Fatal("lost parent cancellation")
	}
}

func TestForkInlineAllocations(t *testing.T) {
	empty := context.Background()
	if got := testing.AllocsPerRun(100, func() { Publish(Fork(empty)) }); got != 0 {
		t.Fatalf("allocated without a receiver: %v", got)
	}
	ctx := metainfo.WithBackwardValuesInline(empty)
	metainfo.SetBackwardValue(ctx, "seed", "caller")
	// Alternate values so each measured call publishes a change, even
	// after AllocsPerRun has warmed up the receiver.
	value, next := "one", "two"
	got := testing.AllocsPerRun(100, func() {
		child := Fork(ctx)
		metainfo.SetBackwardValue(child, "new", value)
		Publish(child)
		value, next = next, value
	})
	if got > 1 {
		t.Fatalf("Fork and Publish allocated %v times, want at most one allocation", got)
	}
}

func TestPublishConcurrentSiblings(t *testing.T) {
	parent := metainfo.WithBackwardValues(context.Background())
	metainfo.SetBackwardValues(parent, "a", "0", "b", "0", "c", "0", "d", "0", "e", "0", "f", "0")
	first, second := Fork(parent), Fork(parent)
	metainfo.SetBackwardValues(first, "a", "1", "e", "1")
	metainfo.SetBackwardValues(second, "b", "2", "f", "2")
	done := make(chan struct{})
	go func() {
		Publish(first)
		close(done)
	}()
	Publish(second)
	<-done
	want := map[string]string{"a": "1", "b": "2", "c": "0", "d": "0", "e": "1", "f": "2"}
	if got := metainfo.RecvAllBackwardValues(parent); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
