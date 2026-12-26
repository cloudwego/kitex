/*
 * Copyright 2024 CloudWeGo Authors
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
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/netpoll"

	"github.com/cloudwego/kitex/pkg/gofunc"
)

var DefaultMuxConnConfig = MuxConnConfig{
	PoolSize:       runtime.GOMAXPROCS(0),
	MaxIdleTimeout: time.Minute,
}

type MuxConnConfig struct {
	PoolSize       int
	MaxIdleTimeout time.Duration
}

var _ transPool = (*muxConnTransPool)(nil)

var errMuxConnListClosed = errors.New("ttstream: mux connection list closed")

type muxConnTransList struct {
	L          sync.RWMutex
	size       int
	cursor     uint32
	transports []*clientTransport // nil once the list has been retired
	pool       *muxConnTransPool
	lastUsed   time.Time // protected by L

	// A checkout can be in progress before its stream is visible in the transport.
	pendingStreams atomic.Int32
}

func newMuxConnTransList(size int, pool *muxConnTransPool) *muxConnTransList {
	tl := new(muxConnTransList)
	if size <= 0 {
		size = runtime.GOMAXPROCS(0)
	}
	tl.size = size
	tl.transports = make([]*clientTransport, size)
	tl.pool = pool
	tl.lastUsed = time.Now()
	return tl
}

func (tl *muxConnTransList) takeIdleTransports(now time.Time, idleTimeout time.Duration) []*clientTransport {
	tl.L.Lock()
	defer tl.L.Unlock()
	if tl.transports == nil || tl.pendingStreams.Load() != 0 || now.Sub(tl.lastUsed) < idleTimeout {
		return nil
	}
	for _, t := range tl.transports {
		if t == nil {
			continue
		}
		var hasStreams bool
		t.streams.Range(func(_, _ any) bool {
			hasStreams = true
			return false
		})
		if hasStreams {
			return nil
		}
	}
	transports := tl.transports
	tl.transports = nil
	return transports
}

func (tl *muxConnTransList) Get(network, addr string) (*clientTransport, error) {
	// fast path
	idx := atomic.AddUint32(&tl.cursor, 1) % uint32(tl.size)
	tl.L.RLock()
	if tl.transports == nil {
		tl.L.RUnlock()
		return nil, errMuxConnListClosed
	}
	trans := tl.transports[idx]
	if trans != nil && trans.IsActive() {
		tl.pendingStreams.Add(1)
		tl.L.RUnlock()
		return trans, nil
	}
	tl.L.RUnlock()
	if trans != nil {
		_ = trans.Close(nil)
	}

	// slow path
	tl.L.Lock()
	defer tl.L.Unlock()
	if tl.transports == nil {
		return nil, errMuxConnListClosed
	}
	trans = tl.transports[idx]
	if trans != nil && trans.IsActive() {
		// Another goroutine has already created the transport.
		tl.pendingStreams.Add(1)
		return trans, nil
	}
	conn, err := dialer.DialConnection(network, addr, time.Second)
	if err != nil {
		return nil, err
	}
	trans = newClientTransport(conn, tl)
	_ = conn.AddCloseCallback(func(connection netpoll.Connection) error {
		// peer close
		_ = trans.Close(errTransport.newBuilder().withCause(errors.New("connection closed by peer")))
		return nil
	})
	tl.transports[idx] = trans
	tl.pendingStreams.Add(1)
	return trans, nil
}

func (tl *muxConnTransList) Put(trans *clientTransport) {
	tl.pool.Put(trans)
}

func newMuxConnTransPool(config MuxConnConfig) transPool {
	t := new(muxConnTransPool)
	t.config = config
	return t
}

type muxConnTransPool struct {
	config      MuxConnConfig
	pool        sync.Map // addr:*muxConnTransList
	cleanerOnce int32
}

func (p *muxConnTransPool) Get(network, addr string) (*clientTransport, error) {
	for {
		v, ok := p.pool.Load(addr)
		if !ok {
			v, _ = p.pool.LoadOrStore(addr, newMuxConnTransList(p.config.PoolSize, p))
		}
		list := v.(*muxConnTransList)
		trans, err := list.Get(network, addr)
		if err != errMuxConnListClosed {
			return trans, err
		}
		// The cleaner may still be closing this list. Leave any replacement intact.
		p.pool.CompareAndDelete(addr, list)
	}
}

func (p *muxConnTransPool) Put(trans *clientTransport) {
	idleTimeout := p.config.MaxIdleTimeout
	if idleTimeout <= 0 {
		return
	}
	if !atomic.CompareAndSwapInt32(&p.cleanerOnce, 0, 1) {
		return
	}
	// start cleaning background goroutine
	gofunc.RecoverGoFuncWithInfo(context.Background(), func() {
		for {
			p.closeIdle(time.Now())
			time.Sleep(idleTimeout)
		}
	}, gofunc.NewBasicInfo("", trans.Addr().String()))
}

func (p *muxConnTransPool) closeIdle(now time.Time) {
	p.pool.Range(func(key, value any) bool {
		list := value.(*muxConnTransList)
		transports := list.takeIdleTransports(now, p.config.MaxIdleTimeout)
		if transports == nil {
			return true
		}
		p.pool.CompareAndDelete(key, list)
		// Closing a transport can run callbacks that need the list lock.
		for _, trans := range transports {
			if trans != nil {
				_ = trans.Close(nil)
			}
		}
		return true
	})
}
