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

package remoteinfo

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"

	"github.com/cloudwego/kitex/internal"
	"github.com/cloudwego/kitex/pkg/discovery"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

// RemoteInfo implements rpcinfo.EndpointInfo for remote peer metadata backed by a discovery instance.
// It is primarily used as RPCInfo.To() on the client side.
type RemoteInfo interface {
	rpcinfo.EndpointInfo
	SetServiceName(name string)
	SetTag(key, value string) error
	ForceSetTag(key, value string)

	// SetTagLock freezes a tag key and makes future SetTag calls fail for that key.
	SetTagLock(key string)
	GetInstance() discovery.Instance
	SetInstance(ins discovery.Instance)

	// SetRemoteAddr tries to set the network address of the discovery.Instance held by RemoteInfo.
	// The result indicates whether the modification is successful.
	SetRemoteAddr(addr net.Addr) (ok bool)
	ImmutableView() rpcinfo.EndpointInfo
}

// RefreshableInstance declares an interface which can return an instance containing the new address.
type RefreshableInstance interface {
	RefreshInstanceWithAddr(addr net.Addr) (newInstance discovery.Instance)
}

var (
	_              RemoteInfo = &remoteInfo{}
	remoteInfoPool sync.Pool
)

type remoteInfo struct {
	sync.RWMutex
	serviceName string
	method      string
	baseSnap    *rpcinfo.BasicInfoSnapshot
	tags        map[string]string
	tagsDirty   bool
	hasAnyTag   atomic.Bool

	instance discovery.Instance
	tagLocks map[string]struct{}
}

func init() {
	remoteInfoPool.New = newRemoteInfo
}

func newRemoteInfo() interface{} {
	return &remoteInfo{}
}

// ensureTagsCOWLocked materializes the mutable tag map on the first write.
// Callers must hold ri.Lock().
func (ri *remoteInfo) ensureTagsCOWLocked() {
	if ri.tagsDirty {
		if ri.tags == nil {
			ri.tags = make(map[string]string)
		}
		return
	}
	tagCount := 0
	if ri.baseSnap != nil {
		tagCount = ri.baseSnap.TagCount()
	}
	if ri.tags == nil {
		if tagCount > 0 {
			ri.tags = make(map[string]string, tagCount+1)
		} else {
			ri.tags = make(map[string]string)
		}
	} else if len(ri.tags) > 0 {
		for k := range ri.tags {
			delete(ri.tags, k)
		}
	}
	if ri.baseSnap != nil && tagCount > 0 {
		ri.baseSnap.RangeTags(func(k, v string) { ri.tags[k] = v })
	}
	ri.tagsDirty = true
}

// GetInstance implements the RemoteInfo interface.
func (ri *remoteInfo) GetInstance() (ins discovery.Instance) {
	ri.RLock()
	ins = ri.instance
	ri.RUnlock()
	return
}

func (ri *remoteInfo) refreshHasAnyTagLocked() {
	ri.hasAnyTag.Store(ri.instance != nil || ri.tagsDirty || (ri.baseSnap != nil && ri.baseSnap.TagCount() > 0))
}

// SetInstance implements the RemoteInfo interface.
func (ri *remoteInfo) SetInstance(ins discovery.Instance) {
	ri.Lock()
	ri.instance = ins
	ri.refreshHasAnyTagLocked()
	ri.Unlock()
}

// ServiceName implements the rpcinfo.EndpointInfo interface.
func (ri *remoteInfo) ServiceName() string {
	return ri.serviceName
}

// SetServiceName implements the RemoteInfo interface.
func (ri *remoteInfo) SetServiceName(name string) {
	ri.serviceName = name
}

// Method implements the rpcinfo.EndpointInfo interface.
func (ri *remoteInfo) Method() string {
	return ri.method
}

// Tag implements the rpcinfo.EndpointInfo interface.
func (ri *remoteInfo) Tag(key string) (value string, exist bool) {
	if !ri.hasAnyTag.Load() {
		return "", false
	}
	ri.RLock()
	defer ri.RUnlock()

	if ri.instance != nil {
		if value, exist = ri.instance.Tag(key); exist {
			return
		}
	}
	if ri.tagsDirty || ri.baseSnap == nil {
		value, exist = ri.tags[key]
		return
	}
	value, exist = ri.baseSnap.Tag(key)
	return
}

// DefaultTag implements the rpcinfo.EndpointInfo interface.
func (ri *remoteInfo) DefaultTag(key, def string) string {
	if value, exist := ri.Tag(key); exist && value != "" {
		return value
	}
	return def
}

