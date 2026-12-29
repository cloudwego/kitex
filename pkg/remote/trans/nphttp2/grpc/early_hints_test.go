/*
 *
 * Copyright 2014 gRPC authors.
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
 *
 * This file may have been modified by CloudWeGo authors. All CloudWeGo
 * Modifications are Copyright 2021 CloudWeGo Authors.
 */

package grpc

import (
	"bytes"
	"context"
	"testing"

	"github.com/cloudwego/netpoll"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/cloudwego/kitex/pkg/remote/trans/nphttp2/codes"
	"github.com/cloudwego/kitex/pkg/remote/trans/nphttp2/grpc/grpcframe"
	"github.com/cloudwego/kitex/pkg/remote/trans/nphttp2/metadata"
)

func TestEarlyHintsPerStream(t *testing.T) {
	var got []string
	ctx := WithEarlyHints(context.Background(), func(md metadata.MD) {
		got = append(got, md["link"][0])
	})
	a := &Stream{ctx: ctx, headerChan: make(chan struct{})}
	b := &Stream{ctx: context.Background(), headerChan: make(chan struct{})}
	c := &http2Client{activeStreams: map[uint32]*Stream{1: a, 3: b}}
	send := func(id uint32, code, value string) {
		c.operateHeaders(&grpcframe.MetaHeadersFrame{
			HeadersFrame: &grpcframe.HeadersFrame{FrameHeader: http2.FrameHeader{StreamID: id}},
			Fields:       []hpack.HeaderField{{Name: ":status", Value: code}, {Name: "content-type", Value: "application/grpc"}, {Name: "link", Value: value}},
		})
	}
	send(1, "103", "first")
	send(3, "103", "other")
	send(1, "103", "last")
	if len(got) != 2 || got[0] != "first" || got[1] != "last" {
		t.Fatal(got)
	}
	if !a.BytesReceived() || !b.BytesReceived() {
		t.Fatal("HTTP 103 counts as received bytes")
	}
	for _, st := range []*Stream{a, b} {
		select {
		case <-st.headerChan:
			t.Fatal("103 completed Header")
		default:
		}
	}
	send(1, "200", "final")
	send(3, "200", "independent")
	if !a.headerValid || !b.headerValid || a.header["link"][0] != "final" || b.header["link"][0] != "independent" {
		t.Fatal(a.header, b.header)
	}
}

func TestEarlyHintsCallbackPanic(t *testing.T) {
	var calls int
	ctx := metadata.MD{}.NewOutgoingContextWithEarlyHints(context.Background(), func(metadata.MD) {
		calls++
		if calls == 1 {
			panic("bad callback")
		}
	})
	c := newHintsClient()
	c.activeStreams[1].ctx = ctx
	c.operateHeaders(hintsFrame(1, "103"))
	c.operateHeaders(hintsFrame(1, "103"))
	c.operateHeaders(hintsFrame(3, "200"))
	c.operateHeaders(hintsFrame(1, "200"))
	if calls != 2 || !c.activeStreams[1].headerValid || !c.activeStreams[3].headerValid {
		t.Fatal("callback interrupted response processing")
	}
}

func newHintsClient() *http2Client {
	c := &http2Client{fc: &trInFlow{limit: 65535}, bufferPool: newBufferPool(), controlBuf: newControlBuffer(nil), activeStreams: make(map[uint32]*Stream)}
	for _, id := range []uint32{1, 3} {
		s := c.newStream(context.Background(), &CallHdr{})
		s.id = id
		s.fc = &inFlow{limit: 65535}
		c.activeStreams[id] = s
	}
	return c
}

func hintsFrame(id uint32, code string) *grpcframe.MetaHeadersFrame {
	return &grpcframe.MetaHeadersFrame{
		HeadersFrame: &grpcframe.HeadersFrame{FrameHeader: http2.FrameHeader{StreamID: id}},
		Fields:       []hpack.HeaderField{{Name: ":status", Value: code}, {Name: "content-type", Value: "application/grpc"}},
	}
}

