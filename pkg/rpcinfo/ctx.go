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
	"context"

	"github.com/cloudwego/kitex/internal"
)

type ctxRPCInfoKeyType struct{}

var ctxRPCInfoKey ctxRPCInfoKeyType

// NewCtxWithRPCInfo creates a new context with the RPCInfo given.
func NewCtxWithRPCInfo(ctx context.Context, ri RPCInfo) context.Context {
	if ri != nil {
		return context.WithValue(ctx, ctxRPCInfoKey, ri)
	}
	return ctx
}

// NewCtxWithClientRPCInfo starts a client call. Its transport may install an
// attempt above this boundary. Parent deadlines, cancellation and application
// values still propagate, including for a client without a unary lifecycle.
func NewCtxWithClientRPCInfo(ctx context.Context, ri RPCInfo) context.Context {
	return &clientRPCInfoContext{Context: ctx, ri: ri}
}

// NewCtxWithClientRPCInfoAndReqOp starts a top-level client call, embedding the
// retry request-op state alongside RPCInfo so the caller skips an extra
// PrepareRetryContext wrapper allocation.
func NewCtxWithClientRPCInfoAndReqOp(ctx context.Context, ri RPCInfo) context.Context {
	return &clientRPCInfoContext{Context: ctx, ri: ri, ownReqOp: true}
}

// ClientCtxHasReqOp reports whether ctx already carries a folded retry request-op slot.
func ClientCtxHasReqOp(ctx context.Context) bool {
	c, ok := ctx.(*clientRPCInfoContext)
	return ok && c.ownReqOp
}

type clientRPCInfoContext struct {
	context.Context
	ri       RPCInfo
	reqOp    int32 // zero value equals retry.OpNo
	ownReqOp bool
}

func (c *clientRPCInfoContext) Value(key any) any {
	switch k := key.(type) {
	case ctxRPCInfoKeyType:
		return c.ri
	case internal.UnaryCallKey:
		return nil
	case internal.RetryCtxKey:
		if c.ownReqOp && k == internal.CtxReqOp {
			return &c.reqOp
		}
	}
	return c.Context.Value(key)
}

// IsRPCInfoContextKey reports whether key is the context key used by
// NewCtxWithRPCInfo. Aggregate request contexts use it to resolve the slot in
// Value without adding an interface assertion to every ordinary context.
func IsRPCInfoContextKey(key any) bool {
	_, ok := key.(ctxRPCInfoKeyType)
	return ok
}

// GetRPCInfo gets RPCInfo from ctx.
// Returns nil if not found.
func GetRPCInfo(ctx context.Context) RPCInfo {
	if c, ok := ctx.(*clientRPCInfoContext); ok {
		return c.ri
	}
	v := ctx.Value(ctxRPCInfoKey)
	if v == nil {
		return nil
	}
	switch ri := v.(type) {
	case *inlineRPCInfo:
		return ri
	case *inlineClientRPCInfo:
		return ri
	case *rpcInfo:
		return ri
	case RPCInfo:
		return ri
	}
	return nil
}

// PutRPCInfo recycles the RPCInfo. This function is for internal use only.
func PutRPCInfo(ri RPCInfo) {
	switch v := ri.(type) {
	case *inlineClientRPCInfo:
		v.Recycle()
	case *inlineRPCInfo:
		v.Recycle()
	case *rpcInfo:
		v.Recycle()
	case internal.Reusable:
		v.Recycle()
	}
}

// FreezeRPCInfo returns a new context containing an RPCInfo that is safe
// to be used asynchronically.
// Note that the RPCStats of the freezed RPCInfo will be nil and
// the FreezeRPCInfo itself should not be used asynchronically.
//
// Example:
//
//	func (p *MyServiceImpl) MyMethod(ctx context.Context, req *MyRequest) (resp *MyResponse, err error) {
//	    ri := rpcinfo.GetRPCInfo(ctx)
//	    go func(ctx context.Context) {
//	        ...
//	        ri := rpcinfo.GetRPCInfo(ctx) // not concurrent-safe
//	        ...
//	    }(ctx)
//
//	    ctx2 := rpcinfo.FreezeRPCInfo(ctx) // this creates a read-only copy of `ri` and attaches it to the new context
//	    go func(ctx context.Context) {
//	        ...
//	        ri := rpcinfo.GetRPCInfo(ctx) // OK
//	        ...
//	    }(ctx2)
//	}
func FreezeRPCInfo(ctx context.Context) context.Context {
	ri := GetRPCInfo(ctx)
	if ri == nil {
		return ctx
	}
	return NewCtxWithRPCInfo(ctx, freeze(ri))
}
