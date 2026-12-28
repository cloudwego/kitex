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
	"sync"
	"time"

	"github.com/cloudwego/kitex/internal"
	"github.com/cloudwego/kitex/pkg/stats"
)

var (
	inlineRPCInfoPool       sync.Pool
	inlineClientRPCInfoPool sync.Pool
)

func init() {
	inlineRPCInfoPool.New = newInlineRPCInfo
	inlineClientRPCInfoPool.New = newInlineClientRPCInfo
}

// inlineBase holds the fields shared by server and client inline RPCInfo.
// The client wrapper embeds it without the server-only endpoint slot.
type inlineBase struct {
	from         endpointInfo
	invocation   invocation
	config       rpcConfig
	stats        rpcStats
	attemptBegin time.Time
}

// From implements the RPCInfo interface.
func (r *inlineBase) From() EndpointInfo { return &r.from }

// Invocation implements the RPCInfo interface.
func (r *inlineBase) Invocation() Invocation { return &r.invocation }

// Config implements the RPCInfo interface.
func (r *inlineBase) Config() RPCConfig { return &r.config }

// Stats implements the RPCInfo interface.
func (r *inlineBase) Stats() RPCStats { return &r.stats }

func (r *inlineBase) reset() {
	r.from.zero()
	r.invocation.zero()
	r.config.initialize()
	r.stats.Reset()
	r.attemptBegin = time.Time{}
}

type inlineRPCInfo struct {
	inlineBase
	to endpointInfo
}

// To implements the RPCInfo interface.
func (r *inlineRPCInfo) To() EndpointInfo { return &r.to }

func (r *inlineRPCInfo) reset() {
	r.inlineBase.reset()
	r.to.zero()
}

// Recycle reuses the inlineRPCInfo.
func (r *inlineRPCInfo) Recycle() {
	if !PoolEnabled() {
		return
	}
	r.reset()
	inlineRPCInfoPool.Put(r)
}

// NewRPCInfoWithInlineFields creates an RPCInfo using inlined concrete fields,
// avoiding separate pool allocations for from, to, invocation, config, and stats.
// The returned RPCInfo's From(), To(), Invocation(), Config(), and Stats() return
// pointers to the inlined fields. Use AsMutable* to modify them after creation.
func NewRPCInfoWithInlineFields() RPCInfo {
	return inlineRPCInfoPool.Get().(*inlineRPCInfo)
}

func newInlineRPCInfo() interface{} {
	once.Do(func() {
		stats.FinishInitialization()
		maxEventNum = stats.MaxEventNum()
	})
	r := &inlineRPCInfo{}
	r.config.initialize()
	r.stats.eventMap = make([]event, maxEventNum)
	return r
}

// inlineClientRPCInfo keeps the client's RemoteInfo (To) outside the inline
// struct because the client mutates instance and tags during discovery and
// retry. The remaining components stay inlined without an unused server To.
type inlineClientRPCInfo struct {
	inlineBase
	remoteTo EndpointInfo
}

// To implements the RPCInfo interface.
func (r *inlineClientRPCInfo) To() EndpointInfo { return r.remoteTo }

// Recycle reuses the client RPCInfo and returns the RemoteInfo to its pool.
func (r *inlineClientRPCInfo) Recycle() {
	if !PoolEnabled() {
		return
	}
	if v, ok := r.remoteTo.(internal.Reusable); ok {
		v.Recycle()
	}
	r.inlineBase.reset()
	r.remoteTo = nil
	inlineClientRPCInfoPool.Put(r)
}

func newInlineClientRPCInfo() interface{} {
	r := &inlineClientRPCInfo{}
	once.Do(func() {
		stats.FinishInitialization()
		maxEventNum = stats.MaxEventNum()
	})
	r.config.initialize()
	r.stats.eventMap = make([]event, maxEventNum)
	return r
}

// NewClientRPCInfoWithInlineFields creates a client RPCInfo with inlined
// from/invocation/config/stats and an external RemoteInfo for To(). The
// caller must fill From(), Invocation(), and Config() before publishing it.
func NewClientRPCInfoWithInlineFields(to EndpointInfo) RPCInfo {
	r := inlineClientRPCInfoPool.Get().(*inlineClientRPCInfo)
	r.remoteTo = to
	return r
}