func TestEarlyHintsInvalidResponse(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		afterFinal, endStream, truncated bool
	}{
		{name: "after_final_headers", afterFinal: true},
		{name: "end_stream", endStream: true},
		{name: "truncated", truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newHintsClient()
			s := c.activeStreams[1]
			s.ctx = WithEarlyHints(s.ctx, func(metadata.MD) {
				t.Error("invalid 103 reached the callback")
			})
			if tc.afterFinal {
				c.operateHeaders(hintsFrame(1, "200"))
			}
			f := hintsFrame(1, "103")
			if tc.endStream {
				f.Flags = http2.FlagHeadersEndStream
			}
			f.Truncated = tc.truncated
			c.operateHeaders(f)

			select {
			case <-s.Done():
			default:
				t.Fatal("invalid 103 left the stream open")
			}
			if st := s.Status(); st.Code() != codes.Internal || st.Message() != "invalid HTTP 103 response" {
				t.Fatalf("unexpected stream status: %v", st)
			}
			item, err := c.controlBuf.get(false)
			if err != nil {
				t.Fatal(err)
			}
			if reset, ok := item.(*cleanupStream); !ok || reset.streamID != s.id || !reset.rst || reset.rstCode != http2.ErrCodeProtocol {
				t.Fatalf("expected PROTOCOL_ERROR reset for stream %d, got %+v", s.id, item)
			}
			c.operateHeaders(hintsFrame(3, "200"))
			if !c.activeStreams[3].headerValid {
				t.Fatal("unrelated stream affected")
			}
		})
	}
}

func TestEarlyHintsDataOrdering(t *testing.T) {
	payload := []byte{0, 0, 0, 0, 1, 42}
	for _, tc := range []struct {
		name       string
		hints      int
		final, end bool
	}{
		{"before_headers", 0, false, false},
		{"after_hint", 1, false, false},
		{"after_hint_end", 1, false, true},
		{"ordinary", 0, true, false},
		{"two_hints", 2, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newHintsClient()
			s := c.activeStreams[1]
			for i := 0; i < tc.hints; i++ {
				c.operateHeaders(hintsFrame(1, "103"))
			}
			if tc.final {
				c.operateHeaders(hintsFrame(1, "200"))
			}
			var wire bytes.Buffer
			if err := http2.NewFramer(&wire, nil).WriteData(1, tc.end, payload); err != nil {
				t.Fatal(err)
			}
			fr := grpcframe.NewFramer(nil, netpoll.NewReader(&wire))
			frame, err := fr.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			c.handleData(frame.(*grpcframe.DataFrame))
			select {
			case msg := <-s.buf.get():
				if tc.final {
					if msg.err != nil || msg.buffer == nil || !bytes.Equal(msg.buffer.Bytes(), payload) {
						t.Fatal("lost valid DATA")
					}
				} else if msg.buffer != nil || msg.err == nil || s.Status().Code() != codes.Internal {
					t.Fatal("unexpected DATA delivery before response headers")
				}
			default:
				t.Fatal("missing DATA or stream error")
			}
			c.operateHeaders(hintsFrame(3, "200"))
			if !c.activeStreams[3].headerValid {
				t.Fatal("unrelated stream affected")
			}
		})
	}
}

func TestEarlyHintsTrailersOnly(t *testing.T) {
	c := newHintsClient()
	c.operateHeaders(hintsFrame(1, "103"))
	f := hintsFrame(1, "200")
	f.Flags = http2.FlagHeadersEndStream
	f.Fields = append(f.Fields, hpack.HeaderField{Name: "grpc-status", Value: "0"}, hpack.HeaderField{Name: "x-request-id", Value: "final-id"})
	c.operateHeaders(f)
	s := c.activeStreams[1]
	if ids := s.Trailer().Get("x-request-id"); !s.noHeaders || s.Status().Code() != codes.OK || len(ids) != 1 || ids[0] != "final-id" {
		t.Fatal(s.Status(), s.Trailer())
	}
}

func TestEarlyHintsDerivedStream(t *testing.T) {
	var parentCalls, childCalls int
	md := metadata.MD{}
	parent := md.NewOutgoingContextWithEarlyHints(context.Background(), func(metadata.MD) { parentCalls++ })
	// Another metadata handler must not discard this stream's subscription.
	parent = metadata.NewOutgoingContext(parent, md)
	c := newHintsClient()
	c.activeStreams[1].ctx = parent
	c.activeStreams[3].ctx = md.NewOutgoingContextWithEarlyHints(parent, nil)
	c.operateHeaders(hintsFrame(3, "103"))
	if parentCalls != 0 {
		t.Fatal("child updated parent")
	}
	explicit := WithEarlyHints(parent, func(metadata.MD) { childCalls++ })
	c.activeStreams[3].ctx = md.NewOutgoingContextWithEarlyHints(explicit, nil)
	c.operateHeaders(hintsFrame(3, "103"))
	c.operateHeaders(hintsFrame(1, "103"))
	if parentCalls != 1 || childCalls != 1 {
		t.Fatal(parentCalls, childCalls)
	}
}
