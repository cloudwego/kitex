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

package netpollmux

import (
	"context"
	"testing"
	"time"

	"github.com/cloudwego/netpoll"

	mockmessage "github.com/cloudwego/kitex/internal/mocks/message"
	"github.com/cloudwego/kitex/internal/test"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec"
	"github.com/cloudwego/kitex/pkg/remote/codec/thrift"
	np "github.com/cloudwego/kitex/pkg/remote/trans/netpoll"
	"github.com/cloudwego/kitex/pkg/remote/transmeta"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/transport"
)

// TestOnRequest test muxSvrConn OnRequest return Err
func TestOnRequestErr(t *testing.T) {
	ctx := context.Background()

	var isRead bool

	buf := netpoll.NewLinkBuffer(3)
	npconn := &MockNetpollConn{
		ReaderFunc: func() (r netpoll.Reader) {
			isRead = true
			return buf
		},
	}
	conn := newMuxCliConn(npconn)
	err := conn.OnRequest(ctx, conn)
	test.Assert(t, err != nil, err)
	test.Assert(t, isRead)
}

// TestOnRequestErr test muxSvrConn OnRequest success
func TestOnRequest(t *testing.T) {
	s := "hello world"
	ctx := context.Background()

	opt := &remote.ClientOption{
		Codec: &MockCodec{
			EncodeFunc: func(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
				r := mockHeader(msg.RPCInfo().Invocation().SeqID(), s)
				n, err := out.WriteBinary(r.Bytes())
				test.Assert(t, err == nil, err)
				test.Assert(t, n == r.Len(), n, r.Len())
				return err
			},
			DecodeFunc: func(ctx context.Context, msg remote.Message, in remote.ByteBuffer) error {
				l := in.ReadableLen()
				test.Assert(t, l == 3*codec.Size32+len(s))
				in.Skip(3 * codec.Size32)
				got, err := in.ReadString(len(s))
				test.Assert(t, err == nil, err)
				test.Assert(t, got == s, got, s)
				return err
			},
		},
		ConnPool: NewMuxConnPool(1),
	}

	buf := netpoll.NewLinkBuffer(1024)
	conn := newMuxCliConn(&MockNetpollConn{
		ReaderFunc: func() (r netpoll.Reader) {
			return buf
		},
		WriterFunc: func() (r netpoll.Writer) {
			return buf
		},
	})

	handler, err := NewCliTransHandlerFactory().NewTransHandler(opt)
	test.Assert(t, err == nil)

	ri := newMockRPCInfo()
	msg := &mockmessage.MockMessage{
		RPCInfoFunc: func() rpcinfo.RPCInfo {
			return ri
		},
	}
	ctx, err = handler.Write(ctx, conn, msg)
	test.Assert(t, ctx != nil, ctx)
	test.Assert(t, err == nil, err)

	time.Sleep(5 * time.Millisecond)
	buf.Flush()

	err = conn.OnRequest(ctx, conn)
	test.Assert(t, err == nil, err)
}

// Exercise the seqID-zero frame sent by GracefulShutdown with the real codec.
func TestOnRequestControlFrame(t *testing.T) {
	ctx := context.Background()
	iv := rpcinfo.NewInvocation("none", "none")
	iv.SetSeqID(0)
	ri := rpcinfo.NewRPCInfo(nil, nil, iv, rpcinfo.NewRPCConfig(), nil)
	cfg := rpcinfo.AsMutableRPCConfig(ri.Config())
	cfg.SetTransportProtocol(transport.TTHeader)
	cfg.SetPayloadCodec(serviceinfo.Thrift)
	msg := remote.NewMessage(NewControlFrame(), ri, remote.Reply, remote.Server)
	defer remote.RecycleMessage(msg)
	setMuxString(msg, transmeta.HeaderConnectionReadyToReset, "1")

	prev, _ := remote.GetPayloadCodec(msg)
	remote.PutPayloadCode(serviceinfo.Thrift, thrift.NewThriftCodec())
	defer remote.PutPayloadCode(serviceinfo.Thrift, prev)
	buf := netpoll.NewLinkBuffer()
	defer buf.Close()
	out := np.NewWriterByteBuffer(buf)
	err := defaultCodec.Encode(ctx, msg, out)
	out.Release(err)
	test.Assert(t, err == nil, err)
	test.Assert(t, buf.Flush() == nil)

	conn := newMuxCliConn(&MockNetpollConn{ReaderFunc: func() netpoll.Reader { return buf }})
	err = conn.OnRequest(ctx, conn)
	test.Assert(t, err == nil, err)
	test.Assert(t, conn.closing)
}
