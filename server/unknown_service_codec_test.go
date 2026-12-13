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

package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/cloudwego/gopkg/bufiox"

	igeneric "github.com/cloudwego/kitex/internal/generic"
	"github.com/cloudwego/kitex/internal/mocks"
	iserver "github.com/cloudwego/kitex/internal/server"
	"github.com/cloudwego/kitex/pkg/generic"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
	"github.com/cloudwego/kitex/pkg/streaming"
	"github.com/cloudwego/kitex/transport"
)

func TestUnknownServicePayloadCodecCache(t *testing.T) {
	for _, name := range []string{"MissingService", ""} {
		for _, first := range []serviceinfo.PayloadCodec{serviceinfo.Thrift, serviceinfo.Protobuf} {
			for _, mixed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%q/%s/mixed=%t", name, first, mixed), func(t *testing.T) {
					s := newUnknownCodecServer(t, &generic.ServiceV2{})
					other := first
					if mixed {
						other = otherPayloadCodec(first)
					}
					one := s.svcs.SearchService(name, "Echo", true, first)
					two := s.svcs.SearchService(name, "Echo", true, other)
					again := s.svcs.SearchService(name, "Echo", true, first)
					if one == nil || two == nil || again == nil {
						t.Fatal("unknown service lookup returned nil")
					}
					if one.ServiceName != name || two.ServiceName != name {
						t.Fatal("unknown service lookup changed the requested name")
					}
					if one.PayloadCodec != first || two.PayloadCodec != other {
						t.Errorf("codec sequence %s -> %s returned %s -> %s", first, other, one.PayloadCodec, two.PayloadCodec)
					}
					if one != again {
						t.Error("repeated same-codec lookup did not reuse its service info")
					}
					if mixed && one == two {
						t.Error("different codecs shared the same service info")
					}
				})
			}
		}
	}
}

func TestUnknownServiceDefaultCodecDispatch(t *testing.T) {
	forUnknownCodecDispatch(t, func(t *testing.T, name string, payloadCodec serviceinfo.PayloadCodec, warm bool) {
		request, response := unknownCodecWireData(payloadCodec)
		calls := 0
		s := newUnknownCodecServer(t, &generic.ServiceV2{GenericCall: func(ctx context.Context, service, method string, input interface{}) (interface{}, error) {
			calls++
			checkUnknownCodecCall(t, ctx, service, method, name, payloadCodec)
			if input, ok := input.([]byte); !ok || !bytes.Equal(input, request) {
				t.Fatalf("handler request = %#v; want %v", input, request)
			}
			return response, nil
		}})
		warmUnknownCodec(t, s, name, payloadCodec, warm)
		ctx, ri := newUnknownCodecRPCContext(name)
		ctx = remote.WithServiceSearcher(ctx, s.svcs)
		message := remote.NewMessage(nil, ri, remote.Call, remote.Server)
		defer remote.RecycleMessage(message)
		input := remote.NewReaderBuffer(encodeUnknownCodecRequest(t, name, payloadCodec, request))
		defer input.Release(nil)
		if err := codec.NewDefaultCodec().Decode(ctx, message, input); err != nil {
			t.Fatal(err)
		}
		if ri.Config().PayloadCodec() != payloadCodec {
			t.Fatalf("decoder selected %s; want %s", ri.Config().PayloadCodec(), payloadCodec)
		}
		method := ri.Invocation().MethodInfo()
		args := message.Data().(*generic.Args)
		result := method.NewResult().(*generic.Result)
		if err := s.invokeHandleEndpoint()(ctx, args, result); err != nil {
			t.Fatal(err)
		}
		encoded, err := writeUnknownCodecResult(ctx, result, payloadCodec)
		if err != nil || !bytes.Equal(encoded, response) {
			t.Fatalf("response = %v, %v; want %v", encoded, err, response)
		}
		if calls != 1 {
			t.Fatalf("handler called %d times; want 1", calls)
		}
	})
}

