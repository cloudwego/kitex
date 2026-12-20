package remote

import (
	"context"
	"encoding/binary"
	"math/bits"
	"strings"

	"github.com/bytedance/gopkg/cloud/metainfo"
	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

var headerMetadataSlot = [29]uint8{2: 12, 3: 1, 4: 3, 5: 5, 6: 2, 7: 4, 8: 6, 9: 9, 10: 10, 11: 13, 14: 14, 16: 19, 19: 20, 20: 8, 21: 18, 24: 15, 25: 21, 26: 11, 28: 7}

const sharedHeaderFull = "kitex: transport header exceeds the native block limit"

const legacyHeaderPanic = "kitex: Proxyless headers do not expose maps; use remote.Headers(msg)"

func (ti *transInfo) ensureMaps() {
	if ti.shared != nil {
		panic(legacyHeaderPanic)
	}
	if ti.intInfo == nil {
		ti.intInfo = make(map[uint16]string)
	}
	if ti.strInfo == nil {
		ti.strInfo = make(map[string]string)
	}
}

// HeaderAccess reads and writes transport headers using the active representation.
type HeaderAccess struct{ info TransInfo }

// Headers gives middleware the same header API on ordinary and Proxyless messages.
func Headers(msg Message) HeaderAccess {
	if msg == nil {
		return HeaderAccess{}
	}
	return AccessHeaders(msg.TransInfo())
}

// Available reports whether the message provides transport headers.
func (a HeaderAccess) Available() bool { return a.info != nil }

func AccessHeaders(info TransInfo) HeaderAccess { return HeaderAccess{info: info} }

func (a HeaderAccess) Int(id uint16) string     { value, _ := a.IntValue(id); return value }
func (a HeaderAccess) String(key string) string { value, _ := a.StringValue(key); return value }

func (a HeaderAccess) IntValue(id uint16) (string, bool) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			return ti.shared.value(true, id, "")
		}
		value, found := ti.intInfo[id]
		return value, found
	}
	if a.info == nil {
		return "", false
	}
	value, found := legacyInt(a.info)[id]
	return value, found
}

func (a HeaderAccess) StringValue(key string) (string, bool) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			return ti.shared.value(false, 0, key)
		}
		value, found := ti.strInfo[key]
		return value, found
	}
	if a.info == nil {
		return "", false
	}
	value, found := legacyStr(a.info)[key]
	return value, found
}

// IntValueBorrowed returns an integer header value that borrows the shared
// block storage. The result is only valid until the next header mutation or
// block reuse.
func (a HeaderAccess) IntValueBorrowed(id uint16) (string, bool) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			s := ti.shared
			s.sync()
			e := s.find(true, id, "")
			if e == nil || binary.LittleEndian.Uint32(e[4:]) != 0 {
				return "", false
			}
			return s.span(e[16:]), true
		}
		value, found := ti.intInfo[id]
		return value, found
	}
	if a.info == nil {
		return "", false
	}
	value, found := legacyInt(a.info)[id]
	return value, found
}

// StringValueBorrowed returns a string that borrows the shared block storage.
// The result is only valid until the next header mutation or block reuse.
func (a HeaderAccess) StringValueBorrowed(key string) (string, bool) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			s := ti.shared
			s.sync()
			e := s.find(false, 0, key)
			if e == nil || binary.LittleEndian.Uint32(e[4:]) != 0 {
				return "", false
			}
			return s.span(e[16:]), true
		}
		value, found := ti.strInfo[key]
		return value, found
	}
	if a.info == nil {
		return "", false
	}
	value, found := legacyStr(a.info)[key]
	return value, found
}

func (a HeaderAccess) SetInt(id uint16, value string) { a.change(true, id, "", value, false) }
func (a HeaderAccess) SetString(key, value string)    { a.change(false, 0, key, value, false) }
func (a HeaderAccess) DeleteInt(id uint16)            { a.change(true, id, "", "", true) }
func (a HeaderAccess) DeleteString(key string)        { a.change(false, 0, key, "", true) }

// SetStringBytes writes a string header from a reusable byte buffer (for
// example a stack [24]byte filled by strconv.AppendInt). The bytes are copied
// into the shared block before the call returns, so the caller may reuse the
// buffer and no heap string is allocated on the shared-block path.
func (a HeaderAccess) SetStringBytes(key string, value []byte) {
	if ti, ok := a.info.(*transInfo); ok {
		ti.SetStringBytes(key, value)
		return
	}
	a.SetString(key, string(value))
}

