/*
 * Copyright 2025 CloudWeGo Authors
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

package gonet

import (
	"crypto/tls"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/cloudwego/gopkg/bufiox"
)

var (
	_             bufioxReadWriter = &cliConn{}
	_             bufioxReadWriter = &svrConn{}
	errConnClosed error            = errors.New("connection has been closed")
)

type bufioxReadWriter interface {
	Reader() *bufiox.DefaultReader
	Writer() *bufiox.DefaultWriter
}

// cliConn implements the net.Conn interface.
type cliConn struct {
	net.Conn
	r      *bufiox.DefaultReader
	w      *bufiox.DefaultWriter
	closed uint32 // 1: closed
}

func newCliConn(conn net.Conn) *cliConn {
	return &cliConn{
		Conn: conn,
		r:    bufiox.NewDefaultReader(conn),
		w:    bufiox.NewDefaultWriter(conn),
	}
}

func (c *cliConn) Reader() *bufiox.DefaultReader {
	return c.r
}

func (c *cliConn) Writer() *bufiox.DefaultWriter {
	return c.w
}

func (c *cliConn) Read(b []byte) (int, error) {
	return c.r.Read(b)
}

// WatchIdle observes TLS close_notify even when the peer leaves TCP open.
// Only the long pool calls this, while it has exclusive ownership of the
// connection. Any application data between unary calls is unsolicited.
func (c *cliConn) WatchIdle() func() bool {
	conn, ok := c.Conn.(*tls.Conn)
	if !ok {
		return nil
	}
	if c.r.Buffered() != 0 || conn.SetReadDeadline(time.Time{}) != nil {
		return func() bool { return false }
	}
	done := make(chan bool, 1)
	go func() {
		var b [1]byte
		n, err := conn.Read(b[:])
		// A deadline imposed by checkout is the only successful interruption.
		done <- n == 0 && errors.Is(err, os.ErrDeadlineExceeded)
	}()
	return func() bool {
		if err := conn.SetReadDeadline(time.Now()); err != nil {
			return false
		}
		return <-done && conn.SetReadDeadline(time.Time{}) == nil && idleSocketQuiet(conn.NetConn())
	}
}

func (c *cliConn) Close() error {
	if atomic.CompareAndSwapUint32(&c.closed, 0, 1) {
		c.r.Release(nil)
		return c.Conn.Close()
	}
	return errConnClosed
}

// svrConn implements the net.Conn interface.
type svrConn struct {
	net.Conn
	r      *bufiox.DefaultReader
	w      *bufiox.DefaultWriter
	closed uint32 // 1: closed
}

func newSvrConn(conn net.Conn) *svrConn {
	return &svrConn{
		Conn: conn,
		r:    bufiox.NewDefaultReader(conn),
		w:    bufiox.NewDefaultWriter(conn),
	}
}

func (bc *svrConn) Read(b []byte) (int, error) {
	return bc.r.Read(b)
}

func (bc *svrConn) Close() error {
	if atomic.CompareAndSwapUint32(&bc.closed, 0, 1) {
		bc.r.Release(nil)
		return bc.Conn.Close()
	}
	return errConnClosed
}

func (bc *svrConn) Reader() *bufiox.DefaultReader {
	return bc.r
}

func (bc *svrConn) Writer() *bufiox.DefaultWriter {
	return bc.w
}

// NetConn exposes the transport beneath the bufiox wrapper, including the
// completed TLS handshake. Reads and writes still use the buffered connection.
func (c *cliConn) NetConn() net.Conn { return c.Conn }
func (c *svrConn) NetConn() net.Conn { return c.Conn }
