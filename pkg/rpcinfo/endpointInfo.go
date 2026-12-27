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

package rpcinfo

import (
	"net"
	"sync"
)

var (
	_            EndpointInfo        = &endpointInfo{}
	_            MutableEndpointInfo = &endpointInfo{}
	endpointPool sync.Pool
)

// BasicInfoSnapshot holds an immutable copy of EndpointBasicInfo so pooled
// endpoints reset in O(1) without scanning or copying static tags per request.
type BasicInfoSnapshot struct {
	serviceName string
	method      string
	tags        map[string]string
}

// NewBasicInfoSnapshot captures an immutable snapshot of bi, cloning its tags
// once so later mutations of bi.Tags by callers cannot affect it.
func NewBasicInfoSnapshot(bi *EndpointBasicInfo) *BasicInfoSnapshot {
	if bi == nil {
		return nil
	}
	var tags map[string]string
	if len(bi.Tags) > 0 {
		tags = make(map[string]string, len(bi.Tags))
		for k, v := range bi.Tags {
			tags[k] = v
		}
	}
	return &BasicInfoSnapshot{
		serviceName: bi.ServiceName,
		method:      bi.Method,
		tags:        tags,
	}
}

// ServiceName returns the snapshot's immutable service name.
func (s *BasicInfoSnapshot) ServiceName() string {
	if s == nil {
		return ""
	}
	return s.serviceName
}

// Method returns the snapshot's immutable method name.
func (s *BasicInfoSnapshot) Method() string {
	if s == nil {
		return ""
	}
	return s.method
}

// Tag looks up a tag in the immutable snapshot.
func (s *BasicInfoSnapshot) Tag(key string) (string, bool) {
	if s == nil || len(s.tags) == 0 {
		return "", false
	}
	value, exist := s.tags[key]
	return value, exist
}

// DefaultTag returns the snapshot tag or def when absent/empty.
func (s *BasicInfoSnapshot) DefaultTag(key, def string) string {
	if value, exist := s.Tag(key); exist && value != "" {
		return value
	}
	return def
}

// TagCount reports how many immutable tags the snapshot carries.
func (s *BasicInfoSnapshot) TagCount() int {
	if s == nil {
		return 0
	}
	return len(s.tags)
}

// RangeTags visits the snapshot tags without exposing the internal map.
func (s *BasicInfoSnapshot) RangeTags(fn func(key, value string)) {
	if s == nil {
		return
	}
	for k, v := range s.tags {
		fn(k, v)
	}
}

type endpointInfo struct {
	// The ingress ring reuses one RPCInfo per connection. Its completion
	// dispatcher only hands the reset inputs to the connection worker through
	// the deferred reset slot; the worker owns the endpoint fields and runs the
	// reset before the next frame. Reads therefore need no lock and must stay
	// cheap: the tracer and metrics finish paths read tags on every request.
	serviceName string
	method      string
	address     net.Addr
	baseSnap    *BasicInfoSnapshot
	tags        map[string]string
	tagsDirty   bool
}

func init() {
	endpointPool.New = newEndpointInfo
}

func newEndpointInfo() interface{} {
	return &endpointInfo{tags: make(map[string]string)}
}

// ServiceName implements the EndpointInfo interface.
func (ei *endpointInfo) ServiceName() string {
	return ei.serviceName
}

// Method implements the EndpointInfo interface.
func (ei *endpointInfo) Method() string {
	return ei.method
}

// Address implements the EndpointInfo interface.
func (ei *endpointInfo) Address() net.Addr {
	return ei.address
}

// Tag implements the EndpointInfo interface.
func (ei *endpointInfo) Tag(key string) (value string, exist bool) {
	if !ei.tagsDirty {
		if ei.baseSnap != nil {
			value, exist = ei.baseSnap.tags[key]
		}
		return
	}
	value, exist = ei.tags[key]
	return
}

// DefaultTag implements the EndpointInfo interface.
func (ei *endpointInfo) DefaultTag(key, def string) string {
	if !ei.tagsDirty {
		if ei.baseSnap != nil {
			if value, exist := ei.baseSnap.tags[key]; exist && value != "" {
				return value
			}
		}
		return def
	}
	if value, exist := ei.tags[key]; exist && value != "" {
		return value
	}
	return def
}

// SetServiceName implements the MutableEndpointInfo interface.
func (ei *endpointInfo) SetServiceName(serviceName string) error {
	ei.serviceName = serviceName
	return nil
}

// SetMethod implements the MutableEndpointInfo interface.
func (ei *endpointInfo) SetMethod(method string) error {
	ei.method = method
	return nil
}