func (ti *transInfo) SetStringBytes(key string, value []byte) {
	if ti.shared != nil {
		if ti.setShared(false, 0, key, view(value), false) {
			return
		}
		panic(sharedHeaderFull)
	}
	ti.SetString(key, string(value))
}

func (ti *transInfo) SetInt(id uint16, value string) {
	if ti.shared != nil {
		if ti.setShared(true, id, "", value, false) {
			return
		}
		panic(sharedHeaderFull)
	}
	if ti.intInfo == nil {
		ti.intInfo = make(map[uint16]string)
	}
	ti.intInfo[id] = value
}

func (ti *transInfo) SetString(key, value string) {
	if ti.shared != nil {
		if ti.setShared(false, 0, key, value, false) {
			return
		}
		panic(sharedHeaderFull)
	}
	if ti.strInfo == nil {
		ti.strInfo = make(map[string]string)
	}
	ti.strInfo[key] = value
}

func (a HeaderAccess) change(integer bool, id uint16, key, value string, deleted bool) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			if ti.setShared(integer, id, key, value, deleted) {
				return
			}
			panic(sharedHeaderFull)
		}
		if integer {
			if deleted {
				delete(ti.intInfo, id)
			} else {
				if ti.intInfo == nil {
					ti.intInfo = make(map[uint16]string)
				}
				ti.intInfo[id] = value
			}
		} else {
			if deleted {
				delete(ti.strInfo, key)
			} else {
				if ti.strInfo == nil {
					ti.strInfo = make(map[string]string)
				}
				ti.strInfo[key] = value
			}
		}
		return
	}
	if a.info == nil {
		return
	}
	if integer {
		values := legacyInt(a.info)
		if deleted {
			delete(values, id)
		} else if values != nil {
			values[id] = value
		} else {
			legacyPutInt(a.info, map[uint16]string{id: value})
		}
	} else {
		values := legacyStr(a.info)
		if deleted {
			delete(values, key)
		} else if values != nil {
			values[key] = value
		} else {
			legacyPutStr(a.info, map[string]string{key: value})
		}
	}
}

func (a HeaderAccess) MergeInt(values map[uint16]string) {
	for key, value := range values {
		a.SetInt(key, value)
	}
}

func (a HeaderAccess) MergeString(values map[string]string) {
	for key, value := range values {
		a.SetString(key, value)
	}
}

// MergeStringNew appends a batch of new string headers without looking up
// existing entries. The caller must not pass keys already present in the block.
func (a HeaderAccess) MergeStringNew(values map[string]string) bool {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		return false
	}
	s := ti.shared
	s.sync()
	for key, value := range values {
		if key == ttheader.GDPRToken || key == "RPC_TRANSIT_secondary-acl-token" {
			s.block.seal()
			return false
		}
		if !s.appendNew(false, 0, key, value) {
			s.block.seal()
			return false
		}
	}
	s.block.seal()
	return true
}

// IntHeaderPair is an integer header for SetIntPairs.
type IntHeaderPair struct {
	ID    uint16
	Value string
}

// SetIntPairs applies SetInt in order, including overwrites and duplicate IDs.
// The shared block is synchronized once, with no callbacks during the batch.
func (a HeaderAccess) SetIntPairs(pairs []IntHeaderPair) {
	if len(pairs) == 0 {
		return
	}
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		for _, p := range pairs {
			a.SetInt(p.ID, p.Value)
		}
		return
	}
	s := ti.shared
	s.beginIntBatch()
	for _, p := range pairs {
		if !s.addIntRaw(p.ID, p.Value) {
			// Publish the successful prefix just as individual SetInt calls do.
			s.endIntBatch()
			s.block.seal()
			panic(sharedHeaderFull)
		}
	}
	if !s.endIntBatch() {
		panic(sharedHeaderFull)
	}
}

// HeaderPair is a pre-built string header for AppendStringPairs.
type HeaderPair struct {
	Key   string
	Value string
}

