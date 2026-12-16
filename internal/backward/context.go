// Package backward isolates the response metadata of concurrent or retried
// calls. Only the selected attempt may update the caller's receiver.
package backward

import (
	"context"

	"github.com/bytedance/gopkg/cloud/metainfo"
)

// Fork preserves the caller's values and isolates writes until selection.
func Fork(ctx context.Context) context.Context {
	return metainfo.ForkBackwardValues(ctx)
}

// Publish merges only the selected attempt into its immediate parent.
func Publish(ctx context.Context) {
	metainfo.PublishBackwardValues(ctx)
}
