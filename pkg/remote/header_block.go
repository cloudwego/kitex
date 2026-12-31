package remote

import (
	"encoding/binary"
	"strings"

	"github.com/bytedance/gopkg/cloud/metainfo"
)

const idlServiceHeaderKey = "isn"

const (
	headerBlockVersion        = 0x35424d54
	headerBlockHeadSize       = 320
	headerBlockEntrySize      = 24
	headerBlockMetadata       = 16
	headerBlockMetadataFields = 18
	headerBlockMetadataSize   = headerBlockMetadataFields + 1
	headerBlockSlots          = 168
	headerBlockIntSlots       = 32
	headerBlockBaseSlotLimit  = 50
	headerBlockSlotCount      = 76
	headerBlockInitialSize    = 1024
	// A request header block usually carries ~45 entries plus metadata and
	// the native fallback area; starting at 8 KiB avoids the 1->2->4->8 KiB
	// grow/re-pin sequence on the first request.
	headerBlockRequestInitialSize = 8 << 10
	headerBlockRetainedSize       = 64 << 10
	headerBlockMaxSize            = 1 << 30
	headerBlockMaxEntries         = 65535
)

var headerBlockZero [headerBlockHeadSize]byte

type headerBlock struct {
	data     []byte
	dataEnd  int
	count    int
	used     bool
	grown    bool
	external bool
	// initial is the first allocation size for this block kind. Zero keeps
	// headerBlockInitialSize.
	initial        int
	pins           *headerBlockPins
	shortKeysKnown bool
	shortKeys      uint64
	// shortKeysBefore is the entry count when the block was last handed to
	// the native writer; sync() adds the native-appended keys in
	// [shortKeysBefore, count) to shortKeys instead of invalidating it.
	shortKeysBefore  int
	shortKeysPending bool
	// metaMask marks the entries whose key carries a metainfo prefix. The
	// base word is valid while count <= 64; metaMaskExt covers entries
	// 64..255 and is valid while count <= 256 when metaMaskExtValid is set.
	// The bitmap lets AppendMetaEntries skip non-metainfo entries without
	// materializing their values.
	metaMask         uint64
	metaMaskExt      [3]uint64
	metaMaskValid    bool
	metaMaskExtValid bool
	metaMaskCount    int
	// idlServiceEntry caches the entry index + 1 for the "isn" header.
	// Zero means unknown; the native fused path publishes it directly.
	idlServiceEntry uint16
	// idlServiceKnown is true after a full Go scan confirmed "isn" is absent
	// (when idlServiceEntry == 0) or present (when idlServiceEntry != 0).
	idlServiceKnown bool
	// native marks data as a native governance block owned by the ingress
	// connection slot. Such a block must never be zeroed, pinned or grown in
	// place; ensure() copies it into Go storage before the first append.
	native bool
	// extSlotsUnreliable is true when an externally/natively populated block may
	// omit extended slots 50..53 (older SOs), so misses on slots >= 50 must
	// fall back to linear/index lookup. Go-owned blocks and capability-gated SOs
	// leave this false.
	extSlotsUnreliable bool
	// hasForwardMeta is monotonic per block lifecycle: true once any RPC_PERSIST_/
	// RPC_TRANSIT_ entry or native-side entry may exist (including tombstones).
	hasForwardMeta bool
	// externalGrow optionally upgrades an externally bound request block
	// (e.g. an egress ring inline buffer -> dynamic mmap chunk) in place so
	// header overflow avoids Go heap allocation and a second copy.
	externalGrow func(minCap int, copyInto func(dst []byte)) []byte
}

func isForwardMetaKey(key string) bool {
	return len(key) >= 12 && key[:4] == "RPC_" &&
		(strings.HasPrefix(key, metainfo.PrefixPersistent) || strings.HasPrefix(key, metainfo.PrefixTransient))
}

