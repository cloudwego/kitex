/*
 * Copyright 2022 CloudWeGo Authors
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
	"context"
	"crypto/tls"
	"net"
	"time"

	"github.com/cloudwego/kitex/pkg/remote"
)

// NewDialer returns the default go net dialer.
func NewDialer() remote.Dialer {
	return &dialer{}
}

type dialer struct {
	net.Dialer
}

func (d *dialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return newCliConn(conn), nil
}

// NewTLSDialer completes the handshake within the connect budget. Use with
// NewCliTransHandlerFactory so pooled connections retain their bufiox state.
func NewTLSDialer(config *tls.Config) remote.Dialer {
	d := tls.Dialer{Config: config}
	return remote.SynthesizedDialer{DialFunc: func(network, address string, timeout time.Duration) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		conn, err := d.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return newCliConn(conn), nil
	}}
}