// AppendStringPairs appends a pre-built slice of string headers that are not
// already present in the block. It sizes the block once and appends without
// per-entry updates.
//
// The batch is atomic: special keys (GDPR token / secondary ACL token),
// fixed-slot keys, keys already present (including deleted entries) and
// duplicate keys inside the batch take the updating SetString path. An
// over-capacity batch is rejected before anything is appended. A false return
// therefore never leaves a partial append behind, so callers can safely fall
// back to MergeString/SetString.
func (a HeaderAccess) AppendStringPairs(pairs []HeaderPair) bool {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		return false
	}
	s := ti.shared
	s.sync()
	if len(pairs) > headerBlockMaxEntries-s.block.count {
		return false
	}
	total := 0
	for i, pair := range pairs {
		if pair.Key == ttheader.GDPRToken || pair.Key == "RPC_TRANSIT_secondary-acl-token" ||
			headerBlockStringSlot(pair.Key) >= 0 {
			// These keys carry a metadata slot or may already exist; the
			// updating path must be used instead of a blind append.
			return false
		}
		if len(pair.Key) > 16<<20 || len(pair.Value) > 16<<20 {
			return false
		}
		// A blind append of a key that is already in the block leaves a
		// duplicate entry and find() keeps returning the old value. Detect it
		// (including deleted entries) before appending anything, so the caller
		// can fall back to the updating SetString path.
		if s.find(false, 0, pair.Key) != nil {
			return false
		}
		for j := 0; j < i; j++ {
			if pairs[j].Key == pair.Key {
				return false
			}
		}
		total += len(pair.Key) + len(pair.Value) + headerBlockEntrySize
	}
	if !s.block.ensure(total) {
		return false
	}
	for _, pair := range pairs {
		if !s.appendNew(false, 0, pair.Key, pair.Value) {
			s.block.seal()
			return false
		}
	}
	s.block.seal()
	return true
}

func (a HeaderAccess) RangeInt(visit func(uint16, string) bool) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			s := ti.shared
			s.sync()
			_, intKind := s.kinds()
			for i := 0; i < s.block.count; i++ {
				e := s.entry(i)
				if binary.LittleEndian.Uint32(e[4:]) == 0 && binary.LittleEndian.Uint16(e) == intKind {
					value, owned := s.strOwned(e[16:])
					if !owned {
						value = strings.Clone(value)
					}
					if !visit(binary.LittleEndian.Uint16(e[2:]), value) {
						return
					}
				}
			}
			return
		}
		for key, value := range ti.intInfo {
			if !visit(key, value) {
				return
			}
		}
		return
	}
	if a.info == nil {
		return
	}
	for key, value := range legacyInt(a.info) {
		if !visit(key, value) {
			return
		}
	}
}

func (a HeaderAccess) RangeString(visit func(string, string) bool) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			s := ti.shared
			s.sync()
			strKind, _ := s.kinds()
			for i := 0; i < s.block.count; i++ {
				e := s.entry(i)
				if binary.LittleEndian.Uint32(e[4:]) == 0 && binary.LittleEndian.Uint16(e) == strKind {
					key, keyOwned := s.strOwned(e[8:])
					value, valueOwned := s.strOwned(e[16:])
					if !keyOwned {
						key = strings.Clone(key)
					}
					if !valueOwned {
						value = strings.Clone(value)
					}
					if !visit(key, value) {
						return
					}
				}
			}
			return
		}
		for key, value := range ti.strInfo {
			if !visit(key, value) {
				return
			}
		}
		return
	}
	if a.info == nil {
		return
	}
	for key, value := range legacyStr(a.info) {
		if !visit(key, value) {
			return
		}
	}
}

// RangeStringPrefix is RangeString restricted to keys that start with one of
// the given prefixes. The shared block is inspected before cloning, so keys
// that will be discarded do not allocate. Map-backed headers already own their
// strings.
func (a HeaderAccess) RangeStringPrefix(prefixes []string, visit func(string, string) bool) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			s := ti.shared
			s.sync()
			strKind, _ := s.kinds()
			for i := 0; i < s.block.count; i++ {
				e := s.entry(i)
				if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
					continue
				}
				key, keyOwned := s.strOwned(e[8:])
				if !hasAnyPrefix(key, prefixes) {
					continue
				}
				value, valueOwned := s.strOwned(e[16:])
				if !keyOwned {
					key = strings.Clone(key)
				}
				if !valueOwned {
					value = strings.Clone(value)
				}
				if !visit(key, value) {
					return
				}
			}
			return
		}
		for key, value := range ti.strInfo {
			if hasAnyPrefix(key, prefixes) && !visit(key, value) {
				return
			}
		}
		return
	}
	if a.info == nil {
		return
	}
	for key, value := range legacyStr(a.info) {
		if hasAnyPrefix(key, prefixes) && !visit(key, value) {
			return
		}
	}
}

