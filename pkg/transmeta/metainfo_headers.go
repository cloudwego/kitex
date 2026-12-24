package transmeta

import (
	"context"

	"github.com/cloudwego/kitex/pkg/remote"
)

// readMetaInfoDirect builds metainfo from the block's active entries without an
// intermediate pair slice or a second prefix classification. It reports false
// when no entry matched: the block coalesces duplicate keys, and the pair/map
// fallbacks apply the same prefix and empty-value rules, so they cannot add an
// entry this scan did not see. The returned context may outlive the message, so
// the keys and values must be owned rather than borrowing the reusable block.
func readMetaInfoDirect(ctx context.Context, h remote.HeaderAccess) (context.Context, bool) {
	return h.ReadServerMetaInfo(ctx)
}
