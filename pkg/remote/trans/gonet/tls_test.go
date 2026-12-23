package gonet

import (
	"crypto/tls"
	"crypto/x509"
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
