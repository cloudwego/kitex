package remote

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"unsafe"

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

	// strIndex is only set while a large header decode is running. It is
	// cleared when the decode ends, materializes, or resets the block.
	strIndex *headerStrIndex
}

func (s *sharedFields) reset() {
	s.block.reset()
	s.intBatch = false
	s.intBatchFailed = false
	s.strIndex = nil
}

func (s *sharedFields) sync() {
	b := &s.block
	if len(b.data) >= headerBlockHeadSize && binary.LittleEndian.Uint32(b.data) == headerBlockVersion {
		b.dataEnd = int(binary.LittleEndian.Uint32(b.data[8:]))
		b.count = int(binary.LittleEndian.Uint32(b.data[12:]))
	}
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

// A collision costs an ordinary lookup. Only a missing bit can skip it.
// Callers check that the key has between one and eight bytes.
func shortKeyBit(key string) uint64 {
	index := uint32(key[0])*31 + uint32(key[len(key)-1])*7 + uint32(len(key))
	return uint64(1) << (index & 63)
}

func (s *sharedFields) find(integer bool, id uint16, key string) []byte {
	if integer && id < headerBlockIntSlots && len(s.block.data) != 0 {
		at := int(binary.LittleEndian.Uint16(s.block.data[headerBlockSlots+2*int(id):]))
		if at != 0 {
			return s.entry(at - 1)
		}
		return nil
	}
	strKind, intKind := s.kinds()
	kind := strKind
	if integer {
		kind = intKind
	}
	if !integer && len(s.block.data) != 0 {
		// Fixed string keys keep a slot in the block head; hit it before the
		// linear scan. The slot table stores the latest entry per key.
		if slot := headerBlockStringSlot(key); slot >= headerBlockIntSlots {
			if at := int(binary.LittleEndian.Uint16(s.block.data[headerBlockSlots+2*slot:])); at == 0 {
				return nil
			} else {
				e := s.entry(at - 1)
				if binary.LittleEndian.Uint16(e) == kind && s.span(e[8:]) == key {
					return e
				}
				return nil
			}
		}
	}
	if !integer && s.strIndex != nil && s.strIndex.total == s.block.count {
		return s.strIndex.find(s, key)
	}
	if !integer && s.block.shortKeysKnown && len(key) > 0 && len(key) <= 8 && s.block.shortKeys&shortKeyBit(key) == 0 {
		if wireHeaderDiagEnabled {
			wireHeaderStats.shortKeyMisses.Add(1)
		}
		return nil
	}
	// Scan backwards: the block appends entries in wire order and a duplicate
	// key must resolve to the last occurrence, matching the full TTHeader
	// decoder and the fixed slot table (which also stores the latest entry).
	for i := s.block.count - 1; i >= 0; i-- {
		e := s.entry(i)
		if binary.LittleEndian.Uint16(e) == kind &&
			((integer && binary.LittleEndian.Uint16(e[2:]) == id) || (!integer && s.span(e[8:]) == key)) {
			return e
		}
	}
	return nil
}

func (s *sharedFields) value(integer bool, id uint16, key string) (string, bool) {
	s.sync()
	e := s.find(integer, id, key)
	if e == nil || binary.LittleEndian.Uint32(e[4:]) != 0 {
		return "", false
	}
	// A Go caller may retain this string beyond message/block reuse.
	return strings.Clone(s.span(e[16:])), true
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

func (s *sharedFields) encode(ctx context.Context, p ttheader.EncodeParam, out bufiox.Writer) ([]byte, error) {
	s.sync()
	strKind, intKind := s.kinds()
	// Transient descriptors borrow block bytes only for this encoding call.
	// The message retains no pointer-bearing entry array.
	var small [64]ttheader.HeaderEntry
	entries := small[:0]
	if s.block.count > len(small) {
		entries = make([]ttheader.HeaderEntry, 0, s.block.count)
	}
	h := ttheader.HeaderEntries{StringKind: strKind, IntKind: intKind}
	for i := 0; i < s.block.count; i++ {
		e := s.entry(i)
		if binary.LittleEndian.Uint32(e[4:]) != 0 {
			continue
		}
		item := ttheader.HeaderEntry{Kind: binary.LittleEndian.Uint16(e), ID: binary.LittleEndian.Uint16(e[2:]), Key: s.span(e[8:]), Value: s.span(e[16:])}
		if len(item.Value) > math.MaxUint16 {
			return nil, fmt.Errorf("shared header value exceeds TTHeader limit")
		}
		entries = append(entries, item)
		if item.Kind == intKind {
			h.IntCount++
		} else {
			h.StrCount++
			if item.Key == ttheader.GDPRToken {
				h.GDPRIndex = uint32(len(entries))
			}
		}
	}
	h.Entries = entries
	return ttheader.EncodeEntries(ctx, p, h, out)
}
