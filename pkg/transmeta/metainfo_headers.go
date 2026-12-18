package transmeta

import (
	"context"

	"github.com/bytedance/gopkg/cloud/metainfo"

	"github.com/cloudwego/kitex/pkg/remote"
)

// readMetaInfoDirect builds metainfo from the block's active entries without an
// intermediate pair slice or a second prefix classification. It reports false
// when no entry matched: the block coalesces duplicate keys, and the pair/map
// fallbacks apply the same prefix and empty-value rules, so they cannot add an
// entry this scan did not see. The entry strings borrow the shared block (the
// node is request-scoped, like the wire-owned substrings the cloning path
// returned), so the scan allocates nothing and never copies the wire section.
func readMetaInfoDirect(ctx context.Context, h remote.HeaderAccess) (context.Context, bool) {
	var small [64]metainfo.Entry
	entries := h.AppendMetaEntriesBorrowed(small[:0])
	if len(entries) == 0 {
		return ctx, false
	}
	return metainfo.SetServerMetaInfoFromEntries(ctx, entries), true
}

func mergeMetaString(msg remote.Message, kvs map[string]string) {
	h := remote.Headers(msg)
	if h.SharedFields() {
		if len(kvs) == 0 {
			return
		}
		// Forward metainfo keys are new to this message and are not fixed-slot
		// keys, so append them in one batch instead of doing a linear find for
		// every key. AppendStringPairs is atomic; when it rejects the batch
		// (special/fixed keys, capacity) fall back to the updating path.
		pairs := make([]remote.HeaderPair, 0, len(kvs))
		for k, v := range kvs {
			pairs = append(pairs, remote.HeaderPair{Key: k, Value: v})
		}
		if h.AppendStringPairs(pairs) {
			return
		}
		h.MergeString(kvs)
	} else {
		msg.TransInfo().PutTransStrInfo(kvs)
	}
}

// mergeMetaStringSnapshot writes the backward values without building an
// intermediate map; each entry goes through the same SetString path.
func mergeMetaStringSnapshot(msg remote.Message, snap *metainfo.BackwardValuesToSendSnapshot) {
	h := remote.Headers(msg)
	if !h.SharedFields() {
		kvs := make(map[string]string, snap.Len())
		snap.Range(func(k, v string) bool { kvs[k] = v; return true })
		msg.TransInfo().PutTransStrInfo(kvs)
		return
	}
	snap.Range(func(k, v string) bool {
		h.SetString(k, v)
		return true
	})
}