func hasAnyPrefix(key string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// AppendMetaEntries appends classified metainfo entries straight from the
// shared block. Keys are stripped of their category prefix and cloned so the
// resulting node can outlive the block. The block coalesces duplicate keys
// during decode, so each (category, key) appears once. Map-backed headers are
// left to the general pair path and return dst unchanged.
func (a HeaderAccess) AppendMetaEntries(dst []metainfo.Entry) []metainfo.Entry {
	return a.appendMetaEntries(dst, true)
}

// AppendMetaEntriesBorrowed is AppendMetaEntries without cloning the key and
// value. The strings point into the shared block and stay valid only while the
// message owns it; every observer must copy what it retains beyond the request.
func (a HeaderAccess) AppendMetaEntriesBorrowed(dst []metainfo.Entry) []metainfo.Entry {
	return a.appendMetaEntries(dst, false)
}

// AppendMetaEntriesScratch appends cloned metainfo entries into a request-
// scoped retained scratch slice, avoiding the large pointer-containing stack
// array previously used by readMetaInfoDirect. The result is valid until the
// next call or reset on the same sharedFields.
func (a HeaderAccess) AppendMetaEntriesScratch() []metainfo.Entry {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		return a.AppendMetaEntries(nil)
	}
	s := ti.shared
	if cap(s.metaEntries) < 96 {
		s.metaEntries = make([]metainfo.Entry, 0, 96)
	}
	prevLen := len(s.metaEntries)
	buf := s.metaEntries[:0]
	dst := a.appendMetaEntries(buf, true)
	if len(dst) <= cap(buf) {
		if prevLen > len(dst) {
			for i := len(dst); i < prevLen; i++ {
				s.metaEntries[i] = metainfo.Entry{}
			}
		}
		s.metaEntries = dst
		return dst
	}
	// More than the retained capacity: appendMetaEntries returned an overflow
	// slice; keep the retained buffer and release its old references.
	for i := 0; i < prevLen; i++ {
		s.metaEntries[i] = metainfo.Entry{}
	}
	s.metaEntries = s.metaEntries[:0]
	return dst
}

// metaKeyCategory classifies a key by its metainfo prefix. It returns the
// category, the prefix length and whether the key is a metainfo entry.
func metaKeyCategory(key string) (uint8, int, bool) {
	if len(key) < 5 || key[0] != 'R' || key[1] != 'P' || key[2] != 'C' || key[3] != '_' {
		return 0, 0, false
	}
	switch key[4] {
	case 'P':
		if strings.HasPrefix(key, metainfo.PrefixPersistent) {
			return metainfo.CategoryPersistent, len(metainfo.PrefixPersistent), true
		}
	case 'T':
		if strings.HasPrefix(key, metainfo.PrefixTransientUpstream) {
			return metainfo.CategoryStale, len(metainfo.PrefixTransientUpstream), true
		}
		if strings.HasPrefix(key, metainfo.PrefixTransient) {
			return metainfo.CategoryTransient, len(metainfo.PrefixTransient), true
		}
	}
	return 0, 0, false
}

func appendMetaEntry(dst []metainfo.Entry, s *sharedFields, e []byte, key string, category uint8, prefix int, clone bool) []metainfo.Entry {
	if !clone {
		// Borrowed reads stay inside the block: no ownership check and no
		// whole-wire-section copy. The node is request-scoped, exactly like the
		// wire-owned substrings the cloning path already returned.
		value := s.span(e[16:])
		if len(value) == 0 || len(key) <= prefix {
			return dst
		}
		return append(dst, metainfo.Entry{Key: key[prefix:], Value: value, Category: category})
	}
	ownedKey, keyOwned := s.strOwned(e[8:])
	value, valueOwned := s.strOwned(e[16:])
	if len(value) == 0 || len(ownedKey) <= prefix {
		return dst
	}
	return append(dst, metainfo.Entry{
		Key:      metaEntryString(ownedKey[prefix:], !keyOwned),
		Value:    metaEntryString(value, !valueOwned),
		Category: category,
	})
}

// metaHit is deliberately pointer-free: a 40B struct with two strings made
// the [128] stack array 5 KiB and forced a per-request REP STOSQ stack clear.
type metaHit struct {
	keyOff   uint32
	valOff   uint32
	keyLen   uint16
	valLen   uint16
	category uint8
}