func (b *headerBlock) recycle() {
	if b.external {
		b.data, b.dataEnd, b.count, b.used, b.grown, b.external, b.shortKeysKnown = nil, 0, 0, false, false, false, false
		b.metaMask, b.metaMaskExt, b.metaMaskValid, b.metaMaskExtValid, b.metaMaskCount = 0, [3]uint64{}, false, false, 0
		b.idlServiceEntry = 0
		b.idlServiceKnown = false
		b.extSlotsUnreliable = false
		b.hasForwardMeta = false
		b.externalGrow = nil
		return
	}
	if b.native {
		if b.pins != nil {
			b.pins.release()
		}
		return
	}
	if !b.grown && len(b.data) <= headerBlockRetainedSize {
		return
	}
	b.grown = false
	if b.pins != nil {
		b.pins.release()
	}
	if len(b.data) > headerBlockRetainedSize {
		b.data, b.used = nil, false
		return
	}
	if b.pins != nil {
		b.pins.pin(b.data)
	}
}

func (b *headerBlock) reset() {
	b.shortKeysKnown = false
	b.shortKeysBefore = 0
	b.shortKeysPending = false
	b.metaMask = 0
	b.metaMaskExt = [3]uint64{}
	b.metaMaskValid = false
	b.metaMaskExtValid = false
	b.metaMaskCount = 0
	b.idlServiceEntry = 0
	b.idlServiceKnown = false
	b.extSlotsUnreliable = false
	b.hasForwardMeta = false
	b.externalGrow = nil
	if b.external {
		b.data, b.dataEnd, b.count, b.used, b.grown, b.external = nil, 0, 0, false, false, false
		return
	}
	if b.native {
		// The native slot owns this memory. Drop the reference instead of
		// clearing bytes the connection will reuse for the next request.
		if b.pins != nil {
			b.pins.release()
		}
		b.native = false
		b.data = nil
		b.dataEnd, b.count, b.used = headerBlockHeadSize, 0, false
		b.grown = false
		return
	}
	if !b.used {
		return
	}
	copy(b.data, headerBlockZero[:])
	b.dataEnd, b.count, b.used = headerBlockHeadSize, 0, false
}

func (b *headerBlock) ensure(size int) bool {
	if b.data != nil && size <= len(b.data)-b.count*headerBlockEntrySize-b.dataEnd {
		return true
	}
	if b.native {
		b.detachNative()
	}
	return b.grow(size)
}

// detachNative copies a native-bound block into Go-owned storage so a journal
// application can append or grow it. The copy preserves every offset.
func (b *headerBlock) detachNative() {
	if !b.native {
		return
	}
	data := make([]byte, len(b.data))
	copy(data, b.data)
	b.native = false
	b.data = data
	if b.pins == nil {
		b.pins = newHeaderBlockPins()
	}
	b.pins.pin(data)
	b.grown = true
}

func (b *headerBlock) grow(size int) bool {
	next := b.initial
	if next < headerBlockInitialSize {
		next = headerBlockInitialSize
	}
	if b.data == nil {
		b.dataEnd, b.count = headerBlockHeadSize, 0
		if b.pins == nil {
			b.pins = newHeaderBlockPins()
		}
	} else {
		next = len(b.data) * 2
	}
	entries := b.count * headerBlockEntrySize
	for next < b.dataEnd+entries+size {
		next *= 2
	}
	if next > headerBlockMaxSize {
		return false
	}
	if b.external && b.externalGrow != nil {
		oldData := b.data
		dataEnd := b.dataEnd
		if dst := b.externalGrow(next, func(dst []byte) {
			copy(dst, oldData[:dataEnd])
			copy(dst[len(dst)-entries:], oldData[len(oldData)-entries:])
		}); len(dst) >= next {
			b.data = dst
			return true
		}
	}
	data := make([]byte, next)
	if b.data != nil {
		copy(data, b.data[:b.dataEnd])
		copy(data[next-entries:], b.data[len(b.data)-entries:])
		b.grown = true
	} else if next > headerBlockRetainedSize {
		b.grown = true
	}
	b.external = false
	b.externalGrow = nil
	if b.pins != nil {
		// The old Go buffer is copied; release its pin before pinning the new
		// backing array so a long-lived reused message does not retain every
		// historical growth step.
		b.pins.release()
		b.pins.pin(data)
	}
	b.data = data
	return true
}

func (b *headerBlock) put(value string) uint32 {
	offset := b.dataEnd
	b.dataEnd += copy(b.data[offset:], value)
	return uint32(offset)
}

