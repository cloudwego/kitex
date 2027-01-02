package remote

import (
	"encoding/binary"
	"hash/maphash"

	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/ttheader"
)

var wireHeaderSeed = maphash.MakeSeed()

const (
	wireBlockMaxPairs = 256
	wireBlockMaxInfo  = 16 << 10
	// String keys get a 512-slot table (at most 256 pairs, 50% load).
	// Dynamic integer IDs (id >= headerBlockIntSlots) are bounded to 64
	// slots so the stack frame does not double the integer table.
	wireBlockStrSlots = 512
	wireBlockIntSlots = 64
)

// Each position is relative to info. Offsets written into the final directory
// are relative to the block, so growing or pinning the block keeps them valid.
type wireSpan struct{ at, size int }

type wireHeaderDecoder struct {
	fields *sharedFields
	info   []byte
	base   int
	pos    int
	pairs  int

	strings   [wireBlockStrSlots]uint16
	ints      [wireBlockIntSlots]uint16
	shortKeys uint64
}

// ReadHeaderInfo fills the final block data area when the input can copy
// exactly one section without consuming a short or timed-out read.
func (ti *transInfo) ReadHeaderInfo(in bufiox.Reader, size int) ([]byte, error) {
	if size <= 0 || size > wireBlockMaxInfo || ti.shared == nil || ti.shared.occupied() {
		return nil, nil
	}
	r, ok := in.(interface{ ReadBinaryFull([]byte) (bool, error) })
	if !ok {
		return nil, nil
	}
	b := &ti.shared.block
	if !b.ensure(size) {
		return nil, nil
	}
	dst := b.data[b.dataEnd : b.dataEnd+size]
	used, err := r.ReadBinaryFull(dst)
	if err != nil || !used {
		return nil, err
	}
	if wireHeaderDiagEnabled {
		wireHeaderStats.filled.Add(1)
	}
	return dst, nil
}

// DecodeHeaderBlock is called with the message still private to the decoder.
// Request and response blocks share the same wire section; an occupied block
// is merged by the ordinary per-entry decoder instead.
func (ti *transInfo) DecodeHeaderBlock(info []byte, fieldsAt int) bool {
	s := ti.shared
	if s == nil || s.occupied() || fieldsAt < 0 || fieldsAt > len(info) {
		return false
	}
	if wireHeaderDiagEnabled {
		wireHeaderStats.infoBytes.Add(uint64(len(info)))
	}
	if len(info) > wireBlockMaxInfo {
		if wireHeaderDiagEnabled {
			wireHeaderStats.tooLarge.Add(1)
		}
		return false
	}
	b := &s.block
	if !b.ensure(len(info)) {
		return false
	}
	base := b.dataEnd
	d := wireHeaderDecoder{fields: s, info: info, base: base, pos: fieldsAt}
	if len(info) > 0 && &info[0] != &b.data[base] {
		copy(b.data[base:], info)
	}
	// The owning accessors copy only the requested entries into the arena
	// lazily, so client Egress responses and pure borrowed paths do not pay
	// a per-decode copy. set() and the native journal append beyond this
	// section, so live entry offsets stay valid.
	s.ownedArena = nil
	b.dataEnd = base + len(info)
	b.used = true
	if !d.decode() {
		if wireHeaderDiagEnabled {
			if d.pairs > wireBlockMaxPairs {
				wireHeaderStats.tooMany.Add(1)
			} else {
				wireHeaderStats.replay.Add(1)
			}
		}
		s.reset()
		return false
	}
	b.seal()
	b.shortKeys, b.shortKeysKnown = d.shortKeys, true
	b.metaMaskValid = b.count <= 64
	b.metaMaskExtValid = b.count <= 256
	b.metaMaskCount = b.count
	if wireHeaderDiagEnabled {
		recordWireHeader(d.pairs, false)
	}
	return true
}

func (d *wireHeaderDecoder) decode() bool {
	for d.pos < len(d.info) {
		group := ttheader.InfoIDType(d.info[d.pos])
		d.pos++
		if group == ttheader.InfoIDPadding {
			continue
		}
		n, extra := 1, 0
		switch group {
		case ttheader.InfoIDKeyValue, ttheader.InfoIDIntKeyValue:
			count, ok := d.readUint16()
			if !ok {
				return false
			}
			n = int(count)
			// Even an empty key/value pair needs at least four bytes.
			if n > (len(d.info)-d.pos)/4 {
				return false
			}
		case ttheader.InfoIDACLToken:
			// An implicit key only occupies extra space on its first insertion.
			extra = len(ttheader.GDPRToken)
		default:
			return false
		}
		d.pairs += n
		if d.pairs > wireBlockMaxPairs || !d.fields.block.ensure(n*headerBlockEntrySize+extra) {
			return false
		}
		for i := 0; i < n; i++ {
			if group == ttheader.InfoIDIntKeyValue {
				if !d.addInt() {
					return false
				}
			} else if !d.addString(group == ttheader.InfoIDACLToken) {
				return false
			}
		}
	}
	return true
}