func (a HeaderAccess) appendMetaEntries(dst []metainfo.Entry, clone bool) []metainfo.Entry {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil {
		return dst
	}
	s := ti.shared
	s.sync()
	b := &s.block
	strKind, _ := s.kinds()
	if !clone {
		if b.count <= 64 && !b.metaMaskValid && !b.metaMaskExtValid {
			b.metaMask = 0
			for i := 0; i < b.count; i++ {
				e := s.entry(i)
				if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
					continue
				}
				if _, _, ok := metaKeyCategory(s.span(e[8:])); ok {
					b.metaMask |= 1 << uint(i)
				}
			}
			b.metaMaskValid = true
			b.metaMaskCount = b.count
		}
		if b.count <= 256 && (b.metaMaskValid || b.metaMaskExtValid) {
			for word := 0; word < 4; word++ {
				mask := b.metaMaskWord(word)
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					mask &= mask - 1
					i := word*64 + bit
					if i >= b.count {
						continue
					}
					e := s.entry(i)
					if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
						continue
					}
					key := s.span(e[8:])
					category, prefix, ok := metaKeyCategory(key)
					if !ok {
						continue
					}
					dst = appendMetaEntry(dst, s, e, key, category, prefix, false)
				}
			}
			return dst
		}
		for i := 0; i < b.count; i++ {
			e := s.entry(i)
			if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
				continue
			}
			key := s.span(e[8:])
			category, prefix, ok := metaKeyCategory(key)
			if !ok {
				continue
			}
			dst = appendMetaEntry(dst, s, e, key, category, prefix, false)
		}
		return dst
	}

	// Clone path: first collect the matching entries and their exact payload
	// size into the retained pointer-free scratch slice, then copy only the
	// stripped key and value into one arena chunk. The category prefix is never
	// copied.
	if cap(s.metaHits) < 128 {
		s.metaHits = make([]metaHit, 0, 128)
	}
	hits := s.metaHits[:0]
	var overflow []metaHit
	totalBytes := 0
	tooLarge := false
	if b.count <= 64 && !b.metaMaskValid && !b.metaMaskExtValid {
		b.metaMask = 0
		for i := 0; i < b.count; i++ {
			e := s.entry(i)
			if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
				continue
			}
			if _, _, ok := metaKeyCategory(s.span(e[8:])); ok {
				b.metaMask |= 1 << uint(i)
			}
		}
		b.metaMaskValid = true
		b.metaMaskCount = b.count
	}
	if b.count <= 256 && (b.metaMaskValid || b.metaMaskExtValid) {
		for word := 0; word < 4 && !tooLarge; word++ {
			mask := b.metaMaskWord(word)
			for mask != 0 {
				bit := bits.TrailingZeros64(mask)
				mask &= mask - 1
				i := word*64 + bit
				if i >= b.count {
					continue
				}
				e := s.entry(i)
				if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
					continue
				}
				key := s.span(e[8:])
				category, prefix, ok := metaKeyCategory(key)
				if !ok {
					continue
				}
				keySize := binary.LittleEndian.Uint32(e[12:])
				valSize := binary.LittleEndian.Uint32(e[20:])
				if valSize == 0 || keySize <= uint32(prefix) {
					continue
				}
				keyLen := keySize - uint32(prefix)
				if keyLen > 0xffff || valSize > 0xffff {
					tooLarge = true
					break
				}
				totalBytes += int(keyLen) + int(valSize)
				h := metaHit{
					keyOff:   binary.LittleEndian.Uint32(e[8:]) + uint32(prefix),
					valOff:   binary.LittleEndian.Uint32(e[16:]),
					keyLen:   uint16(keyLen),
					valLen:   uint16(valSize),
					category: category,
				}
				if overflow != nil {
					overflow = append(overflow, h)
				} else if len(hits) < cap(hits) {
					hits = append(hits, h)
				} else {
					overflow = make([]metaHit, 0, len(hits)+1)
					overflow = append(overflow, hits...)
					overflow = append(overflow, h)
				}
			}
		}
	} else {
		for i := 0; i < b.count && !tooLarge; i++ {
			e := s.entry(i)
			if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
				continue
			}
			key := s.span(e[8:])
			category, prefix, ok := metaKeyCategory(key)
			if !ok {
				continue
			}
			keySize := binary.LittleEndian.Uint32(e[12:])
			valSize := binary.LittleEndian.Uint32(e[20:])
			if valSize == 0 || keySize <= uint32(prefix) {
				continue
			}
			keyLen := keySize - uint32(prefix)
			if keyLen > 0xffff || valSize > 0xffff {
				tooLarge = true
				break
			}
			totalBytes += int(keyLen) + int(valSize)
			h := metaHit{
				keyOff:   binary.LittleEndian.Uint32(e[8:]) + uint32(prefix),
				valOff:   binary.LittleEndian.Uint32(e[16:]),
				keyLen:   uint16(keyLen),
				valLen:   uint16(valSize),
				category: category,
			}
			if overflow != nil {
				overflow = append(overflow, h)
			} else if len(hits) < cap(hits) {
				hits = append(hits, h)
			} else {
				overflow = make([]metaHit, 0, len(hits)+1)
				overflow = append(overflow, hits...)
				overflow = append(overflow, h)
			}
		}
	}
	if tooLarge {
		// Rare >64 KiB key/value outside the TTHeader block limits: use the
		// per-entry owning path instead of truncating offsets.
		for i := 0; i < b.count; i++ {
			e := s.entry(i)
			if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
				continue
			}
			key := s.span(e[8:])
			category, prefix, ok := metaKeyCategory(key)
			if !ok {
				continue
			}
			if len(key) <= prefix || len(s.span(e[16:])) == 0 {
				continue
			}
			dst = appendMetaEntry(dst, s, e, key, category, prefix, true)
		}
		return dst
	}
	if overflow != nil {
		hits = overflow
	}
	if len(hits) == 0 {
		return dst
	}
	reuseArena := cap(s.ownedArena)-len(s.ownedArena) >= totalBytes
	var buf []byte
	if reuseArena {
		buf = s.ownedArena
	} else {
		// Never fill the shared arena: a full chunk makes the next owned()
		// read double it into a mostly unused buffer.
		buf = make([]byte, 0, totalBytes)
	}
	wireHeaderStats.wireOwnedBytes.Add(uint64(totalBytes))
	data := s.block.data
	for _, h := range hits {
		keyLen := int(h.keyLen)
		valLen := int(h.valLen)
		start := len(buf)
		buf = append(buf, data[h.keyOff:h.keyOff+uint32(keyLen)]...)
		buf = append(buf, data[h.valOff:h.valOff+uint32(valLen)]...)
		dst = append(dst, metainfo.Entry{
			Key:      view(buf[start : start+keyLen]),
			Value:    view(buf[start+keyLen : start+keyLen+valLen]),
			Category: h.category,
		})
	}
	if reuseArena {
		s.ownedArena = buf
	}
	return dst
}