func headerBlockStringSlot(key string) int {
	switch len(key) {
	case 2:
		switch key {
		case "sc":
			return headerBlockIntSlots + 6
		case "tc":
			return headerBlockIntSlots + 18
		case "ti":
			return headerBlockIntSlots + 19
		}
	case 3:
		switch key {
		case "rip":
			return headerBlockIntSlots + 10
		case "tvr":
			return headerBlockIntSlots + 20
		case "mct":
			return headerBlockIntSlots + 15
		case "mtt":
			return headerBlockIntSlots + 16
		case "pss":
			return headerBlockIntSlots + 17
		}
	case 4:
		if key == "scpu" {
			return headerBlockIntSlots + 13
		}
	case 5:
		if key == "crrst" {
			return headerBlockIntSlots + 7
		}
	case 6:
		switch key {
		case "s_scpu":
			return headerBlockIntSlots + 14
		case "to_env":
			return headerBlockIntSlots + 21
		}
	case 10:
		if key == "serv_level" {
			return headerBlockIntSlots + 12
		}
	case 15:
		if key == "K_ProcessAtTime" {
			return headerBlockIntSlots + 9
		}
	case 17:
		if key == "RPC_PERSIST_crrst" {
			return headerBlockIntSlots + 8
		}
	case 19:
		if key == "RPC_PERSIST_ori_psm" {
			return headerBlockIntSlots + 1
		}
	case 22:
		switch key {
		case "Rpc-Persist-Lane-P-Did":
			return headerBlockIntSlots + 4
		case "RPC_TRANSIT_gdpr-token":
			return headerBlockIntSlots + 11
		}
	case 25:
		if key == "RPC_PERSIST_SERVICE_LEVEL" {
			return headerBlockIntSlots
		}
	case 26:
		switch key {
		case "RPC_PERSIST_SAMPLE_REQUEST":
			return headerBlockIntSlots + 2
		case "RPC_TRANSIT_EGRESS_SENT_TS":
			return headerBlockIntSlots + 5
		}
	case 31:
		if key == "RPC_TRANSIT_secondary-acl-token" {
			return headerBlockIntSlots + 3
		}
	}
	return -1
}

func (b *headerBlock) append(kind, id uint16, op uint32, key, value string, slot int) (uint32, bool) {
	if b.count == headerBlockMaxEntries || !b.ensure(len(key)+len(value)+headerBlockEntrySize) {
		return 0, false
	}
	b.used = true
	if isForwardMetaKey(key) {
		b.hasForwardMeta = true
	}
	if b.shortKeysKnown && len(key) > 0 && len(key) <= 8 {
		b.shortKeys |= shortKeyBit(key)
	}
	keyAt := b.dataEnd
	if len(key) != 0 {
		b.dataEnd += copy(b.data[keyAt:], key)
	}
	valueAt := b.dataEnd
	if len(value) != 0 {
		b.dataEnd += copy(b.data[valueAt:], value)
	}
	b.count++
	if key == idlServiceHeaderKey {
		b.idlServiceEntry = 0
		b.idlServiceKnown = false
	}
	if b.count > 256 {
		b.metaMaskValid = false
		b.metaMaskExtValid = false
	} else if b.metaMaskValid || b.metaMaskExtValid {
		// Entry indices are append order (entry(0) is the first entry), so
		// existing bits stay in place and the new entry is bit count-1.
		if _, _, ok := metaKeyCategory(key); ok {
			b.setMetaMaskBit(b.count - 1)
		}
		if b.count > 64 {
			b.metaMaskValid = false
		}
		b.metaMaskCount = b.count
	}
	at := len(b.data) - b.count*headerBlockEntrySize
	p := b.data[at : at+headerBlockEntrySize : at+headerBlockEntrySize]
	binary.LittleEndian.PutUint16(p[0:], kind)
	binary.LittleEndian.PutUint16(p[2:], id)
	binary.LittleEndian.PutUint32(p[4:], op)
	binary.LittleEndian.PutUint32(p[8:], uint32(keyAt))
	binary.LittleEndian.PutUint32(p[12:], uint32(len(key)))
	binary.LittleEndian.PutUint32(p[16:], uint32(valueAt))
	binary.LittleEndian.PutUint32(p[20:], uint32(len(value)))
	if slot >= 0 {
		binary.LittleEndian.PutUint16(b.data[headerBlockSlots+2*slot:], uint16(b.count))
	}
	return uint32(valueAt), true
}

