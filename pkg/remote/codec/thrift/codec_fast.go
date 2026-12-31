/*
 * Copyright 2024 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package thrift

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/internal/utils/safemcache"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec"
	"github.com/cloudwego/kitex/pkg/remote/codec/perrors"
)

// ThriftMsgFastCodec ...
// Deprecated: use `github.com/cloudwego/gopkg/protocol/thrift.FastCodec`
type ThriftMsgFastCodec = thrift.FastCodec

func fastCodecAvailable(data interface{}) bool {
	_, ok := data.(thrift.FastCodec)
	return ok
}

// fastMarshalDirectEnabled controls the direct response encode path. It is on
// by default; KITEX_FAST_MARSHAL_DIRECT=0 selects the exact BLength path.
var (
	fastMarshalDirectOnce    sync.Once
	fastMarshalDirectEnabled bool
	// fastMarshalHints maps typeKey (*abi.Type uintptr) to the last observed
	// payload length (without the message begin). It is only a hint: an
	// underestimate triggers a retry with a larger buffer, never a short write.
	fastMarshalHints sync.Map // uintptr -> *fastMarshalEntry
	// fastMarshalTable is a bounded (<=256 entries) copy-on-write snapshot in
	// front of fastMarshalHints so multi-method servers perform zero atomic
	// stores in steady state.
	fastMarshalTable atomic.Pointer[fastMarshalSnapshot]
	fastMarshalCOWMu sync.Mutex
	// counters for tests and diagnostics
	fastMarshalHits      int64
	fastMarshalFallbacks int64
	fastMarshalRetries   int64
	// fastMarshalStats enables the counters above. Production leaves it off so
	// the encode hot path does not add to one cache line shared by all workers;
	// the codec tests turn it on.
	fastMarshalStats atomic.Bool
)

const (
	fastMarshalHintSlackDiv = 8
	fastMarshalHintSlackMin = 512
	fastMarshalMaxHint      = 64 << 20
	// fastMarshalMaxEstimate bounds the payload size served by the estimate
	// paths. A larger high-water is clamped to this value instead of
	// disabling the path: the direct path commits the actual length with
	// MallocAck, so a small response still avoids the BLength walk.
	fastMarshalMaxEstimate = 1 << 20
	// fastMarshalBaseRecoverHits is the initial consecutive small-hit streak
	// required before halving an oversized hint (only when reserving beyond the
	// writer's free capacity). If a bounds-panic retry occurs after a decay,
	// the entry's threshold doubles up to fastMarshalMaxRecoverHits so bimodal
	// workloads auto-stabilize to near-zero retries.
	fastMarshalBaseRecoverHits = 32
	fastMarshalMaxRecoverHits  = 512
	// fastMarshalCapSpillRecoverHits caps the decay streak on pre-allocated
	// block writers (e.g. ingressio.writeBuffer, writeSmallStreak=16) whenever
	// usable spills past freePayload, so a >256 KiB hint halves back into the
	// primary block before the writer recycles the cold overflow block.
	fastMarshalCapSpillRecoverHits = 8
	// fastMarshalMinDecaySize is the smallest non-free reservation worth
	// decaying on writers without a larger pre-allocated block.
	fastMarshalMinDecaySize = 8 * 1024

	// The direct path commits the actual written length with MallocAck, so its
	// reservation only needs a small growth margin. A larger slack would be
	// discarded but still counted as output-buffer allocation.
	fastMarshalDirectSlackDiv = 64
	fastMarshalDirectSlackMin = 256
)

func fastMarshalDirectOn() bool {
	fastMarshalDirectOnce.Do(func() {
		fastMarshalDirectEnabled = remote.FastMarshalDirectEnabled()
	})
	return fastMarshalDirectEnabled
}

// fastMarshalDirectCapWriter is an optional structural extension to
// remote.FastMarshalDirectWriter for writers backed by a pre-allocated
// reusable block (such as ingressio.writeBuffer). DirectFreeCap returns the
// contiguous byte capacity already available in the current block without
// allocating an extra block.
type fastMarshalDirectCapWriter interface {
	DirectFreeCap() int
}

// fastMarshalDirectBaselineWriter is an optional extension for size-class
// pooled writers (such as ingressio.writeBuffer). DirectBaselineCap reports
// the remaining capacity inside the smallest baseline pool class so an
// oversized adaptive estimate decays back to the baseline class instead of
// treating a transiently borrowed larger block as free capacity.
type fastMarshalDirectBaselineWriter interface {
	DirectBaselineCap() int
}

type fastMarshalEntry struct {
	typ   reflect.Type
	value int64
	// smallStreak counts consecutive direct hits whose payload was far below
	// an allocated (usable > freePayload) reservation.
	smallStreak int32
	// streakMax tracks the largest written payload observed during the current
	// smallStreak window so halving never drops below recently seen payloads.
	streakMax int64
	// recoverHits is the current adaptive streak threshold for this type.
	recoverHits int32
	// decayedSinceGrow marks that e.value was lowered by noteFastMarshalHit and
	// has not yet triggered a retry backoff.
	decayedSinceGrow int32
}

func newFastMarshalEntry(key reflect.Type) *fastMarshalEntry {
	return &fastMarshalEntry{
		typ:         key,
		recoverHits: fastMarshalBaseRecoverHits,
	}
}

const fastMarshalTableMax = 256

type efaceHeader struct {
	typ  uintptr
	data unsafe.Pointer
}

func typeKeyOf(v any) uintptr {
	if v == nil {
		return 0
	}
	return (*efaceHeader)(unsafe.Pointer(&v)).typ
}

func reflectTypeKey(rt reflect.Type) uintptr {
	if rt == nil {
		return 0
	}
	return uintptr((*efaceHeader)(unsafe.Pointer(&rt)).data)
}

type fastMarshalSlot struct {
	typ   uintptr
	entry *fastMarshalEntry
}

type fastMarshalSnapshot struct {
	slots []fastMarshalSlot
	mask  uintptr
	count int
}

func fastMarshalSlotIndex(key, mask uintptr) uintptr {
	return ((key >> 4) ^ (key >> 12) ^ (key >> 20)) & mask
}

func (s *fastMarshalSnapshot) lookup(key uintptr) *fastMarshalEntry {
	slots := s.slots
	mask := s.mask
	idx := fastMarshalSlotIndex(key, mask)
	for i := uintptr(0); i < uintptr(len(slots)); i++ {
		sl := slots[(idx+i)&mask]
		if sl.typ == key {
			return sl.entry
		}
		if sl.typ == 0 {
			return nil
		}
	}
	return nil
}

func fastMarshalHintByKey(key uintptr) (*fastMarshalEntry, int, bool) {
	if key == 0 {
		return nil, 0, false
	}
	if snap := fastMarshalTable.Load(); snap != nil {
		if e := snap.lookup(key); e != nil {
			return e, int(atomic.LoadInt64(&e.value)), true
		}
	}
	if v, ok := fastMarshalHints.Load(key); ok {
		e := v.(*fastMarshalEntry)
		publishFastMarshalCOW(key, e)
		return e, int(atomic.LoadInt64(&e.value)), true
	}
	return nil, 0, false
}

func fastMarshalHint(rt reflect.Type) (*fastMarshalEntry, int, bool) {
	return fastMarshalHintByKey(reflectTypeKey(rt))
}

func loadOrCreateFastMarshalEntryForType(key uintptr, rt reflect.Type) *fastMarshalEntry {
	if snap := fastMarshalTable.Load(); snap != nil {
		if e := snap.lookup(key); e != nil {
			return e
		}
	}
	if v, ok := fastMarshalHints.Load(key); ok {
		e := v.(*fastMarshalEntry)
		publishFastMarshalCOW(key, e)
		return e
	}
	v, _ := fastMarshalHints.LoadOrStore(key, newFastMarshalEntry(rt))
	e := v.(*fastMarshalEntry)
	publishFastMarshalCOW(key, e)
	return e
}

func loadOrCreateFastMarshalEntryByKey(key uintptr, v any) *fastMarshalEntry {
	if snap := fastMarshalTable.Load(); snap != nil {
		if e := snap.lookup(key); e != nil {
			return e
		}
	}
	if ld, ok := fastMarshalHints.Load(key); ok {
		e := ld.(*fastMarshalEntry)
		publishFastMarshalCOW(key, e)
		return e
	}
	return loadOrCreateFastMarshalEntryForType(key, reflect.TypeOf(v))
}

func publishFastMarshalCOW(key uintptr, e *fastMarshalEntry) {
	if key == 0 {
		return
	}
	if old := fastMarshalTable.Load(); old != nil && old.count >= fastMarshalTableMax {
		return
	}
	fastMarshalCOWMu.Lock()
	defer fastMarshalCOWMu.Unlock()
	old := fastMarshalTable.Load()
	if old != nil {
		if old.count >= fastMarshalTableMax || old.lookup(key) != nil {
			return
		}
	}
	newCount := 1
	if old != nil {
		newCount = old.count + 1
	}
	capSlots := 8
	for capSlots < newCount*2 {
		capSlots <<= 1
	}
	mask := uintptr(capSlots - 1)
	slots := make([]fastMarshalSlot, capSlots)
	if old != nil {
		for _, sl := range old.slots {
			if sl.typ == 0 {
				continue
			}
			idx := fastMarshalSlotIndex(sl.typ, mask)
			for slots[idx].typ != 0 {
				idx = (idx + 1) & mask
			}
			slots[idx] = sl
		}
	}
	idx := fastMarshalSlotIndex(key, mask)
	for slots[idx].typ != 0 {
		idx = (idx + 1) & mask
	}
	slots[idx] = fastMarshalSlot{typ: key, entry: e}
	fastMarshalTable.Store(&fastMarshalSnapshot{
		slots: slots,
		mask:  mask,
		count: newCount,
	})
}

// noteFastMarshalHit smoothly halves an oversized hint after an adaptive run
// of small payloads. Steady-state hits exit before querying optional baseline
// cap interfaces or dividing.
func noteFastMarshalHit(out remote.ByteBuffer, e *fastMarshalEntry, hint, usable, written, freePayload, beginLen int) {
	noteFastMarshalHitFast(out, nil, e, hint, usable, written, freePayload, beginLen)
}

func noteFastMarshalHitFast(out remote.ByteBuffer, fdw codec.FastDirectWriteBuffer, e *fastMarshalEntry, hint, usable, written, freePayload, beginLen int) {
	if written <= 0 || written*4 >= usable || usable <= fastMarshalMinDecaySize {
		if atomic.LoadInt32(&e.smallStreak) != 0 {
			atomic.StoreInt32(&e.smallStreak, 0)
			atomic.StoreInt64(&e.streakMax, 0)
		}
		return
	}
	hasBaseline := false
	floor := fastMarshalMinDecaySize
	if fdw != nil {
		hasBaseline = true
		baseCap := fdw.DirectBaselineCap()
		if baseCap > beginLen+fastMarshalDirectSlackMin {
			raw := baseCap - beginLen - fastMarshalDirectSlackMin
			if f := raw - raw/(fastMarshalDirectSlackDiv+1); f > floor {
				floor = f
			}
		}
	} else if bw, ok := out.(fastMarshalDirectBaselineWriter); ok {
		hasBaseline = true
		baseCap := bw.DirectBaselineCap()
		if baseCap > beginLen+fastMarshalDirectSlackMin {
			raw := baseCap - beginLen - fastMarshalDirectSlackMin
			if f := raw - raw/(fastMarshalDirectSlackDiv+1); f > floor {
				floor = f
			}
		}
	} else if freePayload > floor {
		floor = freePayload
	}
	if usable <= floor {
		if atomic.LoadInt32(&e.smallStreak) != 0 {
			atomic.StoreInt32(&e.smallStreak, 0)
			atomic.StoreInt64(&e.streakMax, 0)
		}
		return
	}
	for {
		prev := atomic.LoadInt64(&e.streakMax)
		if int64(written) <= prev {
			break
		}
		if atomic.CompareAndSwapInt64(&e.streakMax, prev, int64(written)) {
			break
		}
	}
	limit := atomic.LoadInt32(&e.recoverHits)
	if limit <= 0 {
		limit = fastMarshalBaseRecoverHits
	}
	if freePayload > 0 && (!hasBaseline || usable > freePayload) && limit > fastMarshalCapSpillRecoverHits {
		limit = fastMarshalCapSpillRecoverHits
	}
	if atomic.AddInt32(&e.smallStreak, 1) < limit {
		return
	}
	if atomic.SwapInt32(&e.smallStreak, 0) < limit {
		return
	}
	winMax := int(atomic.SwapInt64(&e.streakMax, 0))
	if winMax < written {
		winMax = written
	}
	next := usable / 2
	if next < winMax {
		next = winMax
	}
	if !hasBaseline && freePayload > 0 && winMax <= freePayload && next <= freePayload+4096 {
		next = freePayload
	}
	// Compare against the pre-decay hint so a stale decay cannot overwrite a
	// fresher concurrent growFastMarshalHint above hint.
	if hint > next && atomic.CompareAndSwapInt64(&e.value, int64(hint), int64(next)) {
		atomic.StoreInt32(&e.decayedSinceGrow, 1)
	}
}

// noteFastMarshalRetry backs off decay aggressiveness whenever a bounds panic
// occurs after a previous decay, so bimodal/variable-size payloads converge to
// near-zero retries automatically without manual per-service thresholds.
func noteFastMarshalRetry(e *fastMarshalEntry) {
	if atomic.LoadInt32(&e.smallStreak) != 0 {
		atomic.StoreInt32(&e.smallStreak, 0)
		atomic.StoreInt64(&e.streakMax, 0)
	}
	if !atomic.CompareAndSwapInt32(&e.decayedSinceGrow, 1, 0) {
		return
	}
	for {
		cur := atomic.LoadInt32(&e.recoverHits)
		if cur <= 0 {
			cur = fastMarshalBaseRecoverHits
		}
		if cur >= fastMarshalMaxRecoverHits {
			return
		}
		next := cur * 2
		if next > fastMarshalMaxRecoverHits {
			next = fastMarshalMaxRecoverHits
		}
		if atomic.CompareAndSwapInt32(&e.recoverHits, cur, next) {
			return
		}
	}
}

func growFastMarshalHint(e *fastMarshalEntry, payloadLen int) {
	if payloadLen <= 0 || payloadLen > fastMarshalMaxHint {
		return
	}
	for {
		old := atomic.LoadInt64(&e.value)
		if int64(payloadLen) <= old {
			return
		}
		if atomic.CompareAndSwapInt64(&e.value, old, int64(payloadLen)) {
			atomic.StoreInt32(&e.decayedSinceGrow, 0)
			return
		}
	}
}

func storeFastMarshalHint(rt reflect.Type, payloadLen int) {
	if payloadLen <= 0 || payloadLen > fastMarshalMaxHint || rt == nil {
		return
	}
	e := loadOrCreateFastMarshalEntryForType(reflectTypeKey(rt), rt)
	growFastMarshalHint(e, payloadLen)
}

func storeFastMarshalHintByKey(key uintptr, v any, payloadLen int) {
	if payloadLen <= 0 || payloadLen > fastMarshalMaxHint || key == 0 {
		return
	}
	e := loadOrCreateFastMarshalEntryByKey(key, v)
	growFastMarshalHint(e, payloadLen)
}

type fastDirectCapWriter interface {
	remote.NocopyWrite
	remote.FastMarshalDirectWriter
	DirectFreeCap() int
}

// fastMarshalDirect encodes into the output writer's unpublished reservation
// instead of a scratch buffer. When the writer implements DirectFreeCap() int
// (fdw or fastMarshalDirectCapWriter), it borrows at least the writer's zero-cost free
// capacity (capped by fastMarshalMaxEstimate), avoiding allocation and bounds
// panics for all payloads that fit in the existing block (including cold start).
func fastMarshalDirect(out remote.ByteBuffer, fdw codec.FastDirectWriteBuffer, nw remote.NocopyWrite, cw fastMarshalDirectCapWriter,
	methodName string, msgType remote.MessageType, seqID int32, msg thrift.FastCodec, beginLen int,
	e *fastMarshalEntry, hint int,
) (error, bool) {
	freePayload := 0
	if fdw != nil {
		freeCap := fdw.DirectFreeCap()
		if freeCap > beginLen {
			freePayload = freeCap - beginLen
			if freePayload > fastMarshalMaxEstimate {
				freePayload = fastMarshalMaxEstimate
			}
		}
	} else if cw != nil {
		freeCap := cw.DirectFreeCap()
		if freeCap > beginLen {
			freePayload = freeCap - beginLen
			if freePayload > fastMarshalMaxEstimate {
				freePayload = fastMarshalMaxEstimate
			}
		}
	} else if capW, ok := out.(fastMarshalDirectCapWriter); ok {
		freeCap := capW.DirectFreeCap()
		if freeCap > beginLen {
			freePayload = freeCap - beginLen
			if freePayload > fastMarshalMaxEstimate {
				freePayload = fastMarshalMaxEstimate
			}
		}
	}
	if e == nil || hint <= 0 {
		key := typeKeyOf(msg)
		var ok bool
		if e == nil {
			e, hint, ok = fastMarshalHintByKey(key)
		} else {
			hint = int(atomic.LoadInt64(&e.value))
			ok = true
		}
		if !ok || hint <= 0 {
			if freePayload <= 0 {
				return nil, false
			}
			if e == nil {
				e = loadOrCreateFastMarshalEntryByKey(key, msg)
			}
			hint = int(atomic.LoadInt64(&e.value))
		}
	}
	usable := hint
	if usable > fastMarshalMaxEstimate {
		usable = fastMarshalMaxEstimate
	}
	size := 0
	if freePayload > 0 && usable <= freePayload {
		// Already fits inside the writer's zero-cost block: borrow exactly
		// freePayload so slack never spills over the block boundary into an
		// extra heap allocation.
		size = freePayload
	} else if usable > 0 {
		size = usable + usable/fastMarshalDirectSlackDiv + fastMarshalDirectSlackMin
	}
	var (
		prior int
		buf   []byte
		err   error
	)
	if fdw != nil {
		prior = fdw.WrittenLen()
		buf, err = fdw.Malloc(beginLen + size)
	} else {
		prior = out.WrittenLen()
		buf, err = out.Malloc(beginLen + size)
	}
	// One reservation for the message begin and the payload: the begin is
	// written into the head of the same block, so the direct-TX sender sees
	// one contiguous segment instead of two allocations.
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Malloc failed: %s", err.Error())), true
	}
	offset := thrift.Binary.WriteMessageBegin(buf, methodName, thrift.TMessageType(msgType), seqID)
	payload := buf[beginLen:]
	written, panicked := 0, false
	func() {
		defer func() {
			if r := recover(); r != nil {
				if re, ok := r.(runtime.Error); ok && (strings.Contains(re.Error(), "bounds out of range") || strings.Contains(re.Error(), "index out of range")) {
					panicked = true
					return
				}
				panic(r)
			}
		}()
		// Custom FastCodec implementations must write exactly BLength bytes;
		// a short or mismatched length cannot be recovered by the direct path.
		if fdw != nil {
			written = msg.FastWriteNocopy(payload, fdw)
		} else {
			written = msg.FastWriteNocopy(payload, nw)
		}
	}()
	if !panicked {
		// String bodies went through WriteDirect and are linked into the
		// output, so they are not part of the bytes written into the
		// reservation. The writer's malloc length grew by exactly those bytes.
		var direct int
		if fdw != nil {
			direct = fdw.WrittenLen() - (prior + beginLen + size)
			if err := fdw.MallocAck(prior + offset + written + direct); err != nil {
				return err, true
			}
		} else {
			direct = out.WrittenLen() - (prior + beginLen + size)
			if err := nw.MallocAck(prior + offset + written + direct); err != nil {
				return err, true
			}
		}
		// Only the contiguous part is what the reservation must fit next
		// time; the direct-linked bodies are counted by the writer.
		if written > hint {
			growFastMarshalHint(e, written)
		}
		noteFastMarshalHitFast(out, fdw, e, hint, usable, written, freePayload, beginLen)
		if fastMarshalStats.Load() {
			atomic.AddInt64(&fastMarshalHits, 1)
		}
		return nil, true
	}
	// The headers outgrew the mark. Re-encoding into a doubled reservation
	// would repeat the whole encode, so keep the message begin and switch
	// to the exact-size path: one BLength walk plus one zero-copy encode.
	atomic.AddInt64(&fastMarshalRetries, 1)
	if fdw != nil {
		if err := fdw.MallocAck(prior + offset); err != nil {
			return err, true
		}
	} else if err := nw.MallocAck(prior + offset); err != nil {
		return err, true
	}
	payloadLen := msg.BLength()
	if fdw != nil {
		payload, err = fdw.Malloc(payloadLen)
	} else {
		payload, err = out.Malloc(payloadLen)
	}
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Malloc failed: %s", err.Error())), true
	}
	var reserved, inline int
	if fdw != nil {
		reserved = fdw.WrittenLen()
		inline = msg.FastWriteNocopy(payload, fdw)
		if inline <= 0 || inline+(fdw.WrittenLen()-reserved) != payloadLen {
			inline = payloadLen
		}
		if err := fdw.MallocAck(prior + offset + payloadLen); err != nil {
			return err, true
		}
	} else {
		reserved = out.WrittenLen()
		inline = msg.FastWriteNocopy(payload, nw)
		if inline <= 0 || inline+(out.WrittenLen()-reserved) != payloadLen {
			inline = payloadLen
		}
		if err := nw.MallocAck(prior + offset + payloadLen); err != nil {
			return err, true
		}
	}
	if inline <= fastMarshalMaxEstimate {
		noteFastMarshalRetry(e)
	}
	if inline > hint {
		growFastMarshalHint(e, inline)
	}
	atomic.AddInt64(&fastMarshalFallbacks, 1)
	return nil, true
}

func fastMarshalExact(out remote.ByteBuffer, fdw codec.FastDirectWriteBuffer, nw remote.NocopyWrite,
	methodName string, msgType remote.MessageType, seqID int32, msg thrift.FastCodec,
	msgBeginLen int, exactPayloadLen int, recordHint bool,
) error {
	payloadLen := exactPayloadLen
	if payloadLen < 0 {
		if !recordHint {
			if prepLen, ok := takePreparedPayloadSize(out); ok {
				payloadLen = prepLen
			} else {
				payloadLen = msg.BLength()
			}
		} else {
			payloadLen = msg.BLength()
		}
	}
	var (
		buf []byte
		err error
	)
	if fdw != nil {
		buf, err = fdw.Malloc(msgBeginLen + payloadLen)
	} else {
		buf, err = out.Malloc(msgBeginLen + payloadLen)
	}
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Malloc failed: %s", err.Error()))
	}
	// If fast write enabled, the underlying buffer maybe large than the correct buffer,
	// so we need to save the mallocLen before fast write and correct the real mallocLen after codec
	var (
		mallocLen int
		offset    int
		inline    int
	)
	if fdw != nil {
		mallocLen = fdw.WrittenLen()
		offset = thrift.Binary.WriteMessageBegin(buf, methodName, thrift.TMessageType(msgType), seqID)
		inline = msg.FastWriteNocopy(buf[offset:], fdw)
		if recordHint {
			if inline <= 0 || inline+(fdw.WrittenLen()-mallocLen) != payloadLen {
				inline = payloadLen
			}
			key := typeKeyOf(msg)
			if _, h, ok := fastMarshalHintByKey(key); !ok || inline > h {
				storeFastMarshalHintByKey(key, msg, inline)
			}
		}
		return fdw.MallocAck(mallocLen)
	}
	mallocLen = out.WrittenLen()
	offset = thrift.Binary.WriteMessageBegin(buf, methodName, thrift.TMessageType(msgType), seqID)
	inline = msg.FastWriteNocopy(buf[offset:], nw)
	if recordHint {
		if inline <= 0 || inline+(out.WrittenLen()-mallocLen) != payloadLen {
			inline = payloadLen
		}
		key := typeKeyOf(msg)
		if _, h, ok := fastMarshalHintByKey(key); !ok || inline > h {
			storeFastMarshalHintByKey(key, msg, inline)
		}
	}
	if nw == nil {
		// if nw is nil, FastWrite will act in Copy mode.
		return nil
	}
	return nw.MallocAck(mallocLen)
}

// encodeFastThrift encode with the FastCodec way
func fastMarshal(out remote.ByteBuffer, methodName string, msgType remote.MessageType, seqID int32, msg thrift.FastCodec, allowDirect bool) error {
	var nw remote.NocopyWrite
	var cw fastMarshalDirectCapWriter
	direct := false
	if allowDirect && msgType != remote.Call {
		if dcw, ok := out.(fastDirectCapWriter); ok {
			cw = dcw
			nw = dcw
			direct = fastMarshalDirectOn()
		}
	}
	if nw == nil {
		nw, _ = out.(remote.NocopyWrite)
		if allowDirect && nw != nil {
			_, directSafe := out.(remote.FastMarshalDirectWriter)
			direct = directSafe && fastMarshalDirectOn()
		}
	}
	// nocopy write is a special implementation of linked buffer, only bytebuffer implement NocopyWrite do FastWrite
	msgBeginLen := thrift.Binary.MessageBeginLength(methodName)
	// The exact-size path needs a full BLength walk over the message. The
	// direct path links large string bodies into the output and is the
	// default for verified writers; KITEX_FAST_MARSHAL_DIRECT=0 selects the
	// exact BLength path.
	if direct {
		if err, done := fastMarshalDirect(out, nil, nw, cw, methodName, msgType, seqID, msg, msgBeginLen, nil, 0); done {
			return err
		}
	}
	return fastMarshalExact(out, nil, nw, methodName, msgType, seqID, msg, msgBeginLen, -1, direct)
}

func fastUnmarshal(trans bufiox.Reader, data interface{}, dataLen int, checkSize bool) error {
	return fastUnmarshalCodec(trans, data.(thrift.FastCodec), dataLen, checkSize)
}

func fastUnmarshalCodec(trans bufiox.Reader, msg thrift.FastCodec, dataLen int, checkSize bool) error {
	if dataLen > 0 {
		buf, err := trans.Next(dataLen)
		if err != nil {
			return remote.NewTransError(remote.ProtocolError, err)
		}
		n, err := msg.FastRead(buf)
		if err != nil {
			return remote.NewTransError(remote.ProtocolError, err)
		}
		if checkSize {
			return checkThriftSize(n, dataLen)
		}
		return nil
	}
	buf, err := skipThriftStruct(trans)
	if err != nil {
		return err
	}
	_, err = msg.FastRead(buf)
	if err != nil {
		return remote.NewTransError(remote.ProtocolError, err).AppendMessage("caught in FastCodec using SkipDecoder Buffer")
	}
	return err
}

// NOTE: only used by `marshalThriftData`
func fastMarshalData(data interface{}) (buf []byte, err error) {
	msg := data.(thrift.FastCodec)
	payloadSize := msg.BLength()
	payload := safemcache.Malloc(payloadSize)
	msg.FastWriteNocopy(payload, nil)
	return payload, nil
}
