/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package wire frames and decodes the messages between the per-host agent
// and its host helpers: one SOCK_SEQPACKET message per request or response,
// one byte of protocol version followed by the encoded message, file
// descriptors by SCM_RIGHTS only.
//
// Decoding is strict, because a helper is designed against a compromised
// agent: a message over its size bound, an unknown field at any depth (in
// every nested message and every list element, not only at the top level),
// an enum value the schema does not define, an unset oneof (other than a
// response's result), an over-long string, bytes field or list is refused.
package wire

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Protocol bounds.
const (
	// ProtocolVersion is the version byte of every message and the
	// protocol version a helper reports at IDENTIFY.
	ProtocolVersion byte = 1
	// MaxRequest is the largest request message, version byte included.
	MaxRequest = 4 << 10
	// MaxResponse is the largest response message, version byte included.
	MaxResponse = 16 << 10
	// MaxString is the longest string field.
	MaxString = 256
	// MaxRel is the longest Target.rel.
	MaxRel = 512
	// MaxBytes is the longest bytes field.
	MaxBytes = 64
	// MaxRequestList is the longest list in a request.
	MaxRequestList = 16
	// MaxResponseList is the longest list in a response.
	MaxResponseList = 256
	// IDLen is the length of a request id, an op id and a reservation id.
	IDLen = 16
	// MaxReason is the longest Response.reason.
	MaxReason = 64
)

// relField is the one string field allowed MaxRel bytes.
const relField = "rel"

// resultOneof is the one oneof that may be unset: a refusal has no result.
const resultOneof protoreflect.FullName = "virtrigaud.hostsup.v1.Response.result"

// Decoding errors.
var (
	// ErrVersion: the version byte is not ProtocolVersion.
	ErrVersion = errors.New("unsupported protocol version")
	// ErrSize: the message is empty or over its bound.
	ErrSize = errors.New("message size out of bounds")
	// ErrUnknownField: a field the schema does not define.
	ErrUnknownField = errors.New("unknown field")
	// ErrUnknownEnum: an enum value the schema does not define.
	ErrUnknownEnum = errors.New("undefined enum value")
	// ErrUnsetOneof: a oneof that must be set is not.
	ErrUnsetOneof = errors.New("unset oneof")
	// ErrTooLong: a string, bytes field or list over its bound.
	ErrTooLong = errors.New("field too long")
	// ErrEnvelope: a request id or op id of the wrong length.
	ErrEnvelope = errors.New("malformed request envelope")
)

// limits are the bounds a walk applies.
type limits struct {
	list int
}

// EncodeRequest returns the wire form of a request.
func EncodeRequest(r *hostsuppb.Request) ([]byte, error) {
	return encode(r, MaxRequest)
}

// EncodeResponse returns the wire form of a response.
func EncodeResponse(r *hostsuppb.Response) ([]byte, error) {
	return encode(r, MaxResponse)
}

// encode prepends the version byte to the deterministic encoding of m and
// refuses a result over max.
func encode(m proto.Message, max int) ([]byte, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", m.ProtoReflect().Descriptor().Name(), err)
	}
	if len(b)+1 > max {
		return nil, fmt.Errorf("encode %s: %d bytes: %w", m.ProtoReflect().Descriptor().Name(), len(b)+1, ErrSize)
	}
	return append([]byte{ProtocolVersion}, b...), nil
}

// DecodeRequest decodes and strictly checks a request, including its
// envelope (CheckEnvelope).
func DecodeRequest(b []byte) (*hostsuppb.Request, error) {
	r := &hostsuppb.Request{}
	if err := Decode(b, r); err != nil {
		return nil, err
	}
	if err := CheckEnvelope(r); err != nil {
		return nil, err
	}
	return r, nil
}

// DecodeResponse decodes and strictly checks a response.
func DecodeResponse(b []byte) (*hostsuppb.Response, error) {
	r := &hostsuppb.Response{}
	if err := Decode(b, r); err != nil {
		return nil, err
	}
	if len(r.GetReason()) > MaxReason {
		return nil, fmt.Errorf("decode response: reason: %w", ErrTooLong)
	}
	return r, nil
}

