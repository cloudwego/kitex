package remote

import "context"

// RequestContextDecorator wraps the fully-built server request context after
// the meta phase has produced every framework value (RPCInfo, metainfo node,
// trace info, header log context). The returned context must preserve the
// parent chain: Deadline, Done, Err and every unknown or derived key still
// resolve through the original context, while the high-frequency slots become
// O(1) lookups for the packages that read them.
//
// It is configured per server through ServerOption and only applied to native
// Proxyless unary messages.
type RequestContextDecorator func(ctx context.Context) context.Context
