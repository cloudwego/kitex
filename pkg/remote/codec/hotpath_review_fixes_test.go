package codec

import (
	"context"
	"fmt"
	"testing"

	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/cloudwego/kitex/pkg/serviceinfo"
)

type fixedServiceSearcher struct {
	svc *serviceinfo.ServiceInfo
}

func (s fixedServiceSearcher) SearchService(svcName, methodName string, strict bool, codec serviceinfo.PayloadCodec) *serviceinfo.ServiceInfo {
	if s.svc != nil && (svcName == "" || svcName == s.svc.ServiceName) {
		return s.svc
	}
	return nil
}

func TestSetOrCheckMethodNameBytesPreservesUnknownAndLargeMap(t *testing.T) {
	methods := make(map[string]serviceinfo.MethodInfo, 16)
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("Method%02d", i)
		methods[name] = serviceinfo.NewMethodInfo(nil, nil, nil, false)
	}
	methods["NilMethod"] = nil
	svc := &serviceinfo.ServiceInfo{
		ServiceName:  "LargeSvc",
		PayloadCodec: serviceinfo.Thrift,
		Methods:      methods,
	}
	ctx := remote.WithServiceSearcher(context.Background(), fixedServiceSearcher{svc: svc})

	newServerMsg := func(svcName string) (remote.Message, rpcinfo.RPCInfo) {
		ink := rpcinfo.NewServerInvocation()
		if svcName != "" {
			ink.(rpcinfo.InvocationSetter).SetServiceName(svcName)
		}
		ri := rpcinfo.NewRPCInfo(nil, rpcinfo.NewEndpointInfo("", "", nil, nil), ink, rpcinfo.NewRPCConfig(), rpcinfo.NewRPCStats())
		return remote.NewMessage(nil, ri, remote.Call, remote.Server), ri
	}

	// Happy path on large map (> 8 methods) uses cached O(1) index.
	msg, ri := newServerMsg("LargeSvc")
	got, err := SetOrCheckMethodNameBytes(ctx, []byte("Method11"), msg)
	if err != nil || got != "Method11" || ri.Invocation().MethodInfo() == nil {
		t.Fatalf("large map lookup failed: got=%q err=%v mi=%v", got, err, ri.Invocation().MethodInfo())
	}

	// Nil MethodInfo in Methods map must NOT be returned as a valid match.
	msg, ri = newServerMsg("LargeSvc")
	_, err = SetOrCheckMethodNameBytes(ctx, []byte("NilMethod"), msg)
	if err == nil {
		t.Fatal("expected UnknownMethod error for nil MethodInfo entry")
	}
	if ri.Invocation().MethodName() != "NilMethod" {
		t.Fatalf("UnknownMethod lost MethodName(): got %q, want NilMethod", ri.Invocation().MethodName())
	}

	// Unknown method must preserve MethodName() for exception reply encoding.
	msg, ri = newServerMsg("LargeSvc")
	_, err = SetOrCheckMethodNameBytes(ctx, []byte("NoSuchMethod"), msg)
	if err == nil {
		t.Fatal("expected UnknownMethod error")
	}
	if ri.Invocation().MethodName() != "NoSuchMethod" {
		t.Fatalf("UnknownMethod lost MethodName(): got %q, want NoSuchMethod", ri.Invocation().MethodName())
	}

	// Unknown service must preserve MethodName().
	msg, ri = newServerMsg("OtherSvc")
	_, err = SetOrCheckMethodNameBytes(ctx, []byte("Foo"), msg)
	if err == nil {
		t.Fatal("expected UnknownService error")
	}
	if ri.Invocation().MethodName() != "Foo" {
		t.Fatalf("UnknownService lost MethodName(): got %q, want Foo", ri.Invocation().MethodName())
	}
}
