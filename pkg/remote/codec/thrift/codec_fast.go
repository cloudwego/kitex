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
	"os"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/internal/utils/safemcache"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec/perrors"
)

// ThriftMsgFastCodec ...
// Deprecated: use `github.com/cloudwego/gopkg/protocol/thrift.FastCodec`
type ThriftMsgFastCodec = thrift.FastCodec

func fastCodecAvailable(data interface{}) bool {
	_, ok := data.(thrift.FastCodec)
	return ok
}

// fastMarshalEstimateEnabled controls the estimated-size fast path. It is on by
// default and can be disabled with KITEX_FAST_MARSHAL_ESTIMATE=0 for A/B runs.
var (
	fastMarshalEstimateOnce    sync.Once
	fastMarshalEstimateEnabled bool
	fastMarshalDirectOnce      sync.Once
	fastMarshalDirectEnabled   bool
	// fastMarshalHints maps the concrete message type to the last observed
	// payload length (without the message begin). It is only a hint: an
	// underestimate triggers a retry with a larger buffer, never a short write.
	fastMarshalHints sync.Map // reflect.Type -> *fastMarshalEntry
	// fastMarshalRecent is a single-slot cache in front of the sync.Map. The
	// steady state repeats one response type, so this removes two map lookups
	// per request.
	fastMarshalRecent atomic.Pointer[fastMarshalEntry]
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
	fastMarshalMaxAttempts  = 3
	// fastMarshalMaxEstimate bounds the payload size served by the estimate
	// paths. A larger high-water is clamped to this value instead of
	// disabling the path: the direct path commits the actual length with
	// MallocAck, so a small response still avoids the BLength walk. After a
	// few consecutive small hits the hint is lowered again.
	fastMarshalMaxEstimate = 1 << 20
	// fastMarshalRecoverHits is the number of consecutive small hits that
	// lower an oversized hint back to the observed payload size.
	fastMarshalRecoverHits = 4

	// The direct path commits the actual written length with MallocAck, so its
	// reservation only needs a small growth margin. A larger slack would be
	// discarded but still counted as output-buffer allocation.
	fastMarshalDirectSlackDiv = 64
	fastMarshalDirectSlackMin = 256
)

func fastMarshalEstimateOn() bool {
	fastMarshalEstimateOnce.Do(func() {
		// The scratch path copies the whole payload and serializes on one
		// global pool. It is an explicit experiment only; the default keeps
		// the exact BLength + zero-copy path.
		switch os.Getenv("KITEX_FAST_MARSHAL_ESTIMATE") {
		case "1", "true", "on":
			fastMarshalEstimateEnabled = true
		default:
			fastMarshalEstimateEnabled = false
		}
	})
	return fastMarshalEstimateEnabled
}

func fastMarshalDirectOn() bool {
	fastMarshalDirectOnce.Do(func() {
		switch os.Getenv("KITEX_FAST_MARSHAL_DIRECT") {
		case "1", "true", "on":
			fastMarshalDirectEnabled = true
		default:
			fastMarshalDirectEnabled = false
		}
	})
	return fastMarshalDirectEnabled
}

type fastMarshalEntry struct {
	typ   reflect.Type
	value int64
	// smallStreak counts consecutive direct hits whose payload was far below
	// the reservation. It is only touched by the response encoder.
	smallStreak int32
}

func fastMarshalHint(key reflect.Type) (int, bool) {
	if e := fastMarshalRecent.Load(); e != nil && e.typ == key {
		return int(atomic.LoadInt64(&e.value)), true
	}
	if v, ok := fastMarshalHints.Load(key); ok {
		e := v.(*fastMarshalEntry)
		fastMarshalRecent.Store(e)
		return int(atomic.LoadInt64(&e.value)), true
	}
	return 0, false
}

// storeFastMarshalHint keeps a high-water mark per message type instead of the
// last payload length. Response sizes for one method vary per request, and a
// last-size hint makes most large responses miss, paying a discarded encode on
// every request. The reservation is committed with MallocAck, so an
// overestimate only widens the output buffer's capacity, not the bytes sent.
// noteFastMarshalHit lowers an oversized hint after a run of small payloads.
// The direct reservation was clamped to fastMarshalMaxEstimate, so a response
// well below it should not keep reserving a megabyte. The streak bounds the
// lowering: alternating large responses reset it and only pay one fallback.
func noteFastMarshalHit(key reflect.Type, usable, written int) {
	if usable <= fastMarshalMaxEstimate/4 || written <= 0 || written*4 >= usable {
		v, ok := fastMarshalHints.Load(key)
		if ok {
			atomic.StoreInt32(&v.(*fastMarshalEntry).smallStreak, 0)
		}
		return
	}
	v, ok := fastMarshalHints.Load(key)
	if !ok {
		return
	}
	e := v.(*fastMarshalEntry)
	if atomic.AddInt32(&e.smallStreak, 1) < fastMarshalRecoverHits {
		return
	}
	atomic.StoreInt32(&e.smallStreak, 0)
	atomic.StoreInt64(&e.value, int64(written))
	fastMarshalRecent.Store(e)
}

