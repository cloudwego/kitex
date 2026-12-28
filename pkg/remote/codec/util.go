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

package codec

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
)

const (
	// FrontMask is used in protocol sniffing.
	FrontMask = 0x0000ffff
)

// SetOrCheckMethodName is used to set method name to invocation.
func SetOrCheckMethodName(ctx context.Context, methodName string, message remote.Message) error {
	ri := message.RPCInfo()
	ink := ri.Invocation()
	callMethodName := ink.MethodName()
	if methodName == "" {
		return fmt.Errorf("method name that receive is empty")
	}
	if message.RPCRole() == remote.Client {
		if callMethodName == methodName {
			return nil
		}
		// the server's callMethodName may not be empty if RPCInfo is based on connection multiplexing
		// for the server side callMethodName ! = methodName is normal
		return fmt.Errorf("wrong method name, expect=%s, actual=%s", callMethodName, methodName)
	}
	inkSetter := ink.(rpcinfo.InvocationSetter)
	inkSetter.SetMethodName(methodName)
	var svcInfo *serviceinfo.ServiceInfo
	var methodInfo serviceinfo.MethodInfo
	// for ping pong server, svc info is nil until the request decoded
	svcSearcher := remote.GetServiceSearcher(ctx)
	svcInfo = svcSearcher.SearchService(ink.ServiceName(), methodName, false, ri.Config().PayloadCodec())
	if svcInfo == nil {
		return remote.NewTransErrorWithMsg(remote.UnknownService, fmt.Sprintf("unknown service %s, method %s", ink.ServiceName(), methodName))
	}
	if methodInfo = svcInfo.MethodInfo(context.Background(), methodName); methodInfo == nil {
		return remote.NewTransErrorWithMsg(remote.UnknownMethod, fmt.Sprintf("unknown method %s (service %s)", methodName, ink.ServiceName()))
	}
	inkSetter.SetPackageName(svcInfo.GetPackageName())
	inkSetter.SetServiceName(svcInfo.ServiceName)
	inkSetter.SetMethodInfo(methodInfo)

	// unknown method doesn't set methodName for RPCInfo.To(), or lead inconsistent with old version
	rpcinfo.AsMutableEndpointInfo(ri.To()).SetMethod(methodName)
	return nil
}

// SetOrCheckMethodNameBytes is SetOrCheckMethodName for the framed binary
// Thrift fast path. The client comparison and the server method lookup avoid
// allocating a wire method string when it matches.
func SetOrCheckMethodNameBytes(ctx context.Context, methodName []byte, message remote.Message) (string, error) {
	if len(methodName) == 0 {
		return "", fmt.Errorf("method name that receive is empty")
	}
	ri := message.RPCInfo()
	ink := ri.Invocation()
	callMethodName := ink.MethodName()
	if message.RPCRole() == remote.Client {
		if callMethodName == string(methodName) {
			return callMethodName, nil
		}
		return "", fmt.Errorf("wrong method name, expect=%s, actual=%s", callMethodName, string(methodName))
	}
	nameView := unsafe.String(unsafe.SliceData(methodName), len(methodName))
	inkSetter := ink.(rpcinfo.InvocationSetter)
	var svcInfo *serviceinfo.ServiceInfo
	svcSearcher := remote.GetServiceSearcher(ctx)
	svcInfo = svcSearcher.SearchService(ink.ServiceName(), nameView, false, ri.Config().PayloadCodec())
	if svcInfo == nil {
		name := string(methodName)
		inkSetter.SetMethodName(name)
		return "", remote.NewTransErrorWithMsg(remote.UnknownService, fmt.Sprintf("unknown service %s, method %s", ink.ServiceName(), name))
	}
	name, methodInfo, ok := lookupStaticMethod(svcInfo, methodName)
	if !ok {
		name = string(methodName)
		if methodInfo = svcInfo.MethodInfo(context.Background(), name); methodInfo == nil {
			inkSetter.SetMethodName(name)
			return "", remote.NewTransErrorWithMsg(remote.UnknownMethod, fmt.Sprintf("unknown method %s (service %s)", name, ink.ServiceName()))
		}
	}
	inkSetter.SetMethodName(name)
	inkSetter.SetPackageName(svcInfo.GetPackageName())
	inkSetter.SetServiceName(svcInfo.ServiceName)
	inkSetter.SetMethodInfo(methodInfo)

	// unknown method doesn't set methodName for RPCInfo.To(), or lead inconsistent with old version
	rpcinfo.AsMutableEndpointInfo(ri.To()).SetMethod(name)
	return name, nil
}

