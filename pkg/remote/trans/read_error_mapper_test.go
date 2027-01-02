package trans

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudwego/kitex/internal/mocks"
	"github.com/cloudwego/kitex/internal/test"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec/perrors"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

// readErrorLifecycle implements the optional read-error mapper and error-reply
// decorator so the server handler turns a pre-lifecycle decode failure into the
// exception the sidecar would send.
type readErrorLifecycle struct{}

func (readErrorLifecycle) ClientPrepare(context.Context, *remote.UnaryCall) error  { return nil }
func (readErrorLifecycle) ClientFinish(context.Context, *remote.UnaryCall) error   { return nil }
func (readErrorLifecycle) ServerBegin(context.Context, *remote.UnaryCall) error    { return nil }
func (readErrorLifecycle) ServerResponse(context.Context, *remote.UnaryCall) error { return nil }
func (readErrorLifecycle) ServerComplete(context.Context, *remote.UnaryCall) error { return nil }
func (readErrorLifecycle) MapReadError(_ context.Context, _ *remote.UnaryCall, err error) *remote.TransError {
	// Build a fresh TransError: remote.NewTransError returns an existing
	// *TransError unchanged, so it cannot reclassify a decoder ProtocolError.
	return remote.NewTransErrorWithMsg(1303, "error_code=1303 "+err.Error())
}
func (readErrorLifecycle) DecorateErrorReply(_ context.Context, call *remote.UnaryCall, msg remote.Message, err error) {
	transErr, ok := err.(*remote.TransError)
	if !ok {
		return
	}
	h := remote.Headers(msg)
	h.SetString("sc", strconv.Itoa(int(transErr.TypeID())))
	if call != nil && call.Conn != nil && call.Conn.RemoteAddr() != nil {
		h.SetString("rip", call.Conn.RemoteAddr().String())
	}
}

// lifecycleCodec adds the unary wire hook the server handler requires when a
// lifecycle is configured, and records the encoded exception message.
type lifecycleCodec struct {
	MockCodec
	encoded     bool
	encodedType remote.MessageType
	encodedData interface{}
	encodedTags map[string]interface{}
	encodedSC   string
	encodedRIP  string
	encodeErr   error
}

func (c *lifecycleCodec) PrepareUnaryWire(context.Context, remote.Message, *remote.UnaryCall) error {
	return nil
}

func (c *lifecycleCodec) Encode(ctx context.Context, msg remote.Message, out remote.ByteBuffer) error {
	c.encoded = true
	c.encodedType = msg.MessageType()
	c.encodedData = msg.Data()
	c.encodedTags = make(map[string]interface{}, len(msg.Tags()))
	for k, v := range msg.Tags() {
		c.encodedTags[k] = v
	}
	h := remote.Headers(msg)
	c.encodedSC = h.String("sc")
	c.encodedRIP = h.String("rip")
	return c.encodeErr
}

// protocolErrorLifecycle maps a decoder ProtocolError TransError to the mesh
// deserialize error and records whether the mapper was consulted.
type protocolErrorLifecycle struct {
	readErrorLifecycle
	mapped bool
}

func (p *protocolErrorLifecycle) MapReadError(_ context.Context, _ *remote.UnaryCall, err error) *remote.TransError {
	var protocolErr perrors.ProtocolError
	if errors.As(err, &protocolErr) {
		p.mapped = true
		return remote.NewTransErrorWithMsg(1303, "error_code=1303 "+err.Error())
	}
	var transErr *remote.TransError
	if !errors.As(err, &transErr) || transErr.TypeID() != remote.ProtocolError {
		return nil
	}
	p.mapped = true
	return remote.NewTransErrorWithMsg(1303, "error_code=1303 "+err.Error())
}

func TestSvrTransHandlerMapsReadError(t *testing.T) {
	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}
	codec := &lifecycleCodec{}
	codec.DecodeFunc = func(context.Context, remote.Message, remote.ByteBuffer) error {
		return perrors.NewProtocolErrorWithMsg("bad ttheader")
	}
	opt := &remote.ServerOption{
		Codec:       codec,
		Option:      remote.Option{UnaryLifecycle: readErrorLifecycle{}},
		SvcSearcher: svcSearcher,
		InitOrResetRPCInfoFunc: func(ri rpcinfo.RPCInfo, addr net.Addr) rpcinfo.RPCInfo {
			rpcinfo.AsMutableEndpointInfo(ri.From()).SetAddress(addr)
			return ri
		},
	}
	ri := rpcinfo.NewRPCInfo(rpcinfo.EmptyEndpointInfo(), rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{}),
		rpcinfo.NewInvocation("", mocks.MockMethod), nil, rpcinfo.NewRPCStats())
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)

	svrHandler, err := NewDefaultSvrTransHandler(opt, ext)
	test.Assert(t, err == nil)
	pl := remote.NewTransPipeline(svrHandler)
	svrHandler.SetPipeline(pl)
	conn := &mocks.Conn{RemoteAddrFunc: func() net.Addr {
		return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4567}
	}}
	err = svrHandler.OnRead(ctx, conn)
	test.Assert(t, err != nil)
	test.Assert(t, codec.encoded)
	test.Assert(t, codec.encodedType == remote.Exception)
	transErr, ok := codec.encodedData.(*remote.TransError)
	test.Assert(t, ok)
	test.Assert(t, transErr.TypeID() == 1303)
	test.Assert(t, codec.encodedSC == "1303")
	test.Assert(t, codec.encodedRIP == "127.0.0.1:4567")
}