func (d *wireHeaderDecoder) readUint16() (uint16, bool) {
	if len(d.info)-d.pos < 2 {
		return 0, false
	}
	n := binary.BigEndian.Uint16(d.info[d.pos:])
	d.pos += 2
	return n, true
}

func (d *wireHeaderDecoder) readSpan() (wireSpan, bool) {
	n, ok := d.readUint16()
	if !ok || int(n) > len(d.info)-d.pos {
		return wireSpan{}, false
	}
	v := wireSpan{d.pos, int(n)}
	d.pos += v.size
	return v, true
}

func (d *wireHeaderDecoder) addInt() bool {
	id, ok := d.readUint16()
	if !ok {
		return false
	}
	value, ok := d.readSpan()
	if !ok {
		return false
	}
	fixed := int(id)
	var dynamic *uint16
	if id >= headerBlockIntSlots {
		fixed = -1
		index := int(id) & (wireBlockIntSlots - 1)
		probes := 0
		for d.ints[index] != 0 && binary.LittleEndian.Uint16(d.fields.entry(int(d.ints[index]) - 1)[2:]) != id {
			probes++
			if probes >= wireBlockIntSlots {
				return false
			}
			index = (index + 1) & (wireBlockIntSlots - 1)
		}
		dynamic = &d.ints[index]
	}
	var metadata uint8
	if !d.fields.response && int(id) < len(headerMetadataSlot) {
		metadata = headerMetadataSlot[id]
	}
	_, intKind := d.fields.kinds()
	d.store(intKind, id, fixed, dynamic, wireSpan{}, value, metadata, false, false)
	return true
}

func (d *wireHeaderDecoder) addString(implicitACL bool) bool {
	key := ttheader.GDPRToken
	var keySpan wireSpan
	if !implicitACL {
		var ok bool
		keySpan, ok = d.readSpan()
		if !ok {
			return false
		}
		key = view(d.info[keySpan.at : keySpan.at+keySpan.size])
	}
	value, ok := d.readSpan()
	if !ok {
		return false
	}
	fixed := headerBlockStringSlot(key)
	if len(key) > 0 && len(key) <= 8 {
		d.shortKeys |= shortKeyBit(key)
	}
	var dynamic *uint16
	if fixed < 0 {
		hash := uint32(maphash.String(wireHeaderSeed, key))
		index := int(hash & (wireBlockStrSlots - 1))
		for d.strings[index] != 0 && d.fields.span(d.fields.entry(int(d.strings[index]) - 1)[8:]) != key {
			index = (index + 1) & (wireBlockStrSlots - 1)
		}
		dynamic = &d.strings[index]
	}
	var metadata uint8
	if !d.fields.response {
		switch key {
		case ttheader.GDPRToken:
			metadata = 16
		case "RPC_TRANSIT_secondary-acl-token":
			metadata = 17
		}
	}
	strKind, _ := d.fields.kinds()
	_, _, isMeta := metaKeyCategory(key)
	d.store(strKind, 0, fixed, dynamic, keySpan, value, metadata, implicitACL, isMeta)
	return true
}

// fixed identifies a v3 ABI slot. Other keys use a decode-local slot pointing
// to the first occurrence. The caller reserved directory and implicit-key space
// for the entire group, so storing a record cannot relocate the block.
func (d *wireHeaderDecoder) store(kind, id uint16, fixed int, dynamic *uint16, key, value wireSpan, metadata uint8, implicitACL, isMeta bool) {
	b := &d.fields.block
	var slot []byte
	var ordinal uint16
	if fixed >= 0 {
		slot = b.data[headerBlockSlots+2*fixed:]
		ordinal = binary.LittleEndian.Uint16(slot)
	} else {
		ordinal = *dynamic
	}
	if ordinal == 0 {
		b.count++
		ordinal = uint16(b.count)
		entry := d.fields.entry(b.count - 1)
		keyAt := uint32(d.base + key.at)
		if implicitACL {
			keyAt = b.put(ttheader.GDPRToken)
			key.size = len(ttheader.GDPRToken)
		}
		binary.LittleEndian.PutUint16(entry, kind)
		binary.LittleEndian.PutUint16(entry[2:], id)
		binary.LittleEndian.PutUint32(entry[4:], 0)
		binary.LittleEndian.PutUint32(entry[8:], keyAt)
		binary.LittleEndian.PutUint32(entry[12:], uint32(key.size))
		if fixed >= 0 {
			binary.LittleEndian.PutUint16(slot, ordinal)
		} else {
			*dynamic = ordinal
		}
		if isMeta {
			b.hasForwardMeta = true
			if b.count <= 256 {
				b.setMetaMaskBit(b.count - 1)
			}
		}
	}
	entry := d.fields.entry(int(ordinal) - 1)
	valueAt := uint32(d.base + value.at)
	binary.LittleEndian.PutUint32(entry[16:], valueAt)
	binary.LittleEndian.PutUint32(entry[20:], uint32(value.size))
	if metadata > 0 && metadata <= headerBlockMetadataFields {
		b.setMetadata(int(metadata-1), valueAt, value.size)
	}
}

// Store one complete v3 directory record on insertion. Duplicates only update
// the value span; their original ordinal, kind and key remain observable.
