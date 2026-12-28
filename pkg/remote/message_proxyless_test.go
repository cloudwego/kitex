package remote

import (
	"testing"
	"unsafe"
)

func TestMessageProxylessFlagUsesPadding(t *testing.T) {
	// msgType is int32 and data is pointer-aligned; proxyless must occupy the
	// existing 4-byte hole (120B before unaryCall pointer, 128B with unaryCall).
	if got := unsafe.Sizeof(message{}); got != 128 {
		t.Fatalf("message size = %d, want 128", got)
	}
	if got := unsafe.Offsetof(message{}.data); got != 8 {
		t.Fatalf("data offset = %d, want 8", got)
	}
	if got := unsafe.Offsetof(message{}.proxyless); got != 4 {
		t.Fatalf("proxyless offset = %d, want 4", got)
	}
	msg := &message{}
	if IsProxylessMessage(msg) {
		t.Fatal("zero message must not be proxyless")
	}
	MarkProxylessMessage(msg)
	if !IsProxylessMessage(msg) {
		t.Fatal("MarkProxylessMessage did not set flag")
	}
	msg.zero()
	if IsProxylessMessage(msg) {
		t.Fatal("zero() did not clear proxyless flag")
	}
}

func TestSharedMessageConstructorsMarkProxyless(t *testing.T) {
	ri := reuseSlotRPCInfo()
	shared := NewMessageWithSharedHeaders(nil, ri, Call, Server, true)
	if !IsProxylessMessage(shared) {
		t.Fatal("shared message must be marked proxyless")
	}
	RecycleMessage(shared)

	plain := NewMessageWithSharedHeaders(nil, ri, Call, Server, false)
	if IsProxylessMessage(plain) {
		t.Fatal("non-shared message must not be marked proxyless")
	}
	RecycleMessage(plain)

	legacy := NewMessage(nil, ri, Call, Server)
	if IsProxylessMessage(legacy) {
		t.Fatal("NewMessage must not be marked proxyless")
	}
	RecycleMessage(legacy)

	var slot MessageReuseSlot
	if !slot.Put(NewMessageWithSharedHeaders(nil, ri, Call, Server, true)) {
		t.Fatal("failed to cache shared message")
	}
	reused := slot.Take(nil, ri, Call, Server)
	if reused == nil || !IsProxylessMessage(reused) {
		t.Fatal("reused shared message must be marked proxyless")
	}
	if !slot.Put(reused) {
		t.Fatal("failed to cache reused message")
	}
	slot.Release()
}
