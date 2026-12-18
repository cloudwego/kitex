package codec

import (
	"context"

	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/transport"
)

func (c *defaultCodec) PrepareUnaryWire(_ context.Context, msg remote.Message, call *remote.UnaryCall) error {
	// TODO: Provide payload bytes only when capture requests them.
	tp := msg.RPCInfo().Config().TransportProtocol()
	wire := remote.UnaryWire{
		Framed:      tp&transport.Framed != 0,
		SeqID:       msg.RPCInfo().Invocation().SeqID(),
		ProtocolID:  uint16(getProtocolID(msg.RPCInfo().Config().PayloadCodec())),
		Flags:       uint16(getFlags(msg)),
		MessageType: uint32(msg.MessageType()),
	}
	// Write prepares the response wire and Encode calls this again for the
	// same message. The role check and config reads cannot change in between,
	// so an identical wire skips the duplicate work.
	if msg.RPCRole() == remote.Client {
		if call.RequestWirePrepared && call.RequestWire == wire && call.RequestWireProtocol == tp {
			return nil
		}
	} else if call.ResponseWirePrepared && call.ResponseWire == wire && call.ResponseWireProtocol == tp {
		return nil
	}
	if err := remote.CheckUnaryLifecycleRole(msg.RPCInfo(), msg.RPCRole()); err != nil {
		return err
	}
	if msg.RPCRole() == remote.Client {
		call.RequestWire = wire
		call.RequestWireProtocol = tp
		call.RequestWirePrepared = true
	} else {
		call.ResponseWire = wire
		call.ResponseWireProtocol = tp
		call.ResponseWirePrepared = true
	}
	return nil
}
