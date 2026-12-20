package remote

// FusedBeginInfo is delivered by a transport that already parsed the TTHeader
// key/value section into a governed native block and ran ingress BEGIN.
// Block aliases the connection slot and is valid until the request releases
// its frame lease.
type FusedBeginInfo struct {
	Block          []byte
	HeaderInfoSize int
	HeaderFlags    uint16
	SeqID          int32
	TotalLen       int
	ProtocolID     uint8
	Status         int32
	ChangedFields  uint32
	// Result aliases the request slot's 128-byte result; the decoder copies it
	// once into the pooled UnaryCall state.
	Result             *[128]byte
	ShortKeys          uint64
	MetaMask           uint64
	MetaMaskExt        [3]uint64
	MetaMaskValid      bool
	MetaMaskExtValid   bool
	IDLServiceEntry    uint32
	IDLServiceEntrySet bool
	MethodChanged      bool
	PayloadOffset      int
}

// FusedTTHeader is implemented by read buffers whose transport ran the fused
// RX+BEGIN path. The decoder binds the final block instead of parsing the
// wire header again.
type FusedTTHeader interface {
	VerifiedTTHeader
	FusedTTHeader() (FusedBeginInfo, bool)
}

// BindFusedRequestBlock adopts a governed native request block on a message
// that uses shared headers. The block layout and head are native-owned.
func BindFusedRequestBlock(msg Message, block []byte, infoSize int, shortKeys, metaMask uint64,
	metaMaskExt [3]uint64, metaMaskValid, metaMaskExtValid bool,
	idlServiceEntry int, idlServiceEntryValid bool) bool {
	if msg == nil {
		return false
	}
	ti, ok := msg.TransInfo().(*transInfo)
	if !ok || ti.shared == nil {
		return false
	}
	return ti.shared.bindNative(block, infoSize, shortKeys, metaMask, metaMaskExt,
		metaMaskValid, metaMaskExtValid, idlServiceEntry, idlServiceEntryValid)
}

// FusedBeginState carries the native BEGIN result from the decoder to the
// unary lifecycle. A nil value means the ordinary decode + ServerBegin path.
type FusedBeginState struct {
	Status        int32
	ChangedFields uint32
	Result        [128]byte
	MethodChanged bool
}