func (b *headerBlock) setMetaMaskBit(i int) {
	word := i >> 6
	bit := uint64(1) << uint(i&63)
	if word == 0 {
		b.metaMask |= bit
	} else if word < 4 {
		b.metaMaskExt[word-1] |= bit
	}
}

func (b *headerBlock) metaMaskWord(word int) uint64 {
	if word == 0 {
		return b.metaMask
	}
	return b.metaMaskExt[word-1]
}

func (b *headerBlock) setMetadata(field int, offset uint32, size int) {
	b.used = true
	p := b.data[headerBlockMetadata+8*field:]
	binary.LittleEndian.PutUint32(p[0:], offset)
	binary.LittleEndian.PutUint32(p[4:], uint32(size))
}

func (b *headerBlock) seal() []byte {
	if !b.ensure(0) {
		return nil
	}
	b.used = true
	binary.LittleEndian.PutUint32(b.data[0:], headerBlockVersion)
	binary.LittleEndian.PutUint32(b.data[4:], uint32(len(b.data)))
	binary.LittleEndian.PutUint32(b.data[8:], uint32(b.dataEnd))
	binary.LittleEndian.PutUint32(b.data[12:], uint32(b.count))
	return b.data
}

func (a HeaderAccess) NativeBlock() ([]byte, bool) {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		return nil, false
	}
	s := ti.shared
	s.sync()
	if s.block.native {
		// The native slot already owns a writable block of the right size.
		// Returning pinned=true keeps the caller from running a Pinner over C
		// memory; the slot stays leased until RELEASE.
		s.block.shortKeysBefore = s.block.count
		s.block.shortKeysPending = s.block.shortKeysKnown
		return s.block.data, true
	}
	// The native owner can append keys through this writable block. Remember
	// the boundary so the next sync can extend the short-key bitmap instead
	// of dropping it.
	s.block.shortKeysBefore = s.block.count
	s.block.shortKeysPending = s.block.shortKeysKnown
	// Capacity reserved for actual Native output, reused with the message.
	if !s.block.ensure(2048) {
		return nil, false
	}
	return s.block.seal(), s.block.pins.owned()
}

// NativeBlockReadOnly exposes the block to a native phase that only reads it.
// It skips the 2 KiB native-output headroom and keeps shortKeysKnown intact,
// so a terminal read does not force a 1->4 KiB grow or a linear rescan.
func (a HeaderAccess) NativeBlockReadOnly() ([]byte, bool) {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		return nil, false
	}
	s := ti.shared
	s.sync()
	if s.block.native {
		return s.block.data, true
	}
	if !s.block.ensure(0) {
		return nil, false
	}
	return s.block.seal(), s.block.pins.owned()
}

func (a HeaderAccess) SetNativeMetadata(field int, value string) bool {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil || field < 0 || field >= headerBlockMetadataSize {
		return false
	}
	s := ti.shared
	s.sync()
	if !s.block.ensure(len(value)) {
		return false
	}
	s.block.setMetadata(field, s.block.put(value), len(value))
	s.block.seal()
	return true
}

// BindArenaRequestBlock binds an externally owned (arena) buffer as the backing
// storage of a shared header block with zero runtime.Pinner allocations.
func (a HeaderAccess) BindArenaRequestBlock(buf []byte) bool {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil || len(buf) < headerBlockHeadSize {
		return false
	}
	s := ti.shared
	s.block.recycle()
	if s.block.pins != nil {
		s.block.pins.release()
	}
	s.reset()
	copy(buf, headerBlockZero[:])
	s.block.data = buf
	s.block.dataEnd = headerBlockHeadSize
	s.block.count = 0
	s.block.used = false
	s.block.grown = false
	s.block.external = true
	s.block.externalGrow = nil
	s.block.extSlotsUnreliable = false
	s.block.hasForwardMeta = false
	s.block.shortKeysKnown = false
	s.block.shortKeys = 0
	return true
}

