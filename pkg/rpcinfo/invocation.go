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
	"sync/atomic"

	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
)

// InvocationServiceInfoKey is the extra key of invocation which stores the ServiceInfo of the rpc call.
// The reason for adding the extra key is to shield ServiceInfo from users in the Invocation interface definition,
// as it is a pointer type and may be modified insecurely if obtained by users.
const InvocationServiceInfoKey = "service_info_key"

var (
	_              Invocation       = (*invocation)(nil)
	_              InvocationSetter = (*invocation)(nil)
	invocationPool sync.Pool
	globalSeqID    int32 = 0
)

func init() {
	invocationPool.New = newInvocation
}

// InvocationSetter is used to set information about an RPC.
type InvocationSetter interface {
	SetPackageName(name string)
	SetServiceName(name string)
	SetMethodName(name string)
	SetMethodInfo(methodInfo serviceinfo.MethodInfo)
	SetStreamingMode(mode serviceinfo.StreamingMode)
	SetSeqID(seqID int32)
	SetBizStatusErr(err kerrors.BizStatusErrorIface)
	SetExtra(key string, value interface{})
	Reset()
}
type invocation struct {
	packageName   string
	serviceName   string
	methodInfo    serviceinfo.MethodInfo
	methodName    string
	streamingMode serviceinfo.StreamingMode
	seqID         int32
	// bizErr and extra should be protected by lock or atomic operation, because they might be read by the client calling goroutine,
	// but at the same time, written by the real rpc goroutine which is started by timeout middleware.
	bizErr atomic.Pointer[kerrors.BizStatusErrorIface]
	// svcInfo is the dedicated lock-free slot for the common
	// InvocationServiceInfoKey value (*serviceinfo.ServiceInfo). Other extra
	// keys fall back to the mutex-protected map below.
	svcInfo  atomic.Pointer[serviceinfo.ServiceInfo]
	hasExtra atomic.Bool

	mu    sync.Mutex
	extra map[string]any
}

// NewInvocation creates a new Invocation with the given service, method and optional package.
func NewInvocation(service, method string, pkgOpt ...string) *invocation {
	ivk := invocationPool.Get().(*invocation)
	ivk.seqID = genSeqID()
	ivk.serviceName = service
	ivk.methodName = method
	if len(pkgOpt) > 0 {
		ivk.packageName = pkgOpt[0]
	}
	return ivk
}

// NewServerInvocation to get Invocation for new request in server side
func NewServerInvocation() Invocation {
	ivk := invocationPool.Get().(*invocation)
	return ivk
}

// NextSeqID returns the next non-zero sequence ID. Inline RPCInfo constructors
// use it instead of NewInvocation so they keep the same seqID semantics
// without allocating a separate invocation.
func NextSeqID() int32 {
	return genSeqID()
}

func genSeqID() int32 {
	id := atomic.AddInt32(&globalSeqID, 1)
	if id == 0 {
		// seqID is non-0 to avoid potential default value judgments leading to error handling
		id = atomic.AddInt32(&globalSeqID, 1)
	}
	return id
}

func newInvocation() interface{} {
	return &invocation{}
}

// SeqID implements the Invocation interface.
func (i *invocation) SeqID() int32 {
	return i.seqID
}

// SetSeqID implements the InvocationSetter interface.
func (i *invocation) SetSeqID(seqID int32) {
	i.seqID = seqID
}

func (i *invocation) PackageName() string {
	return i.packageName
}

func (i *invocation) SetPackageName(name string) {
	i.packageName = name
}

func (i *invocation) ServiceName() string {
	return i.serviceName
}

// SetServiceName implements the InvocationSetter interface.
func (i *invocation) SetServiceName(name string) {
	i.serviceName = name
}

// MethodName implements the Invocation interface.
func (i *invocation) MethodName() string {
	return i.methodName
}

// SetMethodName implements the InvocationSetter interface.
func (i *invocation) SetMethodName(name string) {
	i.methodName = name
}

// MethodInfo implements the Invocation interface.
func (i *invocation) MethodInfo() serviceinfo.MethodInfo {
	return i.methodInfo
}

// SetMethodInfo implements the InvocationSetter interface.
func (i *invocation) SetMethodInfo(methodInfo serviceinfo.MethodInfo) {
	i.methodInfo = methodInfo
}

// StreamingMode implements the Invocation interface.
func (i *invocation) StreamingMode() serviceinfo.StreamingMode {
	return i.streamingMode
}

// SetStreamingMode implements the InvocationSetter interface.
func (i *invocation) SetStreamingMode(mode serviceinfo.StreamingMode) {
	i.streamingMode = mode
}

// BizStatusErr implements the Invocation interface.
func (i *invocation) BizStatusErr() kerrors.BizStatusErrorIface {
	if p := i.bizErr.Load(); p != nil {
		return *p
	}
	return nil
}

// SetBizStatusErr implements the InvocationSetter interface.
func (i *invocation) SetBizStatusErr(err kerrors.BizStatusErrorIface) {
	if err == nil {
		i.bizErr.Store(nil)
		return
	}
	i.bizErr.Store(&err)
}

func (i *invocation) SetExtra(key string, value interface{}) {
	if key == InvocationServiceInfoKey {
		if value == nil {
			i.svcInfo.Store(nil)
			if !i.hasExtra.Load() {
				return
			}
			i.mu.Lock()
			if i.extra != nil {
				delete(i.extra, key)
			}
			i.mu.Unlock()
			return
		}
		if svc, ok := value.(*serviceinfo.ServiceInfo); ok && svc != nil {
			if !i.hasExtra.Load() {
				i.svcInfo.Store(svc)
				return
			}
			i.mu.Lock()
			if i.extra != nil {
				delete(i.extra, key)
			}
			i.svcInfo.Store(svc)
			i.mu.Unlock()
			return
		}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if key == InvocationServiceInfoKey {
		i.svcInfo.Store(nil)
	}
	if i.extra == nil {
		i.extra = map[string]interface{}{}
	}
	i.extra[key] = value
	i.hasExtra.Store(true)
}

func (i *invocation) Extra(key string) interface{} {
	if key == InvocationServiceInfoKey {
		if svc := i.svcInfo.Load(); svc != nil {
			return svc
		}
	}
	if !i.hasExtra.Load() {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.extra == nil {
		return nil
	}
	return i.extra[key]
}

// Reset implements the InvocationSetter interface.
func (i *invocation) Reset() {
	i.zero()
}

// Recycle reuses the invocation.
func (i *invocation) Recycle() {
	i.zero()
	invocationPool.Put(i)
}

func (i *invocation) zero() {
	i.seqID = 0
	i.packageName = ""
	i.serviceName = ""
	i.methodName = ""
	i.methodInfo = nil
	i.streamingMode = serviceinfo.StreamingNone
	if i.bizErr.Load() != nil {
		i.bizErr.Store(nil)
	}
	if i.svcInfo.Load() != nil {
		i.svcInfo.Store(nil)
	}
	if i.hasExtra.Load() {
		i.mu.Lock()
		for key := range i.extra {
			delete(i.extra, key)
		}
		i.hasExtra.Store(false)
		i.mu.Unlock()
	}
}