func metaEntryString(s string, clone bool) string {
	if clone {
		return strings.Clone(s)
	}
	return s
}

// AppendStringPairsPrefixOwned appends active string headers whose keys start
// with one of the prefixes to dst as key/value pairs. Strings borrowed from the
// shared block are cloned so they stay valid after the block is reused;
// map-backed strings are already owned.
func (a HeaderAccess) AppendStringPairsPrefixOwned(dst []string, prefixes []string) []string {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			s := ti.shared
			s.sync()
			strKind, _ := s.kinds()
			for i := 0; i < s.block.count; i++ {
				e := s.entry(i)
				if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
					continue
				}
				key := s.span(e[8:])
				if !hasAnyPrefix(key, prefixes) {
					continue
				}
				dst = append(dst, strings.Clone(key), strings.Clone(s.span(e[16:])))
			}
			return dst
		}
		for key, value := range ti.strInfo {
			if hasAnyPrefix(key, prefixes) {
				dst = append(dst, key, value)
			}
		}
		return dst
	}
	if a.info == nil {
		return dst
	}
	for key, value := range legacyStr(a.info) {
		if hasAnyPrefix(key, prefixes) {
			dst = append(dst, key, value)
		}
	}
	return dst
}

// AppendStringPairsOwned appends all active string headers to dst as
// key/value pairs. Strings borrowed from the shared block are cloned so they
// stay valid after the block is reused; map-backed strings are already owned.
func (a HeaderAccess) AppendStringPairsOwned(dst []string) []string {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			s := ti.shared
			s.sync()
			strKind, _ := s.kinds()
			for i := 0; i < s.block.count; i++ {
				e := s.entry(i)
				if binary.LittleEndian.Uint32(e[4:]) != 0 || binary.LittleEndian.Uint16(e) != strKind {
					continue
				}
				dst = append(dst, strings.Clone(s.span(e[8:])), strings.Clone(s.span(e[16:])))
			}
			return dst
		}
		for key, value := range ti.strInfo {
			dst = append(dst, key, value)
		}
		return dst
	}
	if a.info == nil {
		return dst
	}
	for key, value := range legacyStr(a.info) {
		dst = append(dst, key, value)
	}
	return dst
}

func (a HeaderAccess) EncodeTTHeader(ctx context.Context, p ttheader.EncodeParam, out bufiox.Writer) ([]byte, error) {
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			return ti.shared.encode(ctx, p, out)
		}
		p.IntInfo, p.StrInfo = ti.intInfo, ti.strInfo
	} else {
		p.IntInfo, p.StrInfo = legacyInt(a.info), legacyStr(a.info)
	}
	return ttheader.Encode(ctx, p, out)
}

