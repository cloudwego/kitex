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

package trans

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/cloudwego/kitex/internal/mocks"
	mockmessage "github.com/cloudwego/kitex/internal/mocks/message"
	"github.com/cloudwego/kitex/internal/test"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/connpool"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

func TestDefaultCliTransHandler(t *testing.T) {
	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}

	tagEncode, tagDecode := 0, 0
	opt := &remote.ClientOption{
		Codec: &MockCodec{
			EncodeFunc: func(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
				tagEncode++
				test.Assert(t, out == buf)
				return nil
			},
			DecodeFunc: func(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
				tagDecode++
				test.Assert(t, in == buf)
				return nil
			},
		},
		ConnPool: connpool.NewShortPool("opt"),
	}

	handler, err := NewDefaultCliTransHandler(opt, ext)
	test.Assert(t, err == nil)

	ctx := context.Background()
	conn := &mocks.Conn{}
	msg := &mockmessage.MockMessage{
		RPCInfoFunc: func() rpcinfo.RPCInfo {
			return newMockRPCInfo()
		},
	}
	ctx, err = handler.Write(ctx, conn, msg)
	test.Assert(t, ctx != nil, ctx)
	test.Assert(t, err == nil, err)
	test.Assert(t, tagEncode == 1, tagEncode)
	test.Assert(t, tagDecode == 0, tagDecode)

	ctx, err = handler.Read(ctx, conn, msg)
	test.Assert(t, ctx != nil, ctx)
	test.Assert(t, err == nil, err)
	test.Assert(t, tagEncode == 1, tagEncode)
	test.Assert(t, tagDecode == 1, tagDecode)
}

type observeFlush struct {
	remote.ByteBuffer
	flushed bool
}

func (b *observeFlush) Flush() error {
	b.flushed = true
	return nil
}

func TestUnaryClientSkipsFlushAfterDeadline(t *testing.T) {
	call := &remote.UnaryCall{}
	ctx := remote.NewAttemptContext(context.Background(), call, time.Minute)
	defer ctx.Close()
	buf := &observeFlush{ByteBuffer: remote.NewReaderWriterBuffer(16)}
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return buf },
	}
	opt := &remote.ClientOption{Codec: &MockCodec{
		EncodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error {
			// No timer is armed. Only the pre-flush clock check can catch this.
			ctx.SetDeadline(-time.Second)
			return nil
		},
	}}
	handler, err := NewDefaultCliTransHandler(opt, ext)
	test.Assert(t, err == nil)
	handler.(*cliTransHandler).hasLifecycle = true
	msg := &mockmessage.MockMessage{RPCInfoFunc: func() rpcinfo.RPCInfo { return newMockRPCInfo() }}
	_, err = handler.Write(ctx, &mocks.Conn{}, msg)
	if err != context.DeadlineExceeded || ctx.Err() != err || buf.flushed || !call.WriteStart.IsZero() {
		t.Fatalf("err=%v ctx=%v flushed=%v write=%v", err, ctx.Err(), buf.flushed, call.WriteStart)
	}
}

func TestOrdinaryClientFlushesAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	buf := &observeFlush{ByteBuffer: remote.NewReaderWriterBuffer(16)}
	ext := &MockExtension{NewWriteByteBufferFunc: func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return buf }}
	opt := &remote.ClientOption{Codec: &MockCodec{EncodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error {
		cancel()
		return nil
	}}}
	handler, err := NewDefaultCliTransHandler(opt, ext)
	if err != nil {
		t.Fatal(err)
	}
	msg := &mockmessage.MockMessage{RPCInfoFunc: func() rpcinfo.RPCInfo { return newMockRPCInfo() }}
	if _, err = handler.Write(ctx, &mocks.Conn{}, msg); err != nil || !buf.flushed {
		t.Fatalf("err=%v flushed=%v", err, buf.flushed)
	}
}

func TestDefaultCliTransHandlerNilStats(t *testing.T) {
	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return buf },
		NewReadByteBufferFunc:  func(context.Context, net.Conn, remote.Message) remote.ByteBuffer { return buf },
	}
	opt := &remote.ClientOption{
		Codec: &MockCodec{
			EncodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error { return nil },
			DecodeFunc: func(context.Context, remote.Message, remote.ByteBuffer) error { return nil },
		},
		ConnPool: connpool.NewShortPool("opt"),
	}
	handler, err := NewDefaultCliTransHandler(opt, ext)
	test.Assert(t, err == nil)

	ri := rpcinfo.NewRPCInfo(
		rpcinfo.EmptyEndpointInfo(),
		rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{Method: mocks.MockMethod}),
		rpcinfo.NewInvocation("", mocks.MockMethod),
		rpcinfo.NewRPCConfig(),
		nil,
	)
	msg := &mockmessage.MockMessage{RPCInfoFunc: func() rpcinfo.RPCInfo { return ri }}
	ctx, err := handler.Write(context.Background(), &mocks.Conn{}, msg)
	test.Assert(t, err == nil, err)
	_, err = handler.Read(ctx, &mocks.Conn{}, msg)
	test.Assert(t, err == nil, err)
}