func storeFastMarshalHint(key reflect.Type, payloadLen int) {
	if payloadLen <= 0 || payloadLen > fastMarshalMaxHint {
		return
	}
	v, _ := fastMarshalHints.LoadOrStore(key, &fastMarshalEntry{typ: key})
	e := v.(*fastMarshalEntry)
	fastMarshalRecent.Store(e)
	for {
		old := atomic.LoadInt64(&e.value)
		if int64(payloadLen) <= old {
			return
		}
		if atomic.CompareAndSwapInt64(&e.value, old, int64(payloadLen)) {
			return
		}
	}
}

const (
	fastMarshalScratchRetain = 1 << 20
	fastMarshalScratchKeep   = 64
)

// fastMarshalScratchPool keeps encode scratch buffers across GC cycles. A
// sync.Pool would drop them on every GC, and this service allocates fast
// enough that the resulting 75 KB re-allocations would erase the win.
var fastMarshalScratchPool struct {
	mu   sync.Mutex
	bufs [][]byte
}

func getFastMarshalScratch(size int) []byte {
	p := &fastMarshalScratchPool
	p.mu.Lock()
	if n := len(p.bufs); n > 0 {
		buf := p.bufs[n-1]
		p.bufs = p.bufs[:n-1]
		p.mu.Unlock()
		if cap(buf) >= size {
			return buf[:size]
		}
		return make([]byte, size)
	}
	p.mu.Unlock()
	return make([]byte, size)
}

func putFastMarshalScratch(scratch []byte) {
	if cap(scratch) > fastMarshalScratchRetain {
		return
	}
	p := &fastMarshalScratchPool
	p.mu.Lock()
	if len(p.bufs) < fastMarshalScratchKeep {
		p.bufs = append(p.bufs, scratch[:0])
	}
	p.mu.Unlock()
}

// fastMarshalScratch encodes the payload into a reusable scratch buffer sized
// from the last observed payload length, then copies it into the output buffer
// in one exact-size Malloc. This removes the full BLength traversal that the
// exact-size path needs for every response. A size underestimate only panics
// inside the scratch slice bounds check, so the output buffer is never touched
// by a failed attempt. It reports false when the caller must fall back to the
// exact-size path.
func fastMarshalScratch(out bufiox.Writer, nw remote.NocopyWrite, key reflect.Type,
	methodName string, msgType remote.MessageType, seqID int32, msg thrift.FastCodec, beginLen int,
) (error, bool) {
	hint, ok := fastMarshalHint(key)
	if !ok || hint <= 0 {
		return nil, false
	}
	usable := hint
	if usable > fastMarshalMaxEstimate {
		usable = fastMarshalMaxEstimate
	}
	for attempt := 0; attempt < fastMarshalMaxAttempts; attempt++ {
		size := usable + usable/fastMarshalHintSlackDiv + fastMarshalHintSlackMin
		scratch := getFastMarshalScratch(size)
		written, panicked := 0, false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			written = msg.FastWriteNocopy(scratch, nil)
		}()
		if panicked {
			atomic.AddInt64(&fastMarshalRetries, 1)
			putFastMarshalScratch(scratch)
			hint *= 2
			continue
		}
		prior := out.WrittenLen()
		buf, err := out.Malloc(beginLen + written)
		if err != nil {
			putFastMarshalScratch(scratch)
			return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Malloc failed: %s", err.Error())), true
		}
		offset := thrift.Binary.WriteMessageBegin(buf, methodName, thrift.TMessageType(msgType), seqID)
		copy(buf[offset:], scratch[:written])
		putFastMarshalScratch(scratch)
		// The Malloc was exact, so there is nothing to discard. Keep the ack
		// symmetric with the exact-size path for buffers that track it.
		if err := nw.MallocAck(prior + offset + written); err != nil {
			return err, true
		}
		if written > hint {
			storeFastMarshalHint(key, written)
		}
		noteFastMarshalHit(key, usable, written)
		if fastMarshalStats.Load() {
			atomic.AddInt64(&fastMarshalHits, 1)
		}
		return nil, true
	}
	if fastMarshalStats.Load() {
		atomic.AddInt64(&fastMarshalFallbacks, 1)
	}
	return nil, false
}