// Decode checks the version byte and the size bound of b, decodes the rest
// into m (a Request or a Response) keeping unknown fields, and then walks
// every message of the result and refuses what the package documentation
// lists.
func Decode(b []byte, m proto.Message) error {
	var max int
	var lim limits
	switch m.(type) {
	case *hostsuppb.Request:
		max, lim = MaxRequest, limits{list: MaxRequestList}
	case *hostsuppb.Response:
		max, lim = MaxResponse, limits{list: MaxResponseList}
	default:
		return fmt.Errorf("decode: %T is not a protocol message", m)
	}
	name := m.ProtoReflect().Descriptor().Name()
	if len(b) < 1 || len(b) > max {
		return fmt.Errorf("decode %s: %d bytes: %w", name, len(b), ErrSize)
	}
	if b[0] != ProtocolVersion {
		return fmt.Errorf("decode %s: version %d: %w", name, b[0], ErrVersion)
	}
	if err := (proto.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(b[1:], m); err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	if err := walk(m.ProtoReflect(), lim, 0); err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	return nil
}

// walk checks one message and everything in it.
func walk(m protoreflect.Message, lim limits, depth int) error {
	d := m.Descriptor()
	// The checks of a nested message are what a top-level-only check
	// would miss.
	if depth > 0 && guard.Off(guard.HelperStrictDecodeRecursive) {
		return nil
	}
	if len(m.GetUnknown()) > 0 {
		return fmt.Errorf("%s: %w", d.FullName(), ErrUnknownField)
	}
	oneofs := d.Oneofs()
	for i := 0; i < oneofs.Len(); i++ {
		od := oneofs.Get(i)
		if od.IsSynthetic() || od.FullName() == resultOneof {
			continue
		}
		if m.WhichOneof(od) == nil {
			return fmt.Errorf("%s: %w", od.FullName(), ErrUnsetOneof)
		}
	}
	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			mp := v.Map()
			if mp.Len() > lim.list {
				err = fmt.Errorf("%s: %d entries: %w", fd.FullName(), mp.Len(), ErrTooLong)
				return false
			}
			mp.Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				if err = value(fd.MapKey(), k.Value(), lim, depth); err != nil {
					return false
				}
				err = value(fd.MapValue(), mv, lim, depth)
				return err == nil
			})
		case fd.IsList():
			l := v.List()
			if l.Len() > lim.list {
				err = fmt.Errorf("%s: %d entries: %w", fd.FullName(), l.Len(), ErrTooLong)
				return false
			}
			for i := 0; i < l.Len() && err == nil; i++ {
				err = value(fd, l.Get(i), lim, depth)
			}
		default:
			err = value(fd, v, lim, depth)
		}
		return err == nil
	})
	return err
}

// value checks one value of a field.
func value(fd protoreflect.FieldDescriptor, v protoreflect.Value, lim limits, depth int) error {
	switch fd.Kind() {
	case protoreflect.StringKind:
		max := MaxString
		if fd.Name() == relField {
			max = MaxRel
		}
		if len(v.String()) > max {
			return fmt.Errorf("%s: %w", fd.FullName(), ErrTooLong)
		}
	case protoreflect.BytesKind:
		if len(v.Bytes()) > MaxBytes {
			return fmt.Errorf("%s: %w", fd.FullName(), ErrTooLong)
		}
	case protoreflect.EnumKind:
		if fd.Enum().Values().ByNumber(v.Enum()) == nil {
			return fmt.Errorf("%s: %d: %w", fd.FullName(), v.Enum(), ErrUnknownEnum)
		}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return walk(v.Message(), lim, depth+1)
	}
	return nil
}

// CheckEnvelope checks a request's ids: request_id exactly IDLen bytes,
// op_id empty or IDLen bytes.
func CheckEnvelope(r *hostsuppb.Request) error {
	if len(r.GetRequestId()) != IDLen {
		return fmt.Errorf("request_id of %d bytes: %w", len(r.GetRequestId()), ErrEnvelope)
	}
	if n := len(r.GetOpId()); n != 0 && n != IDLen {
		return fmt.Errorf("op_id of %d bytes: %w", n, ErrEnvelope)
	}
	return nil
}
