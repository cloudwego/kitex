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

package gonet

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTLSDialerRetainsVerifiedPeer(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	conn, err := NewTLSDialer(&tls.Config{RootCAs: roots}).DialTimeout("tcp", srv.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw := conn.(*cliConn).NetConn()
	state := raw.(*tls.Conn).ConnectionState()
	if !state.HandshakeComplete || len(state.VerifiedChains) == 0 || !state.VerifiedChains[0][0].Equal(srv.Certificate()) {
		t.Fatal("verified TLS chain missing after dial")
	}
	if newSvrConn(raw).NetConn() != raw {
		t.Fatal("server wrapper did not preserve TLS")
	}
}

// A pipe makes writes complete only after the idle TLS reader has taken the
// record. No sleep is needed between sending close_notify and checking reuse.
func idleTLSPair(t *testing.T) (*cliConn, *tls.Conn) {
	t.Helper()
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	deadline := time.Now().Add(5 * time.Second)
	a.SetDeadline(deadline)
	b.SetDeadline(deadline)
	client := tls.Client(a, &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"})
	server := tls.Server(b, fixture.TLS.Clone())
	ready := make(chan error, 1)
	go func() { ready <- server.Handshake() }()
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	return newCliConn(client), server
}

func TestTLSIdleWatch(t *testing.T) {
	for _, mode := range []string{"healthy", "close_notify", "tcp", "unsolicited", "buffered", "discard"} {
		t.Run(mode, func(t *testing.T) {
			client, peer := idleTLSPair(t)
			if mode == "buffered" {
				go peer.Write([]byte("xy"))
				if _, err := client.Reader().Peek(1); err != nil {
					t.Fatal(err)
				}
			}
			// The previous RPC's read deadline must not leak into the watch.
			if err := client.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			stop := client.WatchIdle()
			switch mode {
			case "healthy":
				if !stop() {
					t.Fatal("healthy connection discarded")
				}
				go peer.Write([]byte{'x'})
				var buf [1]byte
				if _, err := io.ReadFull(client, buf[:]); err != nil || buf[0] != 'x' {
					t.Fatalf("read after checkout: %q, %v", buf, err)
				}
				return
			case "close_notify":
				if err := peer.CloseWrite(); err != nil {
					t.Fatal(err)
				}
			case "tcp":
				peer.NetConn().Close()
			case "unsolicited":
				if _, err := peer.Write([]byte{'x'}); err != nil {
					t.Fatal(err)
				}
			case "discard":
				peer.NetConn().Close()
				client.Close()
			}
			if stop() {
				t.Fatal("invalid connection reused")
			}
		})
	}
}