func (a HeaderAccess) DecodeTTHeader(ctx context.Context, in bufiox.Reader) (ttheader.DecodeParam, error) {
	var p ttheader.DecodeParam
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			if ti.shared.empty() {
				return ti.decodeShared(ctx, in)
			}
			// Commit the decoded values only after the full header validates.
			pending := sharedTransInfoPool.Get().(*transInfo)
			pending.shared = pending.sharedBuffer
			pending.shared.response = ti.shared.response
			defer pending.Recycle()
			p, err := pending.decodeShared(ctx, in)
			if err == nil {
				tmp := AccessHeaders(pending)
				tmp.RangeInt(func(k uint16, v string) bool { a.SetInt(k, v); return true })
				tmp.RangeString(func(k, v string) bool { a.SetString(k, v); return true })
			}
			return p, err
		}
		intInfo, strInfo := ti.intInfo, ti.strInfo
		reuse := len(intInfo) == 0 && len(strInfo) == 0
		var err error
		if reuse {
			p, err = ttheader.DecodeInto(ctx, in, intInfo, strInfo)
		} else {
			p, err = ttheader.Decode(ctx, in)
		}
		if err != nil {
			if reuse {
				for key := range intInfo {
					delete(intInfo, key)
				}
				for key := range strInfo {
					delete(strInfo, key)
				}
			}
			return p, err
		}
		if !reuse || intInfo == nil {
			ti.PutTransIntInfo(p.IntInfo)
		}
		if !reuse || strInfo == nil {
			ti.PutTransStrInfo(p.StrInfo)
		}
		return p, nil
	}
	intInfo, strInfo := legacyInt(a.info), legacyStr(a.info)
	reuse := len(intInfo) == 0 && len(strInfo) == 0
	var err error
	if reuse {
		p, err = ttheader.DecodeInto(ctx, in, intInfo, strInfo)
	} else {
		p, err = ttheader.Decode(ctx, in)
	}
	if err != nil {
		if reuse {
			for key := range intInfo {
				delete(intInfo, key)
			}
			for key := range strInfo {
				delete(strInfo, key)
			}
		}
		return p, err
	}
	if a.info != nil {
		if !reuse || intInfo == nil {
			legacyPutInt(a.info, p.IntInfo)
		}
		if !reuse || strInfo == nil {
			legacyPutStr(a.info, p.StrInfo)
		}
	}
	return p, nil
}

func (ti *transInfo) decodeShared(ctx context.Context, in bufiox.Reader) (ttheader.DecodeParam, error) {
	var p ttheader.DecodeParam
	var err error
	if !ti.shared.occupied() {
		p, err = ttheader.DecodeToBlock(ctx, in, ti)
	} else {
		p, err = ttheader.DecodeTo(ctx, in, ti)
	}
	ti.shared.strIndex = nil
	if err != nil {
		ti.shared.reset()
	}
	return p, err
}

// AppendForwardSnapshot appends the immutable, already deduplicated metainfo
// entries directly into the request block. A conflict (including a tombstone)
// leaves the block untouched for the caller's normal updating path.
func (a HeaderAccess) AppendForwardSnapshot(snap *metainfo.ForwardMetaSnapshot) bool {
	ti, ok := a.info.(*transInfo)
	if !ok || ti.shared == nil || ti.shared.response {
		return false
	}
	entries := snap.Entries()
	if len(entries) == 0 {
		return true
	}
	s := ti.shared
	s.sync()
	b := &s.block
	if len(entries) > headerBlockMaxEntries-b.count {
		return false
	}
	kind, _ := s.kinds()
	// Native may have changed the block since the previous access. Only
	// forward-prefixed strings can overlap this snapshot.
	for i := 0; i < b.count; i++ {
		e := s.entry(i)
		if binary.LittleEndian.Uint16(e) != kind {
			continue
		}
		key := s.span(e[8:])
		if !strings.HasPrefix(key, metainfo.PrefixPersistent) && !strings.HasPrefix(key, metainfo.PrefixTransient) {
			continue
		}
		for _, pair := range entries {
			if pair.Key == key {
				return false
			}
		}
	}
	total := len(entries) * headerBlockEntrySize
	for _, pair := range entries {
		if len(pair.Key) > 16<<20 || len(pair.Value) > 16<<20 {
			return false
		}
		total += len(pair.Key) + len(pair.Value)
		if total > headerBlockMaxSize {
			return false
		}
	}
	if !b.ensure(total) {
		return false
	}
	// Count and total capacity were checked for the entire batch. Update
	// fixed slots and request metadata in the same pass, then publish once.
	for _, pair := range entries {
		at, _ := b.append(kind, 0, 0, pair.Key, pair.Value, headerBlockStringSlot(pair.Key))
		switch pair.Key {
		case ttheader.GDPRToken:
			b.setMetadata(15, at, len(pair.Value))
		case "RPC_TRANSIT_secondary-acl-token":
			b.setMetadata(16, at, len(pair.Value))
		}
	}
	b.seal()
	return true
}