// SetAddress implements the MutableEndpointInfo interface.
func (ei *endpointInfo) SetAddress(addr net.Addr) error {
	ei.address = addr
	return nil
}

// SetTag implements the MutableEndpointInfo interface.
func (ei *endpointInfo) SetTag(key, value string) error {
	if !ei.tagsDirty {
		if ei.baseSnap != nil && len(ei.baseSnap.tags) > 0 {
			if ei.tags == nil {
				ei.tags = make(map[string]string, len(ei.baseSnap.tags)+1)
			}
			for k, v := range ei.baseSnap.tags {
				ei.tags[k] = v
			}
		}
		ei.tagsDirty = true
	}
	if ei.tags == nil {
		ei.tags = make(map[string]string)
	}
	ei.tags[key] = value
	return nil
}

// ImmutableView implements the MutableEndpointInfo interface.
func (ei *endpointInfo) ImmutableView() EndpointInfo {
	return ei
}

// Reset implements the MutableEndpointInfo interface.
func (ei *endpointInfo) Reset() {
	ei.zero()
}

// ResetEndpointFromSnapshot resets mei to snap in O(1) without touching or
// allocating the per-request tag map unless tags were mutated on mei.
func ResetEndpointFromSnapshot(mei MutableEndpointInfo, snap *BasicInfoSnapshot) {
	if snap == nil {
		return
	}
	if ei, ok := mei.(*endpointInfo); ok {
		ei.serviceName = snap.serviceName
		ei.method = snap.method
		ei.address = nil
		ei.baseSnap = snap
		if ei.tagsDirty || len(ei.tags) > 0 {
			for k := range ei.tags {
				delete(ei.tags, k)
			}
			ei.tagsDirty = false
		}
		return
	}
	mei.ResetFromBasicInfo(&EndpointBasicInfo{
		ServiceName: snap.serviceName,
		Method:      snap.method,
		Tags:        snap.tags,
	})
}

// ResetFromBasicInfo implements the MutableEndpointInfo interface.
func (ei *endpointInfo) ResetFromBasicInfo(bi *EndpointBasicInfo) {
	ei.serviceName = bi.ServiceName
	ei.method = bi.Method
	ei.address = nil
	ei.baseSnap = nil
	if ei.tagsDirty && len(ei.tags) == len(bi.Tags) {
		if len(bi.Tags) == 0 {
			return
		}
		same := true
		for k, v := range bi.Tags {
			if cur, ok := ei.tags[k]; !ok || cur != v {
				same = false
				break
			}
		}
		if same {
			return
		}
	}
	if len(ei.tags) > 0 {
		for k := range ei.tags {
			delete(ei.tags, k)
		}
	}
	if ei.tags == nil && len(bi.Tags) > 0 {
		ei.tags = make(map[string]string, len(bi.Tags))
	}
	for k, v := range bi.Tags {
		ei.tags[k] = v
	}
	ei.tagsDirty = len(bi.Tags) > 0
}

func (ei *endpointInfo) zero() {
	ei.serviceName = ""
	ei.method = ""
	ei.address = nil
	ei.baseSnap = nil
	ei.tagsDirty = false
	if len(ei.tags) > 0 {
		for k := range ei.tags {
			delete(ei.tags, k)
		}
	}
}

// Recycle is used to recycle the endpointInfo.
func (ei *endpointInfo) Recycle() {
	ei.zero()
	endpointPool.Put(ei)
}

// NewMutableEndpointInfo creates a new MutableEndpointInfo with the given information.
func NewMutableEndpointInfo(serviceName, method string, address net.Addr, tags map[string]string) MutableEndpointInfo {
	ei := endpointPool.Get().(*endpointInfo)
	ei.serviceName = serviceName
	ei.method = method
	ei.address = address
	if ei.tags == nil && len(tags) > 0 {
		ei.tags = make(map[string]string, len(tags))
	}
	for k, v := range tags {
		ei.tags[k] = v
	}
	ei.tagsDirty = len(tags) > 0
	return ei
}

// NewEndpointInfo creates an immutable EndpointInfo with the given information.
func NewEndpointInfo(serviceName, method string, address net.Addr, tags map[string]string) EndpointInfo {
	return NewMutableEndpointInfo(serviceName, method, address, tags).ImmutableView()
}

// FromBasicInfo converts an EndpointBasicInfo into EndpointInfo.
func FromBasicInfo(bi *EndpointBasicInfo) EndpointInfo {
	return NewEndpointInfo(bi.ServiceName, bi.Method, nil, bi.Tags)
}

// EmptyEndpointInfo creates an empty EndpointInfo.
func EmptyEndpointInfo() EndpointInfo {
	return NewEndpointInfo("", "", nil, nil)
}
