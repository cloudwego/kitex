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

package thrift

import (
	"fmt"
	"reflect"

	"github.com/cloudwego/frugal"
	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/protocol/thrift"

	"github.com/cloudwego/kitex/internal/utils/safemcache"
	"github.com/cloudwego/kitex/pkg/remote"
	"github.com/cloudwego/kitex/pkg/remote/codec"
	"github.com/cloudwego/kitex/pkg/remote/codec/perrors"
)

func frugalAvailable(data interface{}) bool {
	rt := reflect.TypeOf(data).Elem()
	n := rt.NumField()
	if n <= 0 {
		return true
	}
	f0 := rt.Field(0)
	if f0.Tag.Get("frugal") != "" {
		return true
	}
	// for void func, the result struct may only have one _unknownFields field
	return n == 1 && f0.Name == "_unknownFields"
}

func frugalMarshal(out bufiox.Writer, methodName string, msgType remote.MessageType,
	seqID int32, data interface{},
) error {
	return frugalMarshalWithSize(out, nil, methodName, msgType, seqID, data, -1)
}

func frugalMarshalWithSize(out bufiox.Writer, fdw codec.FastDirectWriteBuffer, methodName string, msgType remote.MessageType,
	seqID int32, data interface{}, objectLen int,
) error {
	// calculate and malloc message buffer
	msgBeginLen := thrift.Binary.MessageBeginLength(methodName)
	if objectLen < 0 {
		var ok bool
		objectLen, ok = takePreparedPayloadSize(out)
		if !ok {
			objectLen = frugal.EncodedSize(data)
		}
	}
	var (
		buf []byte
		err error
	)
	if fdw != nil {
		buf, err = fdw.Malloc(msgBeginLen + objectLen)
	} else {
		buf, err = out.Malloc(msgBeginLen + objectLen)
	}
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Malloc failed: %s", err.Error()))
	}
	offset := thrift.Binary.WriteMessageBegin(buf, methodName, thrift.TMessageType(msgType), seqID)
	if fdw != nil {
		mallocLen := fdw.WrittenLen()
		_, err = frugal.EncodeObject(buf[offset:], fdw, data)
		if err != nil {
			return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Encode failed: %s", err.Error()))
		}
		return fdw.MallocAck(mallocLen)
	}
	mallocLen := out.WrittenLen()

	// encode message
	nw, _ := out.(remote.NocopyWrite)
	_, err = frugal.EncodeObject(buf[offset:], nw, data)
	if err != nil {
		return perrors.NewProtocolErrorWithMsg(fmt.Sprintf("thrift marshal, Encode failed: %s", err.Error()))
	}
	if nw != nil {
		return nw.MallocAck(mallocLen)
	}
	return nil
}

func frugalUnmarshal(trans bufiox.Reader, data interface{}, dataLen int, checkSize bool) error {
	if dataLen > 0 {
		buf, err := trans.Next(dataLen)
		if err != nil {
			return remote.NewTransError(remote.ProtocolError, err)
		}
		n, err := frugal.DecodeObject(buf, data)
		if err != nil {
			return remote.NewTransError(remote.ProtocolError, err)
		}
		if checkSize {
			return checkThriftSize(n, dataLen)
		}
		return nil
	}
	buf, err := skipThriftStruct(trans)
	if err != nil {
		return err
	}
	if _, err = frugal.DecodeObject(buf, data); err != nil {
		return remote.NewTransError(remote.ProtocolError, err).AppendMessage("caught in Frugal using SkipDecoder Buffer")
	}

	return nil
}

// NOTE: only used by `marshalThriftData`
func frugalMarshalData(data interface{}) (buf []byte, err error) {
	objectLen := frugal.EncodedSize(data)
	buf = safemcache.Malloc(objectLen) // see comment of MarshalThriftData
	_, err = frugal.EncodeObject(buf, nil, data)
	return buf, err
}