// DecodeTTHeaderInfo is DecodeTTHeader for a transport that already consumed
// and validated the fixed 14 B TTHeader prefix. Only the header-info section
// is read here; the caller keeps the prefix fields in the decode param.
func (a HeaderAccess) DecodeTTHeaderInfo(ctx context.Context, in bufiox.Reader, totalLen uint32, flags ttheader.HeaderFlags, seqID int32, headerInfoSize uint32) (ttheader.DecodeParam, error) {
	var p ttheader.DecodeParam
	if ti, ok := a.info.(*transInfo); ok {
		if ti.shared != nil {
			if ti.shared.empty() {
				return ti.decodeSharedInfo(ctx, in, totalLen, flags, seqID, headerInfoSize)
			}
			// Commit the decoded values only after the full header validates.
			pending := sharedTransInfoPool.Get().(*transInfo)
			pending.shared = pending.sharedBuffer
			pending.shared.response = ti.shared.response
			defer pending.Recycle()
			p, err := pending.decodeSharedInfo(ctx, in, totalLen, flags, seqID, headerInfoSize)
			if err == nil {
				tmp := AccessHeaders(pending)
				tmp.RangeInt(func(k uint16, v string) bool { a.SetInt(k, v); return true })
				tmp.RangeString(func(k, v string) bool { a.SetString(k, v); return true })
			}
			return p, err
		}
		intInfo, strInfo := ti.intInfo, ti.strInfo
		reuse := len(intInfo) == 0 && len(strInfo) == 0
		var err error
		if reuse {
			p, err = ttheader.DecodeInfoInto(ctx, in, totalLen, flags, seqID, headerInfoSize, intInfo, strInfo)
		} else {
			p, err = ttheader.DecodeInfo(ctx, in, totalLen, flags, seqID, headerInfoSize)
		}
		if err != nil {
			if reuse {
				for key := range intInfo {
					delete(intInfo, key)
				}
				for key := range strInfo {
					delete(strInfo, key)
				}
			}
			return p, err
		}
		if !reuse || intInfo == nil {
			ti.PutTransIntInfo(p.IntInfo)
		}
		if !reuse || strInfo == nil {
			ti.PutTransStrInfo(p.StrInfo)
		}
		return p, nil
	}
	intInfo, strInfo := legacyInt(a.info), legacyStr(a.info)
	reuse := len(intInfo) == 0 && len(strInfo) == 0
	var err error
	if reuse {
		p, err = ttheader.DecodeInfoInto(ctx, in, totalLen, flags, seqID, headerInfoSize, intInfo, strInfo)
	} else {
		p, err = ttheader.DecodeInfo(ctx, in, totalLen, flags, seqID, headerInfoSize)
	}
	if err != nil {
		if reuse {
			for key := range intInfo {
				delete(intInfo, key)
			}
			for key := range strInfo {
				delete(strInfo, key)
			}
		}
		return p, err
	}
	if a.info != nil {
		if !reuse || intInfo == nil {
			legacyPutInt(a.info, p.IntInfo)
		}
		if !reuse || strInfo == nil {
			legacyPutStr(a.info, p.StrInfo)
		}
	}
	return p, nil
}

func (ti *transInfo) decodeSharedInfo(ctx context.Context, in bufiox.Reader, totalLen uint32, flags ttheader.HeaderFlags, seqID int32, headerInfoSize uint32) (ttheader.DecodeParam, error) {
	var p ttheader.DecodeParam
	var err error
	if !ti.shared.occupied() {
		p, err = ttheader.DecodeInfoToBlock(ctx, in, totalLen, flags, seqID, headerInfoSize, ti)
	} else {
		p, err = ttheader.DecodeInfoTo(ctx, in, totalLen, flags, seqID, headerInfoSize, ti)
	}
	ti.shared.strIndex = nil
	if err != nil {
		ti.shared.reset()
	}
	return p, err
}