type resolvedMethod struct {
	name string
	mi   serviceinfo.MethodInfo
}

var serviceMethodIndexCache sync.Map // map[*serviceinfo.ServiceInfo]map[string]resolvedMethod

const staticMethodLinearScanLimit = 8

// lookupStaticMethod resolves the interned method-name key and non-nil
// MethodInfo from svcInfo.Methods without allocating a wire method string.
func lookupStaticMethod(svcInfo *serviceinfo.ServiceInfo, methodName []byte) (string, serviceinfo.MethodInfo, bool) {
	methods := svcInfo.Methods
	if len(methods) == 0 {
		return "", nil, false
	}
	if len(methods) <= staticMethodLinearScanLimit {
		for name, mi := range methods {
			if mi == nil || len(name) != len(methodName) {
				continue
			}
			match := true
			for i := 0; i < len(methodName); i++ {
				if name[i] != methodName[i] {
					match = false
					break
				}
			}
			if match {
				return name, mi, true
			}
		}
		return "", nil, false
	}
	var index map[string]resolvedMethod
	if cached, ok := serviceMethodIndexCache.Load(svcInfo); ok {
		index = cached.(map[string]resolvedMethod)
	} else {
		index = make(map[string]resolvedMethod, len(methods))
		for name, mi := range methods {
			if mi != nil {
				index[name] = resolvedMethod{name: name, mi: mi}
			}
		}
		actual, _ := serviceMethodIndexCache.LoadOrStore(svcInfo, index)
		index = actual.(map[string]resolvedMethod)
	}
	if rm, ok := index[string(methodName)]; ok {
		return rm.name, rm.mi, true
	}
	return "", nil, false
}

// SetOrCheckSeqID is used to check the sequence ID.
func SetOrCheckSeqID(seqID int32, message remote.Message) error {
	switch message.MessageType() {
	case remote.Call, remote.Oneway:
		if ink, ok := message.RPCInfo().Invocation().(rpcinfo.InvocationSetter); ok {
			ink.SetSeqID(seqID)
		} else {
			return errors.New("the interface Invocation doesn't implement InvocationSetter")
		}
	case remote.Reply:
		expectSeqID := message.RPCInfo().Invocation().SeqID()
		if expectSeqID != seqID {
			methodName := message.RPCInfo().Invocation().MethodName()
			return remote.NewTransErrorWithMsg(remote.BadSequenceID, fmt.Sprintf("method[%s] out of order sequence response, expect[%d], receive[%d]", methodName, expectSeqID, seqID))
		}
	case remote.Exception:
		// don't check, proxy may build Exception with seqID = 0
		// thrift 0.13 check seqID for Exception but thrift 0.9.2 doesn't check
	}
	return nil
}

// UpdateMsgType updates msg type.
func UpdateMsgType(msgType uint32, message remote.Message) error {
	rpcRole := message.RPCRole()
	mt := remote.MessageType(msgType)
	if mt == message.MessageType() {
		return nil
	}
	if rpcRole == remote.Server {
		if mt != remote.Call && mt != remote.Oneway && mt != remote.Stream {
			return remote.NewTransErrorWithMsg(remote.InvalidMessageTypeException, fmt.Sprintf("server side, invalid message type %d", mt))
		}
	} else {
		if mt != remote.Reply && mt != remote.Exception && mt != remote.Stream {
			return remote.NewTransErrorWithMsg(remote.InvalidMessageTypeException, fmt.Sprintf("client side, invalid message type %d", mt))
		}
	}

	message.SetMessageType(mt)
	return nil
}

// NewDataIfNeeded is used to create the data if not exist.
func NewDataIfNeeded(method string, message remote.Message) error {
	if message.Data() != nil {
		return nil
	}
	if message.NewData(method) {
		return nil
	}
	return remote.NewTransErrorWithMsg(remote.InternalError, "message data for codec is nil")
}