func TestUnknownServiceStreamingCodecDispatch(t *testing.T) {
	forUnknownCodecDispatch(t, func(t *testing.T, name string, payloadCodec serviceinfo.PayloadCodec, warm bool) {
		request, response := unknownCodecWireData(payloadCodec)
		calls := 0
		s := newUnknownCodecServer(t, &generic.ServiceV2{BidiStreaming: func(ctx context.Context, service, method string, stream generic.BidiStreamingServer) error {
			calls++
			checkUnknownCodecCall(t, ctx, service, method, name, payloadCodec)
			input, err := stream.Recv(ctx)
			if err != nil {
				return err
			}
			if input, ok := input.([]byte); !ok || !bytes.Equal(input, request) {
				t.Fatalf("stream request = %#v; want %v", input, request)
			}
			return stream.Send(ctx, response)
		}})
		warmUnknownCodec(t, s, name, payloadCodec, warm)
		ctx, ri := unknownCodecRPCContext(name, payloadCodec)
		ctx = igeneric.WithGenericStreamingMode(ctx, serviceinfo.StreamingBidirectional)
		info := s.svcs.SearchService(name, "Echo", true, payloadCodec)
		if info == nil {
			t.Fatal("unknown service lookup returned nil")
		}
		ri.Invocation().(rpcinfo.InvocationSetter).SetMethodInfo(info.MethodInfo(ctx, "Echo"))
		wire := &unknownCodecStream{codec: payloadCodec, request: request}
		if err := s.streamHandleEndpoint()(ctx, wire); err != nil {
			t.Fatal(err)
		}
		if calls != 1 || wire.received != 1 || wire.sent != 1 || !bytes.Equal(wire.response, response) {
			t.Fatalf("stream calls=%d recv=%d send=%d response=%v; want one exchange and %v", calls, wire.received, wire.sent, wire.response, response)
		}
	})
}

func TestUnknownServiceKeepsRegisteredRoutes(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		for _, warm := range []bool{false, true} {
			t.Run(fmt.Sprintf("fallback=%t/warm=%t", fallback, warm), func(t *testing.T) {
				s := newUnknownCodecServer(t, &generic.ServiceV2{})
				registered := mocks.ServiceInfo()
				handler := mocks.MyServiceHandler()
				var options []RegisterOption
				if fallback {
					options = append(options, WithFallbackService())
				}
				if err := s.RegisterService(registered, handler, options...); err != nil {
					t.Fatal(err)
				}
				if err := s.svcs.check(false); err != nil {
					t.Fatal(err)
				}
				if warm && s.svcs.SearchService("OtherUnknownService", "Echo", true, serviceinfo.Protobuf) == nil {
					t.Fatal("unrelated protobuf service lookup returned nil")
				}
				name := registered.ServiceName
				strict := true
				if fallback {
					name, strict = "", false
				}
				got := s.svcs.SearchService(name, mocks.MockMethod, strict, registered.PayloadCodec)
				if got == nil || got.ServiceName != registered.ServiceName || got.PayloadCodec != registered.PayloadCodec ||
					got.MethodInfo(context.Background(), mocks.MockMethod) != registered.MethodInfo(context.Background(), mocks.MockMethod) {
					t.Fatal("known/fallback route changed the registered method or payload codec")
				}
				if svc := s.svcs.getService(got.ServiceName); svc == nil || svc.getHandler(mocks.MockMethod) != handler {
					t.Fatal("known/fallback route changed the registered handler")
				}
			})
		}
	}
}

// This is the registration used by genericserver.RegisterUnknownServiceOrMethodHandler.
// No server is initialized or started and no listener/connection is created.
func newUnknownCodecServer(t *testing.T, handler *generic.ServiceV2) *server {
	t.Helper()
	s := NewServer().(*server)
	if err := s.RegisterService(&serviceinfo.ServiceInfo{ServiceName: "$UnknownService"}, handler, iserver.WithUnknownService()); err != nil {
		t.Fatal(err)
	}
	return s
}

func forUnknownCodecDispatch(t *testing.T, run func(*testing.T, string, serviceinfo.PayloadCodec, bool)) {
	t.Helper()
	for _, name := range []string{"MissingService", ""} {
		for _, payloadCodec := range []serviceinfo.PayloadCodec{serviceinfo.Thrift, serviceinfo.Protobuf} {
			for _, warm := range []bool{false, true} {
				t.Run(fmt.Sprintf("%q/%s/warm=%t", name, payloadCodec, warm), func(t *testing.T) {
					defer func() {
						if failure := recover(); failure != nil {
							t.Errorf("unknown handler dispatch panicked: %v", failure)
						}
					}()
					run(t, name, payloadCodec, warm)
				})
			}
		}
	}
}

func warmUnknownCodec(t *testing.T, s *server, name string, payloadCodec serviceinfo.PayloadCodec, warm bool) {
	t.Helper()
	if warm && s.svcs.SearchService(name, "Echo", true, otherPayloadCodec(payloadCodec)) == nil {
		t.Fatal("initial unknown service lookup returned nil")
	}
}

func otherPayloadCodec(payloadCodec serviceinfo.PayloadCodec) serviceinfo.PayloadCodec {
	if payloadCodec == serviceinfo.Thrift {
		return serviceinfo.Protobuf
	}
	return serviceinfo.Thrift
}

