/*
 * Copyright 2021 CloudWeGo Authors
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

package transmeta

import (
	"context"

	"github.com/bytedance/gopkg/cloud/metainfo"

	"github.com/cloudwego/kitex/pkg/logid"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/trans/nphttp2/metadata"
	"github.com/cloudwego/kitex/pkg/remote/transmeta"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
)

// singletons .
var (
	MetainfoClientHandler = new(metainfoClientHandler)
	MetainfoServerHandler = new(metainfoServerHandler)

	_ remote.MetaHandler          = MetainfoClientHandler
	_ remote.StreamingMetaHandler = MetainfoClientHandler
	_ remote.MetaHandler          = MetainfoServerHandler
	_ remote.StreamingMetaHandler = MetainfoServerHandler
)

type metainfoClientHandler struct{}

func (mi *metainfoClientHandler) OnConnectStream(ctx context.Context) (context.Context, error) {
	// gRPC send meta when connection is establishing
	// so put metainfo into metadata before sending http2 headers
	ri := rpcinfo.GetRPCInfo(ctx)
	if isGRPC(ri) {
		// append kitex metainfo into metadata list
		// kitex metainfo key starts with " rpc-transit-xxx "
		md, ok := metadata.FromOutgoingContext(ctx)
		if !ok {
			md = metadata.MD{}
		}
		saveOutboundMetaInfoToHTTPHeader(ctx, metainfo.HTTPHeader(md))
		if streamLogID := logid.GetStreamLogID(ctx); streamLogID != "" {
			md[transmeta.HTTPStreamLogID] = []string{streamLogID}
		}
		ctx = metadata.NewOutgoingContext(ctx, md)
	}
	return ctx, nil
}

func (mi *metainfoClientHandler) OnReadStream(ctx context.Context) (context.Context, error) {
	return ctx, nil
}

func (mi *metainfoClientHandler) WriteMeta(ctx context.Context, sendMsg remote.Message) (context.Context, error) {
	if metainfo.HasMetaInfo(ctx) {
		h := remote.Headers(sendMsg)
		if !h.SharedFields() {
			kvs := make(map[string]string)
			metainfo.SaveMetaInfoToMap(ctx, kvs)
			sendMsg.TransInfo().PutTransStrInfo(kvs)
			return ctx, nil
		}
		// Reuse the request-scoped forward snapshot (shared with the Base
		// handler) instead of walking the metainfo node again.
		var snap *metainfo.ForwardMetaSnapshot
		ctx, snap = metainfo.SnapshotForward(ctx)
		if snap.Len() != 0 {
			if !h.AppendForwardSnapshot(snap) {
				for _, entry := range snap.Entries() {
					h.SetString(entry.Key, entry.Value)
				}
			}
		}
	}
	return ctx, nil
}

func (mi *metainfoClientHandler) ReadMeta(ctx context.Context, recvMsg remote.Message) (context.Context, error) {
	headers := remote.Headers(recvMsg)
	if !headers.Available() {
		return ctx, nil
	}
	if !headers.SharedFields() {
		if kvs := recvMsg.TransInfo().TransStrInfo(); len(kvs) > 0 {
			metainfo.SetBackwardValuesFromMap(ctx, kvs)
		}
		return ctx, nil
	}
	// SetBackwardValues is a no-op without a receiver. Skip the header walk
	// when the caller did not opt into backward values.
	if !metainfo.HasBackwardValues(ctx) {
		return ctx, nil
	}
	// Collect owned key/value pairs and hand them to the receiver with one
	// lock, instead of building a temporary map and hashing every key.
	// Size for up to 32 string response headers on the stack.
	var small [64]string
	pairs := headers.AppendStringPairsOwned(small[:0])
	if len(pairs) > 0 {
		metainfo.SetBackwardValues(ctx, pairs...)
	}
	return ctx, nil
}

type metainfoServerHandler struct{}

func (mi *metainfoServerHandler) ReadMeta(ctx context.Context, recvMsg remote.Message) (context.Context, error) {
	headers := remote.Headers(recvMsg)
	if !headers.SharedFields() {
		if headers.Available() {
			if kvs := recvMsg.TransInfo().TransStrInfo(); len(kvs) > 0 {
				ctx = metainfo.SetMetaInfoFromMap(ctx, kvs)
			}
		}
		return metainfo.WithBackwardValuesToSend(ctx), nil
	}
	if nctx, ok := readMetaInfoDirect(ctx, headers); ok {
		return nctx, nil
	}
	// readMetaInfoDirect already classified every active entry with the same
	// prefixes and empty-value rules as the pair/map fallbacks, so a miss means
	// there is no forward metainfo to publish. Skip the two redundant full
	// header scans (and their scratch buffers).
	ctx = metainfo.WithBackwardValuesToSendInline(ctx)
	return ctx, nil
}

func (mi *metainfoServerHandler) OnConnectStream(ctx context.Context) (context.Context, error) {
	return ctx, nil
}

func (mi *metainfoServerHandler) OnReadStream(ctx context.Context) (context.Context, error) {
	// gRPC server receives meta from http2 header when reading stream
	// read all metadata and put those with kitex-metainfo kvs into ctx
	ri := rpcinfo.GetRPCInfo(ctx)
	if isGRPC(ri) {
		// Attach kitex metainfo into context
		mdata, ok := metadata.FromIncomingContext(ctx)
		if ok {
			ctx = metainfo.FromHTTPHeader(ctx, metainfo.HTTPHeader(mdata))
			ctx = metainfo.WithBackwardValuesToSend(ctx)
			ctx = metainfo.TransferForward(ctx)
			ctx = addStreamIDToContext(ctx, mdata)
		}
	}
	return ctx, nil
}

func addStreamIDToContext(ctx context.Context, md metadata.MD) context.Context {
	streamLogIDValues := md[transmeta.HTTPStreamLogID]
	if len(streamLogIDValues) == 0 {
		// the caller has not set the stream log id, skip
		return ctx
	}
	return logid.NewCtxWithStreamLogID(ctx, streamLogIDValues[0])
}

func (mi *metainfoServerHandler) WriteMeta(ctx context.Context, sendMsg remote.Message) (context.Context, error) {
	h := remote.Headers(sendMsg)
	if !h.SharedFields() {
		if kvs := metainfo.AllBackwardValuesToSend(ctx); len(kvs) > 0 {
			sendMsg.TransInfo().PutTransStrInfo(kvs)
		}
		return ctx, nil
	}
	metainfo.RangeBackwardValuesToSend(ctx, func(k, v string) bool {
		h.SetString(k, v)
		return true
	})
	return ctx, nil
}

// nonBlockingMetaHandler marks a built-in handler that only snapshots or
// merges headers and never waits on ctx.Done(), so it needs no preparation or
// ReadMeta timer.
type nonBlockingMetaHandler interface {
	NonBlockingMetaHandler() bool
}

// IsNonBlockingMetaHandler reports whether h is one of the framework's
// synchronous built-in handlers. The byted wrappers expose the marker method;
// the cloudwego originals are identified by identity.
func IsNonBlockingMetaHandler(h any) bool {
	switch h {
	case MetainfoClientHandler, ClientTTHeaderHandler, ClientHTTP2Handler:
		return true
	}
	nb, ok := h.(nonBlockingMetaHandler)
	return ok && nb.NonBlockingMetaHandler()
}
