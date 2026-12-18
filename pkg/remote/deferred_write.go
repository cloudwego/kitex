package remote

import (
	"context"
	"net"
)

// DeferredWriteCompleter completes a governed reply after the transport has
// reported the real write result. Transports call it with the state they
// stored at FlushDeferredWrite time, so the server handler does not allocate a
// per-request closure on the normal write path.
type DeferredWriteCompleter interface {
	CompleteDeferredWrite(ctx context.Context, conn net.Conn, call *UnaryCall, writeErr error)
}
