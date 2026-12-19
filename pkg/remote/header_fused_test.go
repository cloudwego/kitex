package remote

import (
	"strings"
	"testing"

	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
)

func fusedTestMessage() Message {
	cfg := rpcinfo.NewRPCConfig()
	rpcinfo.AsMutableRPCConfig(cfg).SetPayloadCodec(serviceinfo.Thrift)
	ri := rpcinfo.NewRPCInfo(nil, nil, rpcinfo.NewInvocation("", ""), cfg, nil)
	return NewMessageWithSharedHeaders(nil, ri, Call, Server, true)
}

// TestBindFusedRequestBlockReadsNativeLayout binds a block produced by the Go
// decoder into a fresh message as if it were the native connection block and
// verifies that every read path sees the same values without a re-decode.
func TestBindFusedRequestBlockReadsNativeLayout(t *testing.T) {
	info := testWireInfo(5)
	ti := &transInfo{sharedBuffer: new(sharedFields)}
	ti.shared = ti.sharedBuffer
	ti.shared.block.initial = headerBlockRequestInitialSize
	if !ti.DecodeHeaderBlock(info, 2) {
		t.Fatal("decode")
	}
	native := make([]byte, len(ti.shared.block.data))
	copy(native, ti.shared.block.data)

	msg := fusedTestMessage()
	if !BindFusedRequestBlock(msg, native, len(info), ti.shared.block.shortKeys,
		ti.shared.block.metaMask, ti.shared.block.metaMaskExt,
		ti.shared.block.metaMaskValid, ti.shared.block.metaMaskExtValid, -1, false) {
		t.Fatal("bind")
	}
	h := Headers(msg)
	if v, ok := h.IntValue(9); !ok || v != "int-val" {
		t.Fatalf("int 9 = %q, %v", v, ok)
	}
	if v, ok := h.StringValue("sc"); !ok || !strings.HasPrefix(v, "a") {
		t.Fatalf("string sc = %q, %v", v, ok)
	}
	if got, want := accessLen(h), accessLen(AccessHeaders(ti)); got != want {
		t.Fatalf("entry count = %d, want %d", got, want)
	}
	block, pinned := h.NativeBlock()
	if len(block) != len(native) || &block[0] != &native[0] || !pinned {
		t.Fatalf("NativeBlock did not return the native block (pinned=%v)", pinned)
	}
	// Recycle must detach without clearing the native bytes.
	RecycleMessage(msg)
	if native[0] == 0 && native[1] == 0 && native[2] == 0 && native[3] == 0 {
		t.Fatal("recycle cleared the native block head")
	}
}

// TestFusedBlockGovernanceVisibility covers the block-level semantics the
// fused path must preserve: deleted entries, present-empty values, unknown
// custom keys, ACL token and metainfo visibility.
func TestFusedBlockGovernanceVisibility(t *testing.T) {
	info := testWireInfo(1)
	ti := &transInfo{sharedBuffer: new(sharedFields)}
	ti.shared = ti.sharedBuffer
	ti.shared.block.initial = headerBlockRequestInitialSize
	if !ti.DecodeHeaderBlock(info, 2) {
		t.Fatal("decode")
	}
	native := make([]byte, len(ti.shared.block.data))
	copy(native, ti.shared.block.data)
	msg := fusedTestMessage()
	defer RecycleMessage(msg)
	if !BindFusedRequestBlock(msg, native, len(info), ti.shared.block.shortKeys,
		ti.shared.block.metaMask, ti.shared.block.metaMaskExt,
		ti.shared.block.metaMaskValid, ti.shared.block.metaMaskExtValid, -1, false) {
		t.Fatal("bind")
	}
	h := Headers(msg)
	// A present empty value differs from a missing key.
	h.SetString("empty-key", "")
	if v, ok := h.StringValue("empty-key"); !ok || v != "" {
		t.Fatalf("empty value = %q, %v", v, ok)
	}
	if _, ok := h.StringValue("missing-key"); ok {
		t.Fatal("missing key reported present")
	}
	// An unknown custom key added by governance stays visible.
	h.SetString("x-custom", "value")
	if v, ok := h.StringValue("x-custom"); !ok || v != "value" {
		t.Fatalf("custom = %q, %v", v, ok)
	}
	// Deleted integer entries are absent.
	h.DeleteInt(9)
	if _, ok := h.IntValue(9); ok {
		t.Fatal("deleted int 9 reported present")
	}
	// A metainfo entry remains visible to the extraction path.
	h.SetString("RPC_PERSIST_probe", "persist")
	entries := h.appendMetaEntries(nil, false)
	found := false
	for _, e := range entries {
		if e.Key == "probe" && e.Value == "persist" {
			found = true
		}
	}
	if !found {
		t.Fatalf("metainfo entry missing: %+v", entries)
	}
}

// TestFusedBlockDetachesBeforeAppend forces a journal-style append larger than
// the native capacity. The block must be copied into Go storage before it
// grows; the native slot memory must stay untouched.
func TestFusedBlockDetachesBeforeAppend(t *testing.T) {
	info := testWireInfo(1)
	ti := &transInfo{sharedBuffer: new(sharedFields)}
	ti.shared = ti.sharedBuffer
	ti.shared.block.initial = headerBlockRequestInitialSize
	if !ti.DecodeHeaderBlock(info, 2) {
		t.Fatal("decode")
	}
	native := make([]byte, len(ti.shared.block.data))
	copy(native, ti.shared.block.data)
	snapshot := string(native)

	msg := fusedTestMessage()
	defer RecycleMessage(msg)
	if !BindFusedRequestBlock(msg, native, len(info), ti.shared.block.shortKeys,
		ti.shared.block.metaMask, ti.shared.block.metaMaskExt,
		ti.shared.block.metaMaskValid, ti.shared.block.metaMaskExtValid, -1, false) {
		t.Fatal("bind")
	}
	h := Headers(msg)
	big := strings.Repeat("v", len(native))
	h.SetString("RPC_PERSIST_journal", big)
	block, _ := h.NativeBlock()
	if &block[0] == &native[0] {
		t.Fatal("append grew the native block in place")
	}
	if string(native) != snapshot {
		t.Fatal("append wrote into the native slot memory")
	}
	if v, ok := h.StringValue("RPC_PERSIST_journal"); !ok || v != big {
		t.Fatalf("journal entry = %d bytes, %v", len(v), ok)
	}
}
