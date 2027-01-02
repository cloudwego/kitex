/*
 * Copyright 2023 CloudWeGo Authors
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

package thrift

import (
	"context"
	"fmt"

	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/pkg/klog"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec/perrors"
)

const marshalThriftBufferSize = 1024

var defaultCodec = NewThriftCodec().(*thriftCodec)

// MarshalThriftData only encodes the data (without the prepending methodName, msgType, seqId)
// NOTE:
// it's used by grpc only,
// coz kitex grpc doesn't implements remote.Message and remote.ByteBuffer for rpc.
//
// for `FastWrite` or `FrugalWrite`,
// the buf is created by `github.com/bytedance/gopkg/lang/mcache`, `Free` it at your own risk.
//
// for internals, actually,
// coz it's hard to control the lifecycle of a returned buf, we use a safe version of `mcache` which is
// compatible with `mcache` to make sure `Free` would not have any side effects.
// see `github.com/cloudwego/kitex/internal/utils/safemcache` for details.
func MarshalThriftData(ctx context.Context, codec remote.PayloadCodec, data interface{}) ([]byte, error) {
	c, ok := codec.(*thriftCodec)
	if !ok {
		c = defaultCodec
	}
	return c.marshalThriftData(ctx, data)
}

// NOTE: only used by `MarshalThriftData`
func (c thriftCodec) marshalThriftData(ctx context.Context, data interface{}) ([]byte, error) {
	typecodec := getTypeCodec(data)
	if c.IsSet(FrugalWrite) && typecodec.Frugal {
		return frugalMarshalData(data)
	}
	if c.IsSet(FastWrite) && typecodec.FastCodec {
		return fastMarshalData(data)
	}
	if typecodec.Apache {
		return apacheMarshalData(data)
	}
	// try fallback to fastcodec or frugal even though CodecType=Basic
	if typecodec.FastCodec {
		return fastMarshalData(data)
	}
	if typecodec.Frugal {
		return frugalMarshalData(data)
	}
	return nil, errEncodeMismatchMsgType
}

func checkThriftSize(consumed, expected int) error {
	if consumed != expected {
		return remote.NewTransErrorWithMsg(remote.ProtocolError, fmt.Sprintf("Thrift body consumed %d of %d bytes", consumed, expected))
	}
	return nil
}

func unmarshalThriftException(in bufiox.Reader) error {
	d := thrift.NewSkipDecoder(in)
	defer d.Release()
	b, err := d.Next(thrift.STRUCT)
	if err != nil {
		return err
	}
	ex := thrift.NewApplicationException(thrift.UNKNOWN_APPLICATION_EXCEPTION, "")
	if _, err := ex.FastRead(b); err != nil {
		return perrors.NewProtocolErrorWithErrMsg(err, fmt.Sprintf("thrift unmarshal Exception failed: %s", err.Error()))
	}
	return remote.NewTransError(ex.TypeId(), ex)
}

func unmarshalThriftExceptionBounded(in bufiox.Reader, dataLen int) error {
	var b []byte
	var err error
	if dataLen > 0 {
		// Bound the exception to this response, even if the body lacks STOP.
		b, err = in.Next(dataLen)
	} else {
		b, err = skipThriftStruct(in)
	}
	if err != nil {
		return remote.NewTransError(remote.ProtocolError, err)
	}
	ex := thrift.NewApplicationException(thrift.UNKNOWN_APPLICATION_EXCEPTION, "")
	n, err := ex.FastRead(b)
	if err != nil {
		return remote.NewTransError(remote.ProtocolError, err)
	}
	if err = checkThriftSize(n, len(b)); err != nil {
		return err
	}
	return remote.NewTransError(ex.TypeId(), ex)
}

// UnmarshalThriftData only decodes the data (after methodName, msgType and seqId)
// It will decode from the given buffer.
// NOTE: `method` is required for generic calls
func UnmarshalThriftData(ctx context.Context, codec remote.PayloadCodec, method string, buf []byte, data interface{}) error {
	c, ok := codec.(*thriftCodec)
	if !ok {
		c = defaultCodec
	}
	trans := bufiox.NewBytesReader(buf)
	defer trans.Release(nil)
	return c.unmarshalThriftData(ctx, trans, data, len(buf))
}

// unmarshalThriftData only decodes the data (after methodName, msgType and seqId)
// method is only used for generic calls
func (c thriftCodec) unmarshalThriftData(ctx context.Context, trans bufiox.Reader, data interface{}, dataLen int) error {
	return c.decodeThriftData(ctx, trans, data, dataLen, false)
}

func (c thriftCodec) decodeThriftData(ctx context.Context, trans bufiox.Reader, data interface{}, dataLen int, checkSize bool) error {
	dataLenOK := c.IsDataLenDeterministic(dataLen)
	typecodec := getTypeCodec(data)
	if dataLenOK && c.IsSet(FrugalRead) && typecodec.Frugal {
		return frugalUnmarshal(trans, data, dataLen, checkSize)
	}
	if dataLenOK && c.IsSet(FastRead) && typecodec.FastCodec {
		return fastUnmarshal(trans, data, dataLen, checkSize)
	}
	if typecodec.Apache {
		if checkSize {
			if dataLen <= 0 {
				return remote.NewTransErrorWithMsg(remote.ProtocolError, "missing Thrift body")
			}
			buf, err := trans.Next(dataLen)
			if err != nil {
				return remote.NewTransError(remote.ProtocolError, err)
			}
			br := bufiox.NewBytesReader(buf)
			if err := apacheUnmarshal(br, data); err != nil {
				return err
			}
			return checkThriftSize(br.ReadLen(), dataLen)
		}
		return apacheUnmarshal(trans, data)
	}
	// try fallback to fastcodec or frugal even though CodecType=Basic or EnableSkipDecoder not set
	if typecodec.FastCodec {
		return fastUnmarshal(trans, data, dataLen, checkSize)
	}
	if typecodec.Frugal {
		return frugalUnmarshal(trans, data, dataLen, checkSize)
	}
	klog.CtxErrorf(ctx, "KITEX: decode failed, msg type not match with thriftCodec, data type: %T", data)
	return errDecodeMismatchMsgType
}
