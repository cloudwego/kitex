//go:build unix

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
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Queue close_notify before the pool even starts its reader. Immediate
// checkout must not let its expired deadline mask an already readable socket.
func TestTLSIdleWatchImmediateCheckout(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	listener, err := tls.Listen("tcp", "127.0.0.1:0", fixture.TLS.Clone())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	connected := make(chan *tls.Conn, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			connected <- nil
			return
		}
		conn := peer.(*tls.Conn)
		if err := conn.Handshake(); err != nil {
			conn.Close()
			connected <- nil
			return
		}
		connected <- conn
	}()
	dialer := NewTLSDialer(&tls.Config{RootCAs: roots})
	client, err := dialer.DialTimeout("tcp", listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer := <-connected
	if peer == nil {
		t.Fatal("TLS accept or handshake failed")
	}
	defer peer.Close()
	if err := peer.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	c := client.(*cliConn)
	deadline := time.Now().Add(time.Second)
	for idleSocketQuiet(c.Conn.(*tls.Conn).NetConn()) {
		if time.Now().After(deadline) {
			t.Fatal("close_notify did not arrive")
		}
		time.Sleep(time.Millisecond)
	}
	stop := c.WatchIdle()
	if stop() {
		t.Fatal("queued close_notify was missed")
	}
}