// BindArenaRequestBlockWithGrow binds an externally owned (arena) buffer like
// BindArenaRequestBlock and installs an optional in-place grow callback. When
// the request headers exceed len(buf), growFn allocates a larger external slice
// (>= minCap), calls copyInto(dst) while the previous backing buffer is still
// valid, and returns dst. Returning nil falls back to a Go-heap slice.
func (a HeaderAccess) BindArenaRequestBlockWithGrow(buf []byte, growFn func(minCap int, copyInto func(dst []byte)) []byte) bool {
	if !a.BindArenaRequestBlock(buf) {
		return false
	}
	ti := a.info.(*transInfo)
	ti.shared.block.externalGrow = growFn
	return true
}

// SealArenaRequestBlock seals the shared request header block and returns its
// backing byte slice and whether it still resides directly in the bound arena.
func (a HeaderAccess) SealArenaRequestBlock() ([]byte, bool) {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		return nil, false
	}
	s := ti.shared
	s.sync()
	if !s.block.external {
		if !s.block.ensure(512) {
			return nil, false
		}
	}
	data := s.block.seal()
	return data, data != nil && s.block.external
}

// BindArenaResponseBlock binds a C++-populated external header block for
// zero-copy ReadMeta access without decoding TTHeader in Go. Extended target
// slots (50..53) default to untrusted fallback for legacy callers / older SOs.
func (a HeaderAccess) BindArenaResponseBlock(buf []byte) bool {
	return a.BindArenaResponseBlockWithExtSlots(buf, false)
}

// BindArenaResponseBlockWithExtSlots binds a C++-populated external header
// block. When extSlotsAuthoritative is true, native guarantees slots 50..53
// (tc, ti, tvr, to_env) are authoritative so zero slots short-circuit misses.
func (a HeaderAccess) BindArenaResponseBlockWithExtSlots(buf []byte, extSlotsAuthoritative bool) bool {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil || len(buf) < headerBlockHeadSize {
		return false
	}
	if binary.LittleEndian.Uint32(buf[0:]) != headerBlockVersion ||
		binary.LittleEndian.Uint32(buf[4:]) != uint32(len(buf)) {
		return false
	}
	dataEnd := int(binary.LittleEndian.Uint32(buf[8:]))
	count := int(binary.LittleEndian.Uint32(buf[12:]))
	if dataEnd < headerBlockHeadSize || count < 0 || dataEnd+count*headerBlockEntrySize > len(buf) {
		return false
	}
	s := ti.shared
	s.block.recycle()
	if s.block.pins != nil {
		s.block.pins.release()
	}
	s.block.data = buf
	s.block.dataEnd = dataEnd
	s.block.count = count
	s.block.used = true
	s.block.grown = false
	s.block.external = true
	s.block.externalGrow = nil
	s.block.extSlotsUnreliable = !extSlotsAuthoritative
	s.block.hasForwardMeta = count > 0
	s.block.shortKeysKnown = false
	s.block.shortKeys = 0
	s.block.idlServiceEntry = 0
	s.block.idlServiceKnown = false
	s.block.metaMaskValid = false
	s.block.metaMaskExtValid = false
	s.intBatch = false
	s.intBatchFailed = false
	s.strIndex = nil
	return true
}

// DetachArenaBlock releases any reference to an external arena buffer before
// returning ownership of the slot back to the ring.
func (a HeaderAccess) DetachArenaBlock() {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		return
	}
	s := ti.shared
	if s.block.external {
		s.block.data = nil
		s.block.dataEnd = 0
		s.block.count = 0
		s.block.used = false
		s.block.grown = false
		s.block.external = false
		s.block.externalGrow = nil
		s.block.extSlotsUnreliable = false
		s.block.hasForwardMeta = false
		s.block.shortKeysKnown = false
		s.block.idlServiceEntry = 0
		s.block.idlServiceKnown = false
		s.block.metaMaskValid = false
		s.block.metaMaskExtValid = false
		s.strIndex = nil
	}
}
