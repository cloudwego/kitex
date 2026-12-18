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
	"testing"
	"time"

	"github.com/cloudwego/kitex/internal/test"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/pkg/streaming"
)

func TestFreezeRPCInfo(t *testing.T) {
	ri := NewRPCInfo(
		EmptyEndpointInfo(),
		EmptyEndpointInfo(),
		NewInvocation("service", "method"),
		NewRPCConfig(),
		NewRPCStats(),
	)
	ctx := NewCtxWithRPCInfo(context.Background(), ri)

	test.Assert(t, AsTaggable(ri.From()) != nil)
	test.Assert(t, AsTaggable(ri.To()) != nil)
	test.Assert(t, AsMutableEndpointInfo(ri.From()) != nil)
	test.Assert(t, AsMutableEndpointInfo(ri.To()) != nil)
	test.Assert(t, AsMutableRPCConfig(ri.Config()) != nil)
	test.Assert(t, AsMutableRPCStats(ri.Stats()) != nil)

	ctx2 := FreezeRPCInfo(ctx)
	test.Assert(t, ctx2 != ctx)
	ri2 := GetRPCInfo(ctx2)
	checkFreezeRPCInfo(t, ri2, ri)

	// call FreezeRPCInfo continuously should not cause a panic
	ctx3 := FreezeRPCInfo(ctx2)
	test.Assert(t, ctx3 != ctx2)
	ri3 := GetRPCInfo(ctx3)
	checkFreezeRPCInfo(t, ri3, ri2)
}

func checkFreezeRPCInfo(t *testing.T, ri, prevRI RPCInfo) {
	test.Assert(t, ri != nil)
	test.Assert(t, ri != prevRI)

	test.Assert(t, AsTaggable(ri.From()) == nil)
	test.Assert(t, AsTaggable(ri.To()) == nil)
	test.Assert(t, AsMutableEndpointInfo(ri.From()) == nil)
	test.Assert(t, AsMutableEndpointInfo(ri.To()) == nil)
	test.Assert(t, AsMutableRPCConfig(ri.Config()) == nil)
	test.Assert(t, ri.Stats() == nil)
}

func TestFreezeRPCInfoPreservesCodecAndStreamTimeouts(t *testing.T) {
	cfg := NewRPCConfig()
	mutable := AsMutableRPCConfig(cfg)
	timeoutCfg := streaming.TimeoutConfig{Timeout: 2 * time.Second, DisableCancelRemote: true}
	mutable.SetPayloadCodec(serviceinfo.Protobuf)
	mutable.SetStreamRecvTimeout(time.Second)
	mutable.SetStreamRecvTimeoutConfig(timeoutCfg)

	ri := NewRPCInfo(nil, nil, nil, cfg, nil)
	defer PutRPCInfo(ri)
	ctx := NewCtxWithRPCInfo(context.Background(), ri)
	frozen := GetRPCInfo(FreezeRPCInfo(ctx)).Config()

	// Changes to the original call must not affect the snapshot.
	mutable.SetPayloadCodec(serviceinfo.Thrift)
	mutable.SetStreamRecvTimeout(0)
	mutable.SetStreamRecvTimeoutConfig(streaming.TimeoutConfig{})

	if got, want := frozen.PayloadCodec(), serviceinfo.Protobuf; got != want {
		t.Errorf("frozen payload codec = %v, want %v", got, want)
	}
	if got, want := frozen.StreamRecvTimeout(), time.Second; got != want {
		t.Errorf("frozen stream receive timeout = %v, want %v", got, want)
	}
	if got := frozen.StreamRecvTimeoutConfig(); got != timeoutCfg {
		t.Errorf("frozen stream receive timeout config = %+v, want %+v", got, timeoutCfg)
	}
}