func unknownCodecRPCContext(service string, payloadCodec serviceinfo.PayloadCodec) (context.Context, rpcinfo.RPCInfo) {
	ctx, ri := newUnknownCodecRPCContext(service)
	rpcinfo.AsMutableRPCConfig(ri.Config()).SetPayloadCodec(payloadCodec)
	return ctx, ri
}

func newUnknownCodecRPCContext(service string) (context.Context, rpcinfo.RPCInfo) {
	ri := rpcinfo.NewRPCInfo(nil, rpcinfo.NewEndpointInfo("", "", nil, nil), rpcinfo.NewInvocation(service, "Echo"), rpcinfo.NewRPCConfig(), rpcinfo.NewRPCStats())
	return rpcinfo.NewCtxWithRPCInfo(context.Background(), ri), ri
}

func encodeUnknownCodecRequest(t *testing.T, name string, payloadCodec serviceinfo.PayloadCodec, request []byte) []byte {
	t.Helper()
	var g generic.Generic
	if payloadCodec == serviceinfo.Thrift {
		g = generic.BinaryThriftGenericV2(name)
	} else {
		g = generic.BinaryPbGeneric(name, "")
	}
	info := generic.ServiceInfoWithGeneric(g)
	args := info.MethodInfo(context.Background(), "Echo").NewArgs().(*generic.Args)
	args.Request = request
	ctx, ri := unknownCodecRPCContext(name, payloadCodec)
	if err := rpcinfo.AsMutableRPCConfig(ri.Config()).SetTransportProtocol(transport.Framed); err != nil {
		t.Fatal(err)
	}
	message := remote.NewMessage(args, ri, remote.Call, remote.Client)
	defer remote.RecycleMessage(message)
	output := remote.NewWriterBuffer(0)
	defer output.Release(nil)
	if err := codec.NewDefaultCodec().Encode(ctx, message, output); err != nil {
		t.Fatal(err)
	}
	data, err := output.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), data...)
}

func checkUnknownCodecCall(t *testing.T, ctx context.Context, service, method, wantService string, wantCodec serviceinfo.PayloadCodec) {
	t.Helper()
	if service != wantService || method != "Echo" || rpcinfo.GetRPCInfo(ctx).Config().PayloadCodec() != wantCodec {
		t.Fatalf("handler service=%q method=%q codec=%s; want %q/Echo/%s", service, method, rpcinfo.GetRPCInfo(ctx).Config().PayloadCodec(), wantService, wantCodec)
	}
}

func unknownCodecWireData(payloadCodec serviceinfo.PayloadCodec) ([]byte, []byte) {
	if payloadCodec == serviceinfo.Thrift {
		return []byte{0}, []byte{0} // Empty Thrift Arg/Result structs end with STOP.
	}
	return []byte{0x0a, 0x01, 'q'}, []byte{0x0a, 0x01, 'r'} // Valid protobuf string fields.
}

func readUnknownCodecArgs(ctx context.Context, args *generic.Args, payloadCodec serviceinfo.PayloadCodec, data []byte) error {
	if payloadCodec == serviceinfo.Protobuf {
		return args.ReadPb(ctx, "Echo", data)
	}
	reader := bufiox.NewBytesReader(data)
	defer reader.Release(nil)
	return args.Read(ctx, "Echo", len(data), reader)
}

func writeUnknownCodecResult(ctx context.Context, result *generic.Result, payloadCodec serviceinfo.PayloadCodec) ([]byte, error) {
	if payloadCodec == serviceinfo.Protobuf {
		data, err := result.WritePb(ctx, "Echo")
		if err != nil {
			return nil, err
		}
		return data.([]byte), nil
	}
	var data []byte
	writer := bufiox.NewBytesWriter(&data)
	if err := result.Write(ctx, "Echo", writer); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return data, nil
}

type unknownCodecStream struct {
	codec             serviceinfo.PayloadCodec
	request, response []byte
	received, sent    int
}

func (s *unknownCodecStream) RecvMsg(ctx context.Context, message interface{}) error {
	if s.received != 0 {
		return io.EOF
	}
	s.received++
	return readUnknownCodecArgs(ctx, message.(*generic.Args), s.codec, s.request)
}

func (s *unknownCodecStream) SendMsg(ctx context.Context, message interface{}) error {
	s.sent++
	var err error
	s.response, err = writeUnknownCodecResult(ctx, message.(*generic.Result), s.codec)
	return err
}

func (*unknownCodecStream) SetHeader(streaming.Header) error   { return nil }
func (*unknownCodecStream) SendHeader(streaming.Header) error  { return nil }
func (*unknownCodecStream) SetTrailer(streaming.Trailer) error { return nil }