func runReadErrorHandler(t *testing.T, codec *lifecycleCodec, lifecycle remote.UnaryLifecycle, method string) error {
	t.Helper()
	buf := remote.NewReaderWriterBuffer(1024)
	ext := &MockExtension{
		NewWriteByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
		NewReadByteBufferFunc: func(ctx context.Context, conn net.Conn, msg remote.Message) remote.ByteBuffer {
			return buf
		},
	}
	opt := &remote.ServerOption{
		Codec:       codec,
		Option:      remote.Option{UnaryLifecycle: lifecycle},
		SvcSearcher: svcSearcher,
		InitOrResetRPCInfoFunc: func(ri rpcinfo.RPCInfo, addr net.Addr) rpcinfo.RPCInfo {
			rpcinfo.AsMutableEndpointInfo(ri.From()).SetAddress(addr)
			return ri
		},
	}
	ri := rpcinfo.NewRPCInfo(rpcinfo.EmptyEndpointInfo(), rpcinfo.FromBasicInfo(&rpcinfo.EndpointBasicInfo{}),
		rpcinfo.NewInvocation("", method), nil, rpcinfo.NewRPCStats())
	ctx := rpcinfo.NewCtxWithRPCInfo(context.Background(), ri)
	h, err := NewDefaultSvrTransHandler(opt, ext)
	if err != nil {
		t.Fatal(err)
	}
	pl := remote.NewTransPipeline(h)
	h.SetPipeline(pl)
	conn := &mocks.Conn{RemoteAddrFunc: func() net.Addr {
		return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4567}
	}}
	return h.OnRead(ctx, conn)
}

func TestSvrTransHandlerMapsProtocolTransError(t *testing.T) {
	codec := &lifecycleCodec{}
	codec.DecodeFunc = func(context.Context, remote.Message, remote.ByteBuffer) error {
		return remote.NewTransErrorWithMsg(remote.ProtocolError, "invalid FastRead body")
	}
	lifecycle := &protocolErrorLifecycle{}
	_ = runReadErrorHandler(t, codec, lifecycle, mocks.MockMethod)
	if !lifecycle.mapped {
		t.Fatal("ProtocolError TransError skipped the mapper")
	}
	if !codec.encoded {
		t.Fatal("no reply encoded")
	}
	transErr, ok := codec.encodedData.(*remote.TransError)
	if !ok || transErr.TypeID() != 1303 || !strings.HasPrefix(transErr.Error(), "error_code=1303 ") {
		t.Fatalf("encoded reply = %v, want 1303 with mesh prefix", transErr)
	}
}

func TestSvrTransHandlerKeepsUnknownMethodTransError(t *testing.T) {
	codec := &lifecycleCodec{}
	codec.DecodeFunc = func(context.Context, remote.Message, remote.ByteBuffer) error {
		return remote.NewTransErrorWithMsg(remote.UnknownMethod, "unknown method X")
	}
	lifecycle := &protocolErrorLifecycle{}
	_ = runReadErrorHandler(t, codec, lifecycle, mocks.MockMethod)
	if lifecycle.mapped {
		t.Fatal("UnknownMethod TransError was mapped")
	}
	if !codec.encoded {
		t.Fatal("no reply encoded")
	}
	transErr, ok := codec.encodedData.(*remote.TransError)
	if !ok || transErr.TypeID() != remote.UnknownMethod {
		t.Fatalf("encoded reply = %v, want type %d", transErr, remote.UnknownMethod)
	}
}

func TestSvrTransHandlerMarksEarlyException(t *testing.T) {
	codec := &lifecycleCodec{}
	codec.DecodeFunc = func(context.Context, remote.Message, remote.ByteBuffer) error {
		return perrors.NewProtocolErrorWithMsg("bad ttheader")
	}
	lifecycle := &protocolErrorLifecycle{}
	_ = runReadErrorHandler(t, codec, lifecycle, "")
	if !codec.encoded {
		t.Fatal("no reply encoded")
	}
	if codec.encodedType != remote.Exception || codec.encodedTags[remote.EarlyException] != true {
		t.Fatalf("early reply type=%v tags=%v", codec.encodedType, codec.encodedTags)
	}
	transErr, ok := codec.encodedData.(*remote.TransError)
	if !ok || transErr.TypeID() != 1303 {
		t.Fatalf("early reply = %v, want 1303", transErr)
	}
}

func TestSvrTransHandlerPreservesParseErrorOnReplyWriteFailure(t *testing.T) {
	codec := &lifecycleCodec{encodeErr: errors.New("encode boom")}
	codec.DecodeFunc = func(context.Context, remote.Message, remote.ByteBuffer) error {
		return perrors.NewProtocolErrorWithMsg("bad ttheader")
	}
	lifecycle := &protocolErrorLifecycle{}
	err := runReadErrorHandler(t, codec, lifecycle, "")
	if err == nil || !strings.Contains(err.Error(), "bad ttheader") {
		t.Fatalf("OnRead error = %v, want original parse error", err)
	}
	if strings.Contains(err.Error(), "encode boom") {
		t.Fatalf("OnRead error = %v, reply write error masked the parse error", err)
	}
}
