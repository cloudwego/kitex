package remote

import (
	"net"

	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

// DeferredRPCInfoReset is implemented by transports whose connection runs
// requests strictly serially. The handler hands the per-request RPCInfo reset
// to the connection so it runs on the same worker before the next frame,
// instead of racing the next request from the completion dispatcher.
//
// The reset is passed as its inputs rather than a closure so the common path
// does not allocate a capturing func value per request.
type DeferredRPCInfoReset interface {
	DeferRPCInfoReset(ri rpcinfo.RPCInfo, addr net.Addr, initFn func(rpcinfo.RPCInfo, net.Addr) rpcinfo.RPCInfo)
}
