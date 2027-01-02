/*
 * Copyright 2021 CloudWeGo Authors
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

package remote

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

var (
	messagePool         sync.Pool
	transInfoPool       sync.Pool
	sharedTransInfoPool sync.Pool
	sharedMessagePool   sync.Pool
	emptyServiceInfo    serviceinfo.ServiceInfo
)

func init() {
	messagePool.New = newMessage
	transInfoPool.New = newTransInfo
	sharedTransInfoPool.New = func() interface{} { return &transInfo{sharedBuffer: new(sharedFields)} }
	sharedMessagePool.New = func() interface{} { return new(sharedMessage) }
}

// sharedMessage keeps message, transInfo and the shared block in one
// allocation, so the hot shared path performs one pool round trip instead of
// two and the three objects share a cache line.
type sharedMessage struct {
	msg message
	ti  transInfo
	sf  sharedFields
}

// MessageType indicates the type of message.
type MessageType int32

// MessageTypes.
const (
	// 0-4 corresponding to thrift.TMessageType
	InvalidMessageType MessageType = 0
	Call               MessageType = 1
	Reply              MessageType = 2
	Exception          MessageType = 3
	// Oneway means there's no need to wait for the response.
	// When the actual message is transmitted, Oneway writes a Call to avoid compatibility issues
	// and to maintain consistency with the original logic.
	Oneway MessageType = 4

	Stream MessageType = 5

	Heartbeat MessageType = 6
)

const (
	// ReadFailed .
	ReadFailed string = "RFailed"

	// MeshHeader use in message.Tag to check MeshHeader
	MeshHeader string = "mHeader"

	// EarlyException marks an exception reply built before the request method
	// name is known (for example a TTHeader decode failure). The Thrift codec
	// encodes it with an empty method name like the legacy sidecar.
	EarlyException string = "EarlyException"
)

// ProtocolInfo is used to indicate the transport protocol and payload codec information.
type ProtocolInfo struct {
	TransProto transport.Protocol
	CodecType  serviceinfo.PayloadCodec
}

// ServiceSearcher is used to search the service info by service name and method name,
// strict equals to true means the service name must match the registered service name.
type ServiceSearcher interface {
	SearchService(svcName, methodName string, strict bool, codecType serviceinfo.PayloadCodec) *serviceinfo.ServiceInfo
}

type keyServiceSearcher struct{}

// IsServiceSearcherContextKey reports whether key is the context key used by
// WithServiceSearcher. Aggregate request contexts use it to resolve the slot
// in Value without adding an interface assertion to every ordinary context.
func IsServiceSearcherContextKey(key any) bool {
	_, ok := key.(keyServiceSearcher)
	return ok
}

// GetServiceSearcher returns the service searcher from context.
func GetServiceSearcher(ctx context.Context) ServiceSearcher {
	svcSearcher, _ := ctx.Value(keyServiceSearcher{}).(ServiceSearcher)
	return svcSearcher
}

// WithServiceSearcher sets the service searcher to context.
func WithServiceSearcher(ctx context.Context, svcSearcher ServiceSearcher) context.Context {
	return context.WithValue(ctx, keyServiceSearcher{}, svcSearcher)
}

// Message is the core abstraction for Kitex message.
type Message interface {
	RPCInfo() rpcinfo.RPCInfo
	Data() interface{}
	NewData(method string) (ok bool)
	MessageType() MessageType
	SetMessageType(MessageType)
	RPCRole() RPCRole
	PayloadLen() int
	SetPayloadLen(size int)
	TransInfo() TransInfo
	Tags() map[string]interface{}
	PayloadCodec() PayloadCodec
	SetPayloadCodec(pc PayloadCodec)
	Recycle()

	// Deprecated: use rpcinfo.Config().TransportProtocol() or rpcinfo.Config().PayloadCodec() instead
	ProtocolInfo() ProtocolInfo
}

// NewMessage creates a new Message using the given info.
func NewMessage(data interface{}, ri rpcinfo.RPCInfo, msgType MessageType, rpcRole RPCRole) Message {
	return NewMessageWithSharedHeaders(data, ri, msgType, rpcRole, false)
}

// NewMessageWithSharedHeaders constructs a message for the selected unary transport.
// Only eligible Thrift messages passed to the native lifecycle use the shared block.
func NewMessageWithSharedHeaders(data interface{}, ri rpcinfo.RPCInfo, msgType MessageType, rpcRole RPCRole, shared bool) Message {
	if shared && proxylessArrayMessage(ri, msgType) {
		owner := sharedMessagePool.Get().(*sharedMessage)
		return initSharedMessage(owner, data, ri, msgType, rpcRole)
	}
	msg := messagePool.Get().(*message)
	msg.data = data
	msg.rpcInfo = ri
	msg.msgType = msgType
	msg.proxyless = shared
	msg.rpcRole = rpcRole
	msg.transInfo = transInfoPool.Get().(*transInfo)
	return msg
}

// SharedMessageEligible reports whether the message can use the composite
// shared-block wrapper. Connection-local reuse slots call it before taking a
// cached allocation so an ineligible message keeps the general path.
func SharedMessageEligible(ri rpcinfo.RPCInfo, msgType MessageType) bool {
	return proxylessArrayMessage(ri, msgType)
}

// MarkProxylessMessage marks a message that belongs to a configured unary
// lifecycle (the Proxyless path). It is only called at lifecycle boundaries.
func MarkProxylessMessage(msg Message) {
	if m, ok := msg.(*message); ok {
		m.proxyless = true
	}
}

// IsProxylessMessage reports whether msg was created for the native Proxyless
// unary lifecycle. The concrete assertion avoids an itab lookup on the hot path.
func IsProxylessMessage(msg Message) bool {
	m, ok := msg.(*message)
	return ok && m.proxyless
}

// initSharedMessage re-initializes a composite allocation for one request.
func initSharedMessage(owner *sharedMessage, data interface{}, ri rpcinfo.RPCInfo, msgType MessageType, rpcRole RPCRole) Message {
	msg := &owner.msg
	msg.sharedOwner = owner
	msg.data = data
	msg.rpcInfo = ri
	msg.msgType = msgType
	msg.proxyless = true
	msg.rpcRole = rpcRole
	ti := &owner.ti
	ti.sharedBuffer = &owner.sf
	ti.shared = ti.sharedBuffer
	ti.shared.response = msgType == Reply || msgType == Exception
	if ti.shared.response {
		ti.shared.block.initial = headerBlockInitialSize
	} else {
		ti.shared.block.initial = headerBlockRequestInitialSize
	}
	msg.transInfo = ti
	return msg
}

// MessageReuseSlot caches one shared message allocation for a connection.
// Requests on one connection are strictly serial, so the same composite (and
// its retained header block) can serve every request instead of bouncing
// through the global sync.Pool. The slot is a lock-free atomic pointer: Take
// swaps it to nil, Put publishes with a nil CAS, and a lost race leaves the
// allocation to the caller's global-pool recycle.
type MessageReuseSlot struct {
	owner      atomic.Pointer[sharedMessage]
	localOwner *sharedMessage
}

// Take re-initializes the cached allocation, or returns nil when empty.
func (s *MessageReuseSlot) Take(data interface{}, ri rpcinfo.RPCInfo, msgType MessageType, rpcRole RPCRole) Message {
	owner := s.owner.Swap(nil)
	if owner == nil {
		return nil
	}
	return initSharedMessage(owner, data, ri, msgType, rpcRole)
}

// Put detaches and caches the composite allocation. It returns false when the
// message is not a shared wrapper or the slot is occupied; the caller then
// falls back to RecycleMessage.
func (s *MessageReuseSlot) Put(msg Message) bool {
	if msg == nil || s.owner.Load() != nil {
		return false
	}
	m, ok := msg.(*message)
	if !ok || m.sharedOwner == nil {
		return false
	}
	owner := m.sharedOwner
	m.zero()
	m.sharedOwner = nil
	if !s.owner.CompareAndSwap(nil, owner) {
		// Another producer filled the slot between the load and the CAS.
		// Restore the owner link so the caller's RecycleMessage returns the
		// composite allocation to the global pool.
		m.sharedOwner = owner
		return false
	}
	return true
}

// Release returns the cached allocation to the global pool. The connection
// calls it when it finishes so a Pinner-backed header block does not outlive
// its connection.
func (s *MessageReuseSlot) Release() {
	owner := s.owner.Swap(nil)
	if owner == nil {
		return
	}
	m := &owner.msg
	m.sharedOwner = owner
	m.Recycle()
}

// TakeLocal re-initializes the cached allocation without atomic ops. It is
// strictly for single-owner worker-local slots (never shared across goroutines).
func (s *MessageReuseSlot) TakeLocal(data interface{}, ri rpcinfo.RPCInfo, msgType MessageType, rpcRole RPCRole) Message {
	owner := s.localOwner
	if owner == nil {
		return nil
	}
	s.localOwner = nil
	return initSharedMessage(owner, data, ri, msgType, rpcRole)
}

// PutLocal caches the composite allocation without atomic ops. It is strictly
// for single-owner worker-local slots.
func (s *MessageReuseSlot) PutLocal(msg Message) bool {
	if msg == nil || s.localOwner != nil {
		return false
	}
	m, ok := msg.(*message)
	if !ok || m.sharedOwner == nil {
		return false
	}
	owner := m.sharedOwner
	m.zero()
	m.sharedOwner = nil
	s.localOwner = owner
	return true
}

// ReleaseLocal returns a worker-local cached allocation to the global pool.
func (s *MessageReuseSlot) ReleaseLocal() {
	owner := s.localOwner
	if owner == nil {
		return
	}
	s.localOwner = nil
	m := &owner.msg
	m.sharedOwner = owner
	m.Recycle()
}

// RecycleMessage is used to recycle message.
func RecycleMessage(msg Message) {
	if msg != nil {
		msg.Recycle()
	}
}

func newMessage() interface{} {
	return &message{}
}

type message struct {
	msgType      MessageType
	proxyless    bool
	data         interface{}
	rpcInfo      rpcinfo.RPCInfo
	rpcRole      RPCRole
	compressType CompressType
	payloadSize  int
	transInfo    *transInfo
	tags         map[string]interface{}
	payloadCodec PayloadCodec
	// baseCache stores a parsed Thrift Base for a raw-Framed request so the
	// pre-governance reader and the later meta handler parse it once. It is
	// an opaque value owned by the byted base handler.
	baseCache any
	// sharedOwner points at the composite allocation on the shared path.
	sharedOwner *sharedMessage
	// unaryCall caches the active UnaryCall on the message so handlers avoid
	// repeated context walks and interface assertions.
	unaryCall *UnaryCall
}

func (m *message) zero() {
	m.msgType = InvalidMessageType
	m.proxyless = false
	m.data = nil
	m.rpcInfo = nil
	m.rpcRole = -1
	m.compressType = NoCompress
	m.payloadSize = 0
	m.baseCache = nil
	m.unaryCall = nil
	if m.transInfo != nil {
		if m.sharedOwner == nil {
			m.transInfo.Recycle()
		} else {
			m.transInfo.zero()
		}
		m.transInfo = nil
	}
	if len(m.tags) > 0 {
		for k := range m.tags {
			delete(m.tags, k)
		}
	}
}

// BaseCache returns the opaque parsed-Base cache for this message.
func (m *message) BaseCache() any { return m.baseCache }

// SetBaseCache stores the opaque parsed-Base cache for this message.
func (m *message) SetBaseCache(v any) { m.baseCache = v }

// RPCInfo implements the Message interface.
func (m *message) RPCInfo() rpcinfo.RPCInfo {
	return m.rpcInfo
}

// Data implements the Message interface.
func (m *message) Data() interface{} {
	return m.data
}

// NewData implements the Message interface.
func (m *message) NewData(method string) (ok bool) {
	if m.data != nil {
		return false
	}
	if mt := m.rpcInfo.Invocation().MethodInfo(); mt != nil {
		m.data = mt.NewArgs()
	}
	if m.data == nil {
		return false
	}
	return true
}

// MessageType implements the Message interface.
func (m *message) MessageType() MessageType {
	return m.msgType
}

// SetMessageType implements the Message interface.
func (m *message) SetMessageType(mt MessageType) {
	m.msgType = mt
}

// RPCRole implements the Message interface.
func (m *message) RPCRole() RPCRole {
	return m.rpcRole
}

// TransInfo implements the Message interface.
func (m *message) TransInfo() TransInfo {
	if m.transInfo == nil {
		return nil
	}
	return m.transInfo
}

// Tags implements the Message interface.
func (m *message) Tags() map[string]interface{} {
	if m.tags == nil {
		m.tags = make(map[string]interface{})
	}
	return m.tags
}

// PeekMessageTag looks up key in msg's tags without lazily allocating the map.
func PeekMessageTag(msg Message, key string) (interface{}, bool) {
	if m, ok := msg.(*message); ok {
		if len(m.tags) == 0 {
			return nil, false
		}
		v, ok := m.tags[key]
		return v, ok
	}
	if msg == nil {
		return nil, false
	}
	v, ok := msg.Tags()[key]
	return v, ok
}

// ProtocolInfo implements the Message interface.
func (m *message) ProtocolInfo() ProtocolInfo {
	cfg := m.rpcInfo.Config()
	return ProtocolInfo{
		TransProto: cfg.TransportProtocol(),
		CodecType:  cfg.PayloadCodec(),
	}
}

// PayloadLen implements the Message interface.
func (m *message) PayloadLen() int {
	return m.payloadSize
}

// SetPayloadLen implements the Message interface.
func (m *message) SetPayloadLen(size int) {
	m.payloadSize = size
}

// PayloadCodec implements the Message interface.
func (m *message) PayloadCodec() PayloadCodec {
	return m.payloadCodec
}

// SetPayloadCodec implements the Message interface.
func (m *message) SetPayloadCodec(pc PayloadCodec) {
	m.payloadCodec = pc
}

// Recycle is used to recycle the message.
func (m *message) Recycle() {
	owner := m.sharedOwner
	m.zero()
	if owner != nil {
		m.sharedOwner = nil
		sharedMessagePool.Put(owner)
		return
	}
	messagePool.Put(m)
}

type transInfo struct {
	shared, sharedBuffer *sharedFields
	strInfo              map[string]string
	intInfo              map[uint16]string
}

func (ti *transInfo) zero() {
	if ti.sharedBuffer != nil {
		ti.sharedBuffer.reset()
		ti.sharedBuffer.block.recycle()
	}
	ti.shared = nil
	if len(ti.intInfo) > 0 {
		for k := range ti.intInfo {
			delete(ti.intInfo, k)
		}
	}
	if len(ti.strInfo) > 0 {
		for k := range ti.strInfo {
			delete(ti.strInfo, k)
		}
	}
}

func (ti *transInfo) TransIntInfo() map[uint16]string {
	ti.ensureMaps()
	return ti.intInfo
}

func (ti *transInfo) PutTransIntInfo(kvInfo map[uint16]string) {
	if ti.shared != nil {
		panic(legacyHeaderPanic)
	}
	if kvInfo == nil {
		return
	}
	if len(ti.intInfo) == 0 {
		ti.intInfo = kvInfo
		return
	}
	for k, v := range kvInfo {
		ti.intInfo[k] = v
	}
}

func (ti *transInfo) TransStrInfo() map[string]string {
	ti.ensureMaps()
	return ti.strInfo
}

func (ti *transInfo) PutTransStrInfo(kvInfo map[string]string) {
	if ti.shared != nil {
		panic(legacyHeaderPanic)
	}
	if kvInfo == nil {
		return
	}
	if len(ti.strInfo) == 0 {
		ti.strInfo = kvInfo
		return
	}
	for k, v := range kvInfo {
		ti.strInfo[k] = v
	}
}

// Recycle is used to recycle the transInfo.
func (ti *transInfo) Recycle() {
	ti.zero()
	if ti.sharedBuffer != nil {
		sharedTransInfoPool.Put(ti)
	} else {
		transInfoPool.Put(ti)
	}
}
