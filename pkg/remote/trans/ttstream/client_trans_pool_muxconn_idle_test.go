//go:build !windows

/*
 * Copyright 2026 CloudWeGo Authors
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

package ttstream

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/cloudwego/gopkg/bufiox"

	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

func TestMuxPoolClosesIdleConnection(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ri := rpcinfo.NewRPCInfo(
		nil,
		rpcinfo.NewEndpointInfo("server", "Stream", listener.Addr(), nil),
		rpcinfo.NewInvocation("server", "Stream"),
		rpcinfo.NewRPCConfig(),
		nil,
	)
	handler := NewCliTransHandlerFactory(WithClientMuxConnPool(MuxConnConfig{
		PoolSize:       1,
		MaxIdleTimeout: 25 * time.Millisecond,
	}))
	stream, err := handler.NewStream(ctx, ri)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}

	header, err := DecodeFrame(ctx, bufiox.NewDefaultReader(peer))
	if err != nil {
		t.Fatal(err)
	}
	if header.typ != headerFrameType {
		t.Fatalf("expected a stream header, got %d", header.typ)
	}
	writer := bufiox.NewDefaultWriter(peer)
	trailer := newFrame(streamFrame{sid: header.sid}, trailerFrameType, nil)
	if err := encodeFrameAndFlush(ctx, writer, trailer); err != nil {
		t.Fatal(err)
	}
	recycleFrame(header)
	recycleFrame(trailer)
	if err := stream.RecvMsg(ctx, nil); !errors.Is(err, io.EOF) {
		t.Fatalf("expected completed stream, got %v", err)
	}

	// The client may send its final trailer before closing the connection.
	if _, err := io.Copy(io.Discard, peer); err != nil {
		t.Fatalf("expected the idle transport to close its socket, got %v", err)
	}
}

func TestMuxPoolKeepsConnectionUntilItsStreamsFinish(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addr := listener.Addr().String()
	idleTimeout := time.Minute
	pool := newMuxConnTransPool(MuxConnConfig{PoolSize: 1, MaxIdleTimeout: idleTimeout}).(*muxConnTransPool)
	trans, err := pool.Get("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer trans.Close(nil)
	list := trans.pool.(*muxConnTransList)

	pool.closeIdle(time.Now().Add(2 * idleTimeout))
	if !trans.IsActive() {
		t.Fatal("idle sweep closed a checked-out transport before its stream was registered")
	}

	stream := newClientStream(ctx, trans, streamFrame{sid: genStreamID(), method: "Stream"})
	if err := trans.WriteStream(ctx, stream, nil, nil); err != nil {
		t.Fatal(err)
	}
	list.pendingStreams.Add(-1)

	// Simulate a stream that has been open longer than the idle timeout.
	list.L.Lock()
	list.lastUsed = time.Now().Add(-2 * idleTimeout)
	list.L.Unlock()
	pool.closeIdle(time.Now())
	if !trans.IsActive() {
		t.Fatal("idle sweep closed a transport with an active stream")
	}

	stream.close(nil, false, "", nil)
	pool.closeIdle(time.Now())
	if !trans.IsActive() {
		t.Fatal("idle sweep closed a transport immediately after stream completion")
	}
	pool.closeIdle(time.Now().Add(2 * idleTimeout))
	if trans.IsActive() {
		t.Fatal("idle sweep kept an expired idle transport open")
	}
	if _, found := pool.pool.Load(addr); found {
		t.Fatal("idle sweep kept the retired connection list in the pool")
	}
}