// SetRemoteAddr implements the RemoteInfo interface.
func (ri *remoteInfo) SetRemoteAddr(addr net.Addr) bool {
	ri.Lock()
	defer ri.Unlock()
	if ins, ok := ri.instance.(RefreshableInstance); ok {
		ri.instance = ins.RefreshInstanceWithAddr(addr)
		return true
	}
	return false
}

// Address implements the rpcinfo.EndpointInfo interface.
func (ri *remoteInfo) Address() net.Addr {
	ri.RLock()
	defer ri.RUnlock()
	if ri.instance != nil {
		return ri.instance.Address()
	}
	return nil
}

// SetTagLock freezes key and prevents future SetTag calls from modifying it.
func (ri *remoteInfo) SetTagLock(key string) {
	ri.Lock()
	if ri.tagLocks == nil {
		ri.tagLocks = make(map[string]struct{})
	}
	ri.tagLocks[key] = struct{}{}
	ri.Unlock()
}

// SetTag implements rpcinfo.MutableEndpointInfo.
func (ri *remoteInfo) SetTag(key, value string) error {
	ri.Lock()
	defer ri.Unlock()
	if _, exist := ri.tagLocks[key]; exist {
		return kerrors.ErrNotSupported
	}
	ri.ensureTagsCOWLocked()
	ri.tags[key] = value
	ri.hasAnyTag.Store(true)
	return nil
}

// ForceSetTag is used to set Tag without tag lock.
func (ri *remoteInfo) ForceSetTag(key, value string) {
	ri.Lock()
	defer ri.Unlock()
	ri.ensureTagsCOWLocked()
	ri.tags[key] = value
	ri.hasAnyTag.Store(true)
}

// ImmutableView returns ri as an rpcinfo.EndpointInfo view.
func (ri *remoteInfo) ImmutableView() rpcinfo.EndpointInfo {
	return ri
}

func (ri *remoteInfo) zero() {
	ri.Lock()
	defer ri.Unlock()
	ri.serviceName = ""
	ri.method = ""
	ri.instance = nil
	ri.baseSnap = nil
	if ri.tagsDirty || len(ri.tags) > 0 {
		for k := range ri.tags {
			delete(ri.tags, k)
		}
	}
	ri.tagsDirty = false
	ri.hasAnyTag.Store(false)
	if len(ri.tagLocks) > 0 {
		for k := range ri.tagLocks {
			delete(ri.tagLocks, k)
		}
	}
}

// Recycle is used to recycle the remoteInfo.
func (ri *remoteInfo) Recycle() {
	if r, ok := ri.instance.(internal.Reusable); ok {
		r.Recycle()
	}
	ri.zero()
	remoteInfoPool.Put(ri)
}

// NewRemoteInfo creates a remoteInfo from the given EndpointBasicInfo.
// The return value of the created RemoteInfo's Method method will be the `method` argument
// instead of the Method field in `basicInfo`.
// If the given basicInfo is nil, this function will panic.
func NewRemoteInfo(basicInfo *rpcinfo.EndpointBasicInfo, method string) RemoteInfo {
	if basicInfo == nil {
		panic(errors.New("nil basicInfo"))
	}
	ri := remoteInfoPool.Get().(*remoteInfo)
	ri.serviceName = basicInfo.ServiceName
	ri.method = method
	ri.baseSnap = nil
	ri.tagsDirty = false
	if len(basicInfo.Tags) > 0 {
		if ri.tags == nil {
			ri.tags = make(map[string]string, len(basicInfo.Tags))
		}
		for k, v := range basicInfo.Tags {
			ri.tags[k] = v
		}
		ri.tagsDirty = true
		ri.hasAnyTag.Store(true)
	}
	return ri
}

// NewRemoteInfoWithSnapshot creates a RemoteInfo whose default tags are read
// through the immutable snapshot until the first write (copy-on-write).
func NewRemoteInfoWithSnapshot(snap *rpcinfo.BasicInfoSnapshot, method string) RemoteInfo {
	if snap == nil {
		panic(errors.New("nil BasicInfoSnapshot"))
	}
	ri := remoteInfoPool.Get().(*remoteInfo)
	ri.serviceName = snap.ServiceName()
	ri.method = method
	ri.baseSnap = snap
	ri.tagsDirty = false
	if snap.TagCount() > 0 {
		ri.hasAnyTag.Store(true)
	}
	return ri
}

// AsRemoteInfo converts an rpcinfo.EndpointInfo into a RemoteInfo. Returns nil if impossible.
func AsRemoteInfo(r rpcinfo.EndpointInfo) RemoteInfo {
	if v, ok := r.(*remoteInfo); ok {
		return v
	}
	if v, ok := r.(RemoteInfo); ok {
		return v
	}
	return nil
}
