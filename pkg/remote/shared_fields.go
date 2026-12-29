package remote

import (
	"context"
	"encoding/binary"
	"math/bits"
	"unsafe"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

// sharedFields is the only primary Header representation. Its POD block is
// read and written by both runtimes. It owns no HeaderEntry strings or maps.
type sharedFields struct {
	block    headerBlock
	response bool

	intBatch       bool
	intBatchFailed bool
	strBatch       bool
	strBatchFailed bool

	// strIndex is only set while a large header decode is running. It is
	// cleared when the decode ends, materializes, or resets the block.
	strIndex *headerStrIndex

	// ownedArena backs strings returned by the owning accessors. Each requested
	// entry is copied once into this request-scoped arena instead of copying the
	// whole wire section; returned strings stay immutable after reset because
	// their backing array lives as long as any substring references it.
	ownedArena []byte
	// ownedSlab is an independent 4 KiB noscan slab backing ownedArena
	// (capped at 256 B per slice) and small AppendStringPairsOwned buffers.
	ownedSlab []byte
	// metaSlab is a bounded reusable noscan byte slab used by ReadServerMetaInfo
	// to amortize per-request string arena allocations across pooled messages.
	metaSlab []byte

	// metaHits is the pointer-free scratch slice for appendMetaEntries. It is
	// retained across requests to avoid a per-request multi-KiB stack clear.
	metaHits []metaHit
	// metaEntries is the retained metainfo.Entry scratch used by
	// readMetaInfoDirect instead of a 3.8 KiB stack array.
	metaEntries []metainfo.Entry
}

func (s *sharedFields) reset() {
	s.block.reset()
	s.intBatch = false
	s.intBatchFailed = false
	s.strBatch = false
	s.strBatchFailed = false
	s.strIndex = nil
	if cap(s.ownedArena) <= 256 && cap(s.ownedArena)-len(s.ownedArena) > 0 {
		s.ownedArena = s.ownedArena[len(s.ownedArena):len(s.ownedArena):cap(s.ownedArena)]
	} else {
		s.ownedArena = nil
	}
	s.metaHits = s.metaHits[:0]
	for i := range s.metaEntries {
		s.metaEntries[i] = metainfo.Entry{}
	}
	s.metaEntries = s.metaEntries[:0]
}

// bindNative adopts a fully governed native request block. The native side
// maintains the head, directory and slots; Go only reads them. A later append
// (journal application) detaches the block into Go storage first.
func (s *sharedFields) bindNative(data []byte, infoSize int, shortKeys, metaMask uint64,
	metaMaskExt [3]uint64, metaMaskValid, metaMaskExtValid bool,
	idlServiceEntry int, idlServiceEntryValid bool) bool {
	if len(data) < headerBlockHeadSize || binary.LittleEndian.Uint32(data) != headerBlockVersion {
		return false
	}
	capacity := int(binary.LittleEndian.Uint32(data[4:]))
	dataEnd := int(binary.LittleEndian.Uint32(data[8:]))
	count := int(binary.LittleEndian.Uint32(data[12:]))
	if capacity != len(data) || dataEnd < headerBlockHeadSize || dataEnd > capacity ||
		count < 0 || count > headerBlockMaxEntries ||
		dataEnd+count*headerBlockEntrySize > capacity {
		return false
	}
	b := &s.block
	if b.pins != nil {
		// A previous ordinary decode pinned its Go backing array. Replacing
		// the block with the native view must release those pins or the old
		// arrays stay reachable until the message is recycled.
		b.pins.release()
	}
	b.data = data
	b.native = true
	b.extSlotsUnreliable = true
	b.hasForwardMeta = count > 0
	b.used = true
	b.grown = false
	b.dataEnd = dataEnd
	b.count = count
	b.shortKeys = shortKeys
	b.shortKeysKnown = true
	b.shortKeysBefore = count
	b.shortKeysPending = false
	b.metaMask = metaMask
	b.metaMaskExt = metaMaskExt
	b.metaMaskValid = metaMaskValid && count <= 64
	b.metaMaskExtValid = metaMaskExtValid && count <= 256
	b.metaMaskCount = count
	b.idlServiceEntry = 0
	b.idlServiceKnown = false
	if idlServiceEntryValid && idlServiceEntry >= 0 && idlServiceEntry < count && count < 65536 {
		b.idlServiceEntry = uint16(idlServiceEntry + 1)
		b.idlServiceKnown = true
	}
	s.strIndex = nil
	if cap(s.ownedArena) <= 256 && cap(s.ownedArena)-len(s.ownedArena) > 0 {
		s.ownedArena = s.ownedArena[len(s.ownedArena):len(s.ownedArena):cap(s.ownedArena)]
	} else {
		s.ownedArena = nil
	}
	return true
}

func (s *sharedFields) sync() {
	b := &s.block
	oldCount := b.count
	if len(b.data) >= headerBlockHeadSize && binary.LittleEndian.Uint32(b.data) == headerBlockVersion {
		b.dataEnd = int(binary.LittleEndian.Uint32(b.data[8:]))
		b.count = int(binary.LittleEndian.Uint32(b.data[12:]))
	}
	if b.count != oldCount {
		b.idlServiceEntry = 0
		b.idlServiceKnown = false
		b.hasForwardMeta = true
		b.extSlotsUnreliable = true
	}
	if b.metaMaskValid || b.metaMaskExtValid {
		// The native writer appends entries; fold the new indices into the
		// metainfo bitmap even when the short-key bitmap is unknown.
		if b.count > 256 || b.count < b.metaMaskCount {
			b.metaMaskValid = false
			b.metaMaskExtValid = false
		} else if b.count > b.metaMaskCount {
			strKind, _ := s.kinds()
			// Entry indices are append order: existing bits keep their
			// positions and only the newly appended entries need folding.
			for j := b.metaMaskCount; j < b.count; j++ {
				e := s.entry(j)
				if binary.LittleEndian.Uint16(e) != strKind {
					continue
				}
				if _, _, ok := metaKeyCategory(s.span(e[8:])); ok {
					b.setMetaMaskBit(j)
				}
			}
			if b.count > 64 {
				b.metaMaskValid = false
			}
			b.metaMaskCount = b.count
		}
	}
	if !b.shortKeysPending {
		return
	}
	if b.shortKeysKnown {
		// The native block is append-only: only the entries added after the
		// last handoff need their short keys folded in. Deletions may leave a
		// stale bit, which only costs a linear scan, never a false negative.
		for i := b.shortKeysBefore; i < b.count; i++ {
			key := s.span(s.entry(i)[8:])
			if len(key) > 0 && len(key) <= 8 {
				b.shortKeys |= shortKeyBit(key)
			}
		}
	}
	b.shortKeysBefore = b.count
	b.shortKeysPending = false
}

func (s *sharedFields) kinds() (uint16, uint16) {
	if s.response {
		return 4, 10
	}
	return 2, 3
}

// empty reports whether no active header entry has been decoded or written yet.
func (s *sharedFields) empty() bool {
	s.sync()
	return s.block.count == 0
}

// occupied reports whether the block already holds entries. Native can write
// the block without setting used, so sync before inspecting it.
func (s *sharedFields) occupied() bool {
	s.sync()
	return s.block.used || s.block.count != 0
}

func (s *sharedFields) entry(i int) []byte {
	end := len(s.block.data) - i*headerBlockEntrySize
	return s.block.data[end-headerBlockEntrySize : end]
}

// span is borrowed until the next grow/reset and must never escape to business code.
func (s *sharedFields) span(p []byte) string {
	offset, size := binary.LittleEndian.Uint32(p), binary.LittleEndian.Uint32(p[4:])
	if size == 0 {
		return ""
	}
	return unsafe.String(&s.block.data[offset], int(size))
}

// owned copies the entry value into the per-request arena and returns an
// immutable string. Only the bytes actually read are copied; the previous
// whole-section copy paid for every large metainfo value even when only a few
// scalar headers were read. The arena is cleared on reset while returned
// strings keep their backing array alive, so the result stays valid after the
// block is reused.
func (s *sharedFields) owned(p []byte) string {
	offset := int(binary.LittleEndian.Uint32(p))
	size := int(binary.LittleEndian.Uint32(p[4:]))
	if size == 0 {
		return ""
	}
	data := s.block.data
	if offset < 0 || size < 0 || offset+size > len(data) {
		return ""
	}
	if cap(s.ownedArena)-len(s.ownedArena) < size {
		// Returned strings point into the previous chunk's backing array and
		// keep it alive on their own. Growing in place with copy() would
		// duplicate bytes that are never read again; switch to a fresh
		// independent chunk instead.
		if size <= 256 {
			const ownedSlabSize = 4096
			if len(s.ownedSlab) < 256 {
				s.ownedSlab = make([]byte, ownedSlabSize)
			}
			s.ownedArena = s.ownedSlab[:0:256]
			s.ownedSlab = s.ownedSlab[256:]
		} else {
			nextCap := cap(s.ownedArena) * 2
			if nextCap < 256 {
				nextCap = 256
			}
			if nextCap < size {
				nextCap = size
			}
			s.ownedArena = make([]byte, 0, nextCap)
		}
	}
	start := len(s.ownedArena)
	s.ownedArena = append(s.ownedArena, data[offset:offset+size]...)
	if wireHeaderDiagEnabled {
		wireHeaderStats.wireOwnedBytes.Add(uint64(size))
	}
	return unsafe.String(&s.ownedArena[start], size)
}

// strOwned returns an owned copy of the entry so callers may skip a clone.
func (s *sharedFields) strOwned(p []byte) (string, bool) {
	return s.owned(p), true
}

// A collision costs an ordinary lookup. Only a missing bit can skip it.
// Callers check that the key has between one and eight bytes.
func shortKeyBit(key string) uint64 {
	index := uint32(key[0])*31 + uint32(key[len(key)-1])*7 + uint32(len(key))
	return uint64(1) << (index & 63)
}

func (s *sharedFields) find(integer bool, id uint16, key string) []byte {
	if integer {
		return s.findInt(id)
	}
	return s.findString(key)
}

func (s *sharedFields) findInt(id uint16) []byte {
	b := &s.block
	if b.count == 0 || len(b.data) == 0 {
		return nil
	}
	if id < headerBlockIntSlots {
		at := int(binary.LittleEndian.Uint16(b.data[headerBlockSlots+2*int(id):]))
		if at != 0 {
			return s.entry(at - 1)
		}
		return nil
	}
	_, intKind := s.kinds()
	for i := b.count - 1; i >= 0; i-- {
		e := s.entry(i)
		if binary.LittleEndian.Uint16(e) == intKind && binary.LittleEndian.Uint16(e[2:]) == id {
			return e
		}
	}
	return nil
}

func (s *sharedFields) findString(key string) []byte {
	b := &s.block
	if b.count == 0 || len(b.data) == 0 {
		return nil
	}
	strKind, _ := s.kinds()
	// Fixed string keys keep a slot in the block head; hit it before the
	// linear scan. The slot table stores the latest entry per key.
	if slot := headerBlockStringSlot(key); slot >= headerBlockIntSlots {
		if at := int(binary.LittleEndian.Uint16(b.data[headerBlockSlots+2*slot:])); at != 0 {
			e := s.entry(at - 1)
			if binary.LittleEndian.Uint16(e) == strKind && s.span(e[8:]) == key {
				return e
			}
			return nil
		}
		if slot < headerBlockBaseSlotLimit || !b.extSlotsUnreliable {
			return nil
		}
	}
	isIDL := key == idlServiceHeaderKey
	if isIDL {
		if b.idlServiceEntry != 0 {
			idx := int(b.idlServiceEntry) - 1
			if idx < b.count {
				e := s.entry(idx)
				if binary.LittleEndian.Uint16(e) == strKind && s.span(e[8:]) == key {
					return e
				}
			}
		} else if b.idlServiceKnown {
			return nil
		}
	}
	if s.strIndex != nil && s.strIndex.total == b.count {
		return s.strIndex.find(s, key)
	}
	if b.shortKeysKnown && len(key) > 0 && len(key) <= 8 && b.shortKeys&shortKeyBit(key) == 0 {
		if wireHeaderDiagEnabled {
			wireHeaderStats.shortKeyMisses.Add(1)
		}
		return nil
	}
	klen := uint32(len(key))
	// Non-RPC_ keys can never have a metaMask bit set, so skip all metainfo
	// entries in O(words) when the mask covers the full block.
	skipMeta := (len(key) < 12 || key[:4] != "RPC_") &&
		b.count <= 256 && ((b.count <= 64 && b.metaMaskValid) || b.metaMaskExtValid)
	if skipMeta {
		for word := (b.count - 1) >> 6; word >= 0; word-- {
			inv := ^b.metaMaskWord(word)
			if word == (b.count-1)>>6 {
				if rem := b.count & 63; rem != 0 {
					inv &= (uint64(1) << uint(rem)) - 1
				}
			}
			for inv != 0 {
				bit := 63 - bits.LeadingZeros64(inv)
				inv &^= uint64(1) << uint(bit)
				i := word*64 + bit
				e := s.entry(i)
				if binary.LittleEndian.Uint32(e[12:]) == klen && binary.LittleEndian.Uint16(e) == strKind && s.span(e[8:]) == key {
					if isIDL && i < 65535 {
						b.idlServiceEntry = uint16(i + 1)
						b.idlServiceKnown = true
					}
					return e
				}
			}
		}
		if isIDL {
			b.idlServiceKnown = true
		}
		return nil
	}
	// Scan backwards: the block appends entries in wire order and a duplicate
	// key must resolve to the last occurrence, matching the full TTHeader
	// decoder and the fixed slot table (which also stores the latest entry).
	for i := b.count - 1; i >= 0; i-- {
		e := s.entry(i)
		if binary.LittleEndian.Uint32(e[12:]) == klen && binary.LittleEndian.Uint16(e) == strKind && s.span(e[8:]) == key {
			if isIDL && i < 65535 {
				b.idlServiceEntry = uint16(i + 1)
				b.idlServiceKnown = true
			}
			return e
		}
	}
	if isIDL {
		b.idlServiceKnown = true
	}
	return nil
}

func (s *sharedFields) value(integer bool, id uint16, key string) (string, bool) {
	s.sync()
	e := s.find(integer, id, key)
	if e == nil || binary.LittleEndian.Uint32(e[4:]) != 0 {
		return "", false
	}
	// A Go caller may retain this string beyond message/block reuse, so return
	// an arena-owned copy instead of borrowing the block storage.
	return s.owned(e[16:]), true
}

func (s *sharedFields) set(integer bool, id uint16, key, value string, deleted bool) bool {
	s.sync()
	b := &s.block
	e := s.find(integer, id, key)
	active := e != nil && binary.LittleEndian.Uint32(e[4:]) == 0
	if (deleted && !active) || (!deleted && active && s.span(e[16:]) == value) {
		return true
	}
	if integer {
		if len(value) > 16<<20 {
			return false
		}
	} else if len(key) > 16<<20 || len(value) > 16<<20 {
		return false
	}
	strKind, intKind := s.kinds()
	kind, slot := strKind, -1
	if integer {
		kind = intKind
		if id < headerBlockIntSlots {
			slot = int(id)
		}
	} else {
		slot = headerBlockStringSlot(key)
	}
	op := uint32(0)
	if deleted {
		op, value = 1, ""
	}
	if e == nil {
		if _, ok := b.append(kind, id, op, key, value, slot); !ok {
			return false
		}
		e = s.entry(b.count - 1)
	} else {
		// ensure may relocate the block, so locate the entry again afterwards.
		before := len(b.data)
		if !b.ensure(len(value)) {
			return false
		}
		if len(b.data) != before {
			e = s.find(integer, id, key)
		}
		offset := b.put(value)
		binary.LittleEndian.PutUint32(e[4:], op)
		binary.LittleEndian.PutUint32(e[16:], offset)
		binary.LittleEndian.PutUint32(e[20:], uint32(len(value)))
	}
	if !s.response {
		metadata := uint8(0)
		if integer && int(id) < len(headerMetadataSlot) {
			metadata = headerMetadataSlot[id]
		}
		if !integer && key == ttheader.GDPRToken {
			metadata = 16
		}
		if !integer && key == "RPC_TRANSIT_secondary-acl-token" {
			metadata = 17
		}
		if metadata > 0 && metadata <= headerBlockMetadataFields {
			b.setMetadata(int(metadata-1), binary.LittleEndian.Uint32(e[16:]), len(value))
		}
	}
	b.seal()
	return true
}

// setStringPairs writes consecutive key/value pairs in one batch, syncing and
// sealing once instead of paying per-key overhead.
func (s *sharedFields) setStringPairs(kvs []string) bool {
	s.sync()
	b := &s.block
	strKind, _ := s.kinds()
	pairCount := len(kvs) / 2
	if pairCount > 0 && b.count+pairCount <= headerBlockMaxEntries {
		total := pairCount * headerBlockEntrySize
		valid := true
		for i := 0; i+1 < len(kvs); i += 2 {
			kl, vl := len(kvs[i]), len(kvs[i+1])
			if kl > 16<<20 || vl > 16<<20 {
				valid = false
				break
			}
			total += kl + vl
			if total > headerBlockMaxSize {
				valid = false
				break
			}
		}
		if valid && b.ensure(total) {
			data := b.data
			for i := 0; i+1 < len(kvs); i += 2 {
				key, value := kvs[i], kvs[i+1]
				slot := headerBlockStringSlot(key)
				var e []byte
				if slot >= headerBlockIntSlots && (slot < headerBlockBaseSlotLimit || !b.extSlotsUnreliable) {
					if at := int(binary.LittleEndian.Uint16(data[headerBlockSlots+2*slot:])); at != 0 {
						cand := s.entry(at - 1)
						if binary.LittleEndian.Uint16(cand) == strKind && s.span(cand[8:]) == key {
							e = cand
						}
					}
				} else {
					e = s.findString(key)
				}
				if e != nil && binary.LittleEndian.Uint32(e[4:]) == 0 && s.span(e[16:]) == value {
					continue
				}
				var valueAt uint32
				if e == nil {
					var ok bool
					valueAt, ok = b.append(strKind, 0, 0, key, value, slot)
					if !ok {
						return false
					}
				} else {
					valueAt = b.put(value)
					binary.LittleEndian.PutUint32(e[4:], 0)
					binary.LittleEndian.PutUint32(e[16:], valueAt)
					binary.LittleEndian.PutUint32(e[20:], uint32(len(value)))
				}
				if !s.response {
					metadata := uint8(0)
					if slot == headerBlockIntSlots+11 {
						metadata = 16
					} else if slot == headerBlockIntSlots+3 {
						metadata = 17
					}
					if metadata > 0 && metadata <= headerBlockMetadataFields {
						b.setMetadata(int(metadata-1), valueAt, len(value))
					}
				}
			}
			return b.seal() != nil
		}
	}
	for i := 0; i+1 < len(kvs); i += 2 {
		key, value := kvs[i], kvs[i+1]
		if len(key) > 16<<20 || len(value) > 16<<20 {
			return false
		}
		slot := headerBlockStringSlot(key)
		e := s.findString(key)
		active := e != nil && binary.LittleEndian.Uint32(e[4:]) == 0
		if active && s.span(e[16:]) == value {
			continue
		}
		var valueAt uint32
		if e == nil {
			var ok bool
			if valueAt, ok = b.append(strKind, 0, 0, key, value, slot); !ok {
				return false
			}
		} else {
			before := len(b.data)
			if !b.ensure(len(value)) {
				return false
			}
			if len(b.data) != before {
				e = s.findString(key)
			}
			valueAt = b.put(value)
			binary.LittleEndian.PutUint32(e[4:], 0)
			binary.LittleEndian.PutUint32(e[16:], valueAt)
			binary.LittleEndian.PutUint32(e[20:], uint32(len(value)))
		}
		if !s.response {
			metadata := uint8(0)
			if slot == headerBlockIntSlots+11 {
				metadata = 16
			} else if slot == headerBlockIntSlots+3 {
				metadata = 17
			}
			if metadata > 0 && metadata <= headerBlockMetadataFields {
				b.setMetadata(int(metadata-1), valueAt, len(value))
			}
		}
	}
	return b.seal() != nil
}

// beginIntBatch starts a group of integer headers decoded from one TTHeader
// block. The block is synced once and sealed once in endIntBatch.
func (s *sharedFields) beginIntBatch() {
	s.sync()
	s.intBatch = true
	s.intBatchFailed = false
}

// addIntRaw appends or updates one integer header without sealing per entry.
// The value aliases the decoder buffer and is copied into the block.
func (s *sharedFields) addIntRaw(id uint16, value string) bool {
	if s.intBatchFailed {
		return false
	}
	if len(value) > 16<<20 {
		s.intBatchFailed = true
		return false
	}
	b := &s.block
	e := s.find(true, id, "")
	if e != nil && binary.LittleEndian.Uint32(e[4:]) == 0 && s.span(e[16:]) == value {
		return true
	}
	_, intKind := s.kinds()
	if e == nil {
		slot := -1
		if id < headerBlockIntSlots {
			slot = int(id)
		}
		if _, ok := b.append(intKind, id, 0, "", value, slot); !ok {
			s.intBatchFailed = true
			return false
		}
		e = s.entry(b.count - 1)
	} else {
		before := len(b.data)
		if !b.ensure(len(value)) {
			s.intBatchFailed = true
			return false
		}
		if len(b.data) != before {
			e = s.find(true, id, "")
		}
		offset := b.put(value)
		binary.LittleEndian.PutUint32(e[4:], 0)
		binary.LittleEndian.PutUint32(e[16:], offset)
		binary.LittleEndian.PutUint32(e[20:], uint32(len(value)))
	}
	if !s.response {
		metadata := uint8(0)
		if int(id) < len(headerMetadataSlot) {
			metadata = headerMetadataSlot[id]
		}
		if metadata > 0 && metadata <= headerBlockMetadataFields {
			b.setMetadata(int(metadata-1), binary.LittleEndian.Uint32(e[16:]), len(value))
		}
	}
	return true
}

// endIntBatch seals the block once and reports whether every entry landed.
func (s *sharedFields) endIntBatch() bool {
	if !s.intBatch {
		return !s.intBatchFailed
	}
	ok := !s.intBatchFailed
	if ok && s.block.seal() == nil {
		ok = false
	}
	s.intBatch = false
	s.intBatchFailed = false
	return ok
}

// beginStrBatch starts a group of string headers decoded from one TTHeader
// block. The block is synced once, a decode index sized for the whole group is
// prepared, and endStrBatch seals the block once.
func (s *sharedFields) beginStrBatch(kvSize int) {
	s.sync()
	s.strBatch = true
	s.strBatchFailed = false
	if kvSize <= 0 {
		return
	}
	expected := s.block.count + kvSize
	if expected < headerStrIndexThreshold {
		return
	}
	if s.strIndex == nil || len(s.strIndex.slots) < 2*(expected+1) {
		s.strIndex = newHeaderStrIndex(s, expected)
	}
}

// addStrRaw appends or updates one string header without sealing per entry.
func (s *sharedFields) addStrRaw(key, value string) bool {
	if s.strBatchFailed {
		return false
	}
	if len(key) > 16<<20 || len(value) > 16<<20 {
		s.strBatchFailed = true
		return false
	}
	b := &s.block
	strKind, _ := s.kinds()
	var e []byte
	if s.strIndex != nil {
		if b.count != s.strIndex.total {
			s.strIndex.rebuild(s)
		}
		e = s.strIndex.find(s, key)
	} else {
		e = s.find(false, 0, key)
	}
	if e != nil && binary.LittleEndian.Uint32(e[4:]) == 0 && s.span(e[16:]) == value {
		return true
	}
	if e == nil {
		if _, ok := b.append(strKind, 0, 0, key, value, headerBlockStringSlot(key)); !ok {
			s.strBatchFailed = true
			return false
		}
		e = s.entry(b.count - 1)
		if s.strIndex != nil {
			s.strIndex.add(s, key, b.count-1)
			s.strIndex.total = b.count
		}
	} else {
		before := len(b.data)
		if !b.ensure(len(value)) {
			s.strBatchFailed = true
			return false
		}
		if len(b.data) != before {
			if s.strIndex != nil {
				s.strIndex.rebuild(s)
				e = s.strIndex.find(s, key)
			} else {
				e = s.find(false, 0, key)
			}
		}
		offset := b.put(value)
		binary.LittleEndian.PutUint32(e[4:], 0)
		binary.LittleEndian.PutUint32(e[16:], offset)
		binary.LittleEndian.PutUint32(e[20:], uint32(len(value)))
	}
	if !s.response {
		metadata := uint8(0)
		if key == ttheader.GDPRToken {
			metadata = 16
		}
		if key == "RPC_TRANSIT_secondary-acl-token" {
			metadata = 17
		}
		if metadata > 0 && metadata <= headerBlockMetadataFields {
			b.setMetadata(int(metadata-1), binary.LittleEndian.Uint32(e[16:]), len(value))
		}
	}
	return true
}

// endStrBatch seals the block once and reports whether every entry landed.
func (s *sharedFields) endStrBatch() bool {
	if !s.strBatch {
		return !s.strBatchFailed
	}
	ok := !s.strBatchFailed
	if ok && s.block.seal() == nil {
		ok = false
	}
	s.strBatch = false
	s.strBatchFailed = false
	return ok
}

// appendNew appends a header without searching for an existing entry. The
// caller must have called sync and must guarantee the key is not already in
// the block; the batch WriteMeta path uses this to avoid the O(H^2) scan.
func (s *sharedFields) appendNew(integer bool, id uint16, key, value string) bool {
	if integer {
		if len(value) > 16<<20 {
			return false
		}
	} else if len(key) > 16<<20 || len(value) > 16<<20 {
		return false
	}
	b := &s.block
	strKind, intKind := s.kinds()
	kind, slot := strKind, -1
	if integer {
		kind = intKind
		if id < headerBlockIntSlots {
			slot = int(id)
		}
	} else {
		slot = headerBlockStringSlot(key)
	}
	if _, ok := b.append(kind, id, 0, key, value, slot); !ok {
		return false
	}
	return true
}

// setIndexed is set() with the temporary decode index replacing the linear
// scan. It keeps the same last-wins, metadata and seal behavior.
func (s *sharedFields) setIndexed(key, value string, idx *headerStrIndex) bool {
	s.sync()
	b := &s.block
	if b.count != idx.total {
		// Native or an unindexed path appended entries; rebuild before lookup.
		idx.rebuild(s)
	}
	e := idx.find(s, key)
	active := e != nil && binary.LittleEndian.Uint32(e[4:]) == 0
	if active && s.span(e[16:]) == value {
		return true
	}
	if len(key) > 16<<20 || len(value) > 16<<20 {
		return false
	}
	strKind, _ := s.kinds()
	if e == nil {
		if _, ok := b.append(strKind, 0, 0, key, value, headerBlockStringSlot(key)); !ok {
			return false
		}
		e = s.entry(b.count - 1)
		idx.add(s, key, b.count-1)
		idx.total = b.count
	} else {
		// ensure may relocate the block, so locate the entry again afterwards.
		before := len(b.data)
		if !b.ensure(len(value)) {
			return false
		}
		if len(b.data) != before {
			e = idx.find(s, key)
		}
		offset := b.put(value)
		binary.LittleEndian.PutUint32(e[4:], 0)
		binary.LittleEndian.PutUint32(e[16:], offset)
		binary.LittleEndian.PutUint32(e[20:], uint32(len(value)))
	}
	if !s.response {
		metadata := uint8(0)
		if key == ttheader.GDPRToken {
			metadata = 16
		}
		if key == "RPC_TRANSIT_secondary-acl-token" {
			metadata = 17
		}
		if metadata > 0 && metadata <= headerBlockMetadataFields {
			b.setMetadata(int(metadata-1), binary.LittleEndian.Uint32(e[16:]), len(value))
		}
	}
	b.seal()
	return true
}

func (ti *transInfo) setShared(integer bool, id uint16, key, value string, deleted bool) bool {
	if !ti.shared.set(integer, id, key, value, deleted) {
		return false
	}
	return true
}

// view reinterprets decoder bytes as a string without copying. The result is
// only used inside one set() call, which reads or copies the bytes and never
// retains them; the backing buffer must stay immutable for that duration.
func view(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

// SetIntRaw implements ttheader.RawHeaderSink: decoded values reach the shared
// block with one copy and no per-field string allocation.
func (ti *transInfo) SetIntRaw(id uint16, value []byte) {
	if ti.shared != nil {
		if ti.setShared(true, id, "", view(value), false) {
			return
		}
		panic(sharedHeaderFull)
	}
	ti.SetInt(id, string(value))
}

// BeginIntBatch implements ttheader.BatchRawHeaderSink.
func (ti *transInfo) BeginIntBatch() {
	if ti.shared != nil {
		ti.shared.beginIntBatch()
	}
}

// AddIntRaw implements ttheader.BatchRawHeaderSink.
func (ti *transInfo) AddIntRaw(id uint16, value []byte) {
	if ti.shared != nil && ti.shared.intBatch {
		if ti.shared.addIntRaw(id, view(value)) {
			return
		}
		ti.shared.endIntBatch()
		panic(sharedHeaderFull)
	}
	ti.SetInt(id, string(value))
}

// EndIntBatch implements ttheader.BatchRawHeaderSink.
func (ti *transInfo) EndIntBatch() {
	if ti.shared != nil && !ti.shared.endIntBatch() {
		panic(sharedHeaderFull)
	}
}

// BeginStrBatch implements ttheader.BatchRawStrHeaderSink.
func (ti *transInfo) BeginStrBatch(kvSize int) {
	if ti.shared != nil {
		ti.shared.beginStrBatch(kvSize)
	}
}

// AddStrRaw implements ttheader.BatchRawStrHeaderSink.
func (ti *transInfo) AddStrRaw(key, value []byte) {
	if ti.shared != nil && ti.shared.strBatch {
		if ti.shared.addStrRaw(view(key), view(value)) {
			return
		}
		ti.shared.endStrBatch()
		panic(sharedHeaderFull)
	}
	ti.SetStringRaw(key, value)
}

// EndStrBatch implements ttheader.BatchRawStrHeaderSink.
func (ti *transInfo) EndStrBatch() {
	if ti.shared != nil && ti.shared.strBatch {
		if !ti.shared.endStrBatch() {
			panic(sharedHeaderFull)
		}
	}
}

// SetStringRaw implements ttheader.RawHeaderSink.
func (ti *transInfo) SetStringRaw(key, value []byte) {
	if ti.shared != nil {
		if ti.shared.strIndex != nil {
			if ti.shared.setIndexed(view(key), view(value), ti.shared.strIndex) {
				return
			}
		} else if ti.setShared(false, 0, view(key), view(value), false) {
			ti.maybeStartStrIndex()
			return
		}
		panic(sharedHeaderFull)
	}
	ti.SetString(string(key), string(value))
}

func (a HeaderAccess) SharedFields() bool {
	ti, ok := a.info.(*transInfo)
	return ok && ti.shared != nil
}

// sharedHeaderSource lets the TTHeader encoder walk the shared block in
// place. Entry strings alias block storage and are only read during encode.
type sharedHeaderSource struct{ s *sharedFields }

func (src sharedHeaderSource) Count() int { return src.s.block.count }

func (src sharedHeaderSource) Entry(i int) (kind, id uint16, op uint32, key, value string) {
	e := src.s.entry(i)
	return binary.LittleEndian.Uint16(e), binary.LittleEndian.Uint16(e[2:]),
		binary.LittleEndian.Uint32(e[4:]), src.s.span(e[8:]), src.s.span(e[16:])
}

func (s *sharedFields) encode(ctx context.Context, p ttheader.EncodeParam, out bufiox.Writer) ([]byte, error) {
	s.sync()
	strKind, intKind := s.kinds()
	// Encode straight from the block: no 2.5 KiB stack entry array and no
	// second traversal to materialize it. The encoder validates the counts
	// and the GDPR entry while it computes the wire size.
	strCount, intCount := 0, 0
	for i := 0; i < s.block.count; i++ {
		e := s.entry(i)
		if binary.LittleEndian.Uint32(e[4:]) != 0 {
			continue
		}
		if binary.LittleEndian.Uint16(e) == intKind {
			intCount++
		} else {
			strCount++
		}
	}
	return ttheader.EncodeBlockSource(ctx, p, sharedHeaderSource{s}, strKind, intKind, strCount, intCount, out)
}