// fastMarshalDirect encodes into the output writer's unpublished reservation
// instead of a scratch buffer. The message begin is reserved and written once;
// the payload attempt reserves the high-water-mark size and encodes with the
// nocopy writer, so string bodies are linked into the output rather than copied
// into the reservation. The committed length is the header bytes plus the
// linked bytes, read back from the writer's malloc length. A payload that
// outgrows the mark panics on the reservation slice; the reservation is
// discarded and the exact-size path runs instead. It reports false only when
// the estimate does not apply, before touching the output.
func fastMarshalDirect(out bufiox.Writer, nw remote.NocopyWrite, key reflect.Type,
	methodName string, msgType remote.MessageType, seqID int32, msg thrift.FastCodec, beginLen int,
) (error, bool) {
	hint, ok := fastMarshalHint(key)
	if !ok || hint <= 0 {
		return nil, false
	}
	usable := hint
	if usable > fastMarshalMaxEstimate {
		usable = fastMarshalMaxEstimate
	}
	prior := out.WrittenLen()
	size := usable + usable/fastMarshalDirectSlackDiv + fastMarshalDirectSlackMin
	// One reservation for the message begin and the payload: the begin is
	// written into the head of the same block, so the direct-TX sender sees
	// one contiguous segment instead of two allocations.
	buf, err := out.Malloc(beginLen + size)
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Malloc failed: %s", err.Error())), true
	}
	offset := thrift.Binary.WriteMessageBegin(buf, methodName, thrift.TMessageType(msgType), seqID)
	payload := buf[beginLen:]
	written, panicked := 0, false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		written = msg.FastWriteNocopy(payload, nw)
	}()
	if !panicked {
		// String bodies went through WriteDirect and are linked into the
		// output, so they are not part of the bytes written into the
		// reservation. The writer's malloc length grew by exactly those bytes.
		direct := out.WrittenLen() - (prior + beginLen + size)
		if err := nw.MallocAck(prior + offset + written + direct); err != nil {
			return err, true
		}
		// Only the contiguous part is what the reservation must fit next
		// time; the direct-linked bodies are counted by the writer.
		if written > hint {
			storeFastMarshalHint(key, written)
		}
		noteFastMarshalHit(key, usable, written)
		if fastMarshalStats.Load() {
			atomic.AddInt64(&fastMarshalHits, 1)
		}
		return nil, true
	}
	// The headers outgrew the mark. Re-encoding into a doubled reservation
	// would repeat the whole encode, so keep the message begin and switch
	// to the exact-size path: one BLength walk plus one zero-copy encode.
	atomic.AddInt64(&fastMarshalRetries, 1)
	if err := nw.MallocAck(prior + offset); err != nil {
		return err, true
	}
	payloadLen := msg.BLength()
	payload, err = out.Malloc(payloadLen)
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Malloc failed: %s", err.Error())), true
	}
	reserved := out.WrittenLen()
	inline := msg.FastWriteNocopy(payload, nw)
	if inline <= 0 || inline+(out.WrittenLen()-reserved) != payloadLen {
		inline = payloadLen
	}
	if err := nw.MallocAck(prior + offset + payloadLen); err != nil {
		return err, true
	}
	if inline > hint {
		storeFastMarshalHint(key, inline)
	}
	atomic.AddInt64(&fastMarshalFallbacks, 1)
	return nil, true
}

// encodeFastThrift encode with the FastCodec way
func fastMarshal(out bufiox.Writer, methodName string, msgType remote.MessageType, seqID int32, msg thrift.FastCodec) error {
	nw, _ := out.(remote.NocopyWrite)
	// nocopy write is a special implementation of linked buffer, only bytebuffer implement NocopyWrite do FastWrite
	msgBeginLen := thrift.Binary.MessageBeginLength(methodName)
	// The exact-size path needs a full BLength walk over the message. The
	// direct path links large string bodies into the output; the scratch
	// path is an explicit experiment (KITEX_FAST_MARSHAL_ESTIMATE=1) and is
	// never entered by default. DIRECT=0 therefore stays on the exact
	// BLength + zero-copy baseline.
	if nw != nil {
		if fastMarshalDirectOn() {
			if err, done := fastMarshalDirect(out, nw, reflect.TypeOf(msg), methodName, msgType, seqID, msg, msgBeginLen); done {
				return err
			}
		} else if fastMarshalEstimateOn() {
			if err, done := fastMarshalScratch(out, nw, reflect.TypeOf(msg), methodName, msgType, seqID, msg, msgBeginLen); done {
				return err
			}
		}
	}
	payloadLen := msg.BLength()
	if nw != nil && !fastMarshalDirectOn() {
		// Seed the next estimate with the exact size we just paid to compute.
		key := reflect.TypeOf(msg)
		if h, ok := fastMarshalHint(key); !ok || payloadLen > h {
			storeFastMarshalHint(key, payloadLen)
		}
	}
	buf, err := out.Malloc(msgBeginLen + payloadLen)
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Malloc failed: %s", err.Error()))
	}
	// If fast write enabled, the underlying buffer maybe large than the correct buffer,
	// so we need to save the mallocLen before fast write and correct the real mallocLen after codec
	mallocLen := out.WrittenLen()
	offset := thrift.Binary.WriteMessageBegin(buf, methodName, thrift.TMessageType(msgType), seqID)
	inline := msg.FastWriteNocopy(buf[offset:], nw)
	if nw != nil && fastMarshalDirectOn() {
		if inline <= 0 || inline+(out.WrittenLen()-mallocLen) != payloadLen {
			inline = payloadLen
		}
		key := reflect.TypeOf(msg)
		if h, ok := fastMarshalHint(key); !ok || inline > h {
			storeFastMarshalHint(key, inline)
		}
	}
	if nw == nil {
		// if nw is nil, FastWrite will act in Copy mode.
		return nil
	}
	return nw.MallocAck(mallocLen)
}

func fastUnmarshal(trans bufiox.Reader, data interface{}, dataLen int, checkSize bool) error {
	msg := data.(thrift.FastCodec)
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
