package remote

import (
	"encoding/binary"
)

// headerStrIndexThreshold is the number of block entries after which a decode
// starts maintaining a temporary hash index. Below it the linear scan is
// cheaper than building the index; the threshold keeps the default Header path
// free of index allocation and pool traffic.
const headerStrIndexThreshold = 24

// headerStrIndex maps a string key hash to an entry ordinal (slot = ordinal+1).
// Ordinals survive block growth; keys are always re-read from the current block
// so no pointer into the block is retained. The index only lives for the
// duration of one header decode.
type headerStrIndex struct {
	slots   []int32
	mask    uint32
	indexed int
	total   int
}

func headerStrHash(key string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return h
}

// find returns the first block entry for key, matching the linear scan order.
func (x *headerStrIndex) find(s *sharedFields, key string) []byte {
	if x == nil || x.mask == 0 {
		return nil
	}
	strKind, _ := s.kinds()
	h := headerStrHash(key)
	for i := uint32(0); i < uint32(len(x.slots)); i++ {
		at := x.slots[(h+i)&x.mask]
		if at == 0 {
			return nil
		}
		e := s.entry(int(at - 1))
		if binary.LittleEndian.Uint16(e) == strKind && s.span(e[8:]) == key {
			return e
		}
	}
	return nil
}

func (x *headerStrIndex) insert(key string, ordinal int) {
	h := headerStrHash(key)
	for i := uint32(0); ; i++ {
		slot := (h + i) & x.mask
		if x.slots[slot] == 0 {
			x.slots[slot] = int32(ordinal + 1)
			x.indexed++
			return
		}
	}
}

// add records a newly appended entry, rebuilding first if the table is about
// to fill up. A rebuild re-scans the block, so the new entry is included.
func (x *headerStrIndex) add(s *sharedFields, key string, ordinal int) {
	if (x.indexed+1)*4 >= len(x.slots)*3 {
		x.rebuild(s)
		return
	}
	x.insert(key, ordinal)
}

func (x *headerStrIndex) rebuild(s *sharedFields) {
	strKind, _ := s.kinds()
	n := 0
	for i := 0; i < s.block.count; i++ {
		if binary.LittleEndian.Uint16(s.entry(i)) == strKind {
			n++
		}
	}
	size := 8
	for size < 2*(n+1) {
		size <<= 1
	}
	if cap(x.slots) >= size {
		x.slots = x.slots[:size]
		for i := range x.slots {
			x.slots[i] = 0
		}
	} else {
		x.slots = make([]int32, size)
	}
	x.mask = uint32(size - 1)
	x.indexed = 0
	x.total = s.block.count
	for i := 0; i < s.block.count; i++ {
		e := s.entry(i)
		if binary.LittleEndian.Uint16(e) == strKind {
			x.insert(s.span(e[8:]), i)
		}
	}
}

// newHeaderStrIndex builds an index sized for an expected number of entries
// and seeds it with the block's current string entries.
func newHeaderStrIndex(s *sharedFields, expected int) *headerStrIndex {
	size := 8
	for size < 2*(expected+1) {
		size <<= 1
	}
	idx := &headerStrIndex{
		slots: make([]int32, size),
		mask:  uint32(size - 1),
		total: s.block.count,
	}
	strKind, _ := s.kinds()
	for i := 0; i < s.block.count; i++ {
		e := s.entry(i)
		if binary.LittleEndian.Uint16(e) == strKind {
			idx.insert(s.span(e[8:]), i)
		}
	}
	return idx
}

// maybeStartStrIndex enables the temporary index once a decode has appended
// enough entries for the linear scan to dominate.
func (ti *transInfo) maybeStartStrIndex() {
	s := ti.shared
	if s == nil || s.strIndex != nil || s.block.count < headerStrIndexThreshold {
		return
	}
	idx := new(headerStrIndex)
	idx.rebuild(s)
	s.strIndex = idx
}
