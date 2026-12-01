// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package defaultagent

// The codec converts the AgentService messages to and from the JSON of the
// Gemini Interactions API. The two differ only in shape:
//   - A oneof named type is a "type" key holding the set field's name. The
//     fields of a set message sit next to it, so {"user_input":{"content":[]}}
//     is {"type":"user_input","content":[]}; a set scalar keeps its key, so
//     {"text":"hi"} is {"type":"text","text":"hi"}.
//   - Enums are their value name without the prefix of the UNSPECIFIED value,
//     lowercased: MEDIA_RESOLUTION_ULTRA_HIGH is "ultra_high".
//   - Keys are the proto field names, bytes are base64, and google.protobuf
//     types use their protojson form.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const typeKey = "type"

// errUnknownType reports a "type" the message has no field for, for example
// a step type AX does not serve. Lists skip such elements.
var errUnknownType = errors.New("unknown type")

// encode converts m to its Interactions JSON object.
func encode(m proto.Message) (map[string]any, error) {
	return encodeMessage(m.ProtoReflect())
}

// decode sets m from its Interactions JSON object.
func decode(obj map[string]any, m proto.Message) error {
	return decodeMessage(obj, m.ProtoReflect())
}

func isTypeOneof(fd protoreflect.FieldDescriptor) bool {
	od := fd.ContainingOneof()
	return od != nil && od.Name() == typeKey
}

// isFlattened reports whether fd is a message of a type oneof, whose fields
// sit next to the "type" key.
func isFlattened(fd protoreflect.FieldDescriptor) bool {
	return isTypeOneof(fd) && fd.Message() != nil
}

func isWellKnown(md protoreflect.MessageDescriptor) bool {
	return md.ParentFile().Package() == "google.protobuf"
}

func encodeMessage(m protoreflect.Message) (map[string]any, error) {
	out := map[string]any{}
	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if isTypeOneof(fd) {
			out[typeKey] = string(fd.Name())
		}
		if isFlattened(fd) {
			var inner map[string]any
			if inner, err = encodeMessage(v.Message()); err != nil {
				return false
			}
			maps.Copy(out, inner)
			return true
		}
		var ev any
		if ev, err = encodeField(fd, v); err != nil {
			return false
		}
		out[string(fd.Name())] = ev
		return true
	})
	return out, err
}

func encodeField(fd protoreflect.FieldDescriptor, v protoreflect.Value) (any, error) {
	switch {
	case fd.IsMap():
		return nil, fmt.Errorf("%s: map fields are not supported", fd.FullName())
	case fd.IsList():
		l := v.List()
		out := make([]any, 0, l.Len())
		for i := range l.Len() {
			ev, err := encodeSingular(fd, l.Get(i))
			if err != nil {
				return nil, err
			}
			out = append(out, ev)
		}
		return out, nil
	}
	return encodeSingular(fd, v)
}

func encodeSingular(fd protoreflect.FieldDescriptor, v protoreflect.Value) (any, error) {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if isWellKnown(fd.Message()) {
			b, err := protojson.Marshal(v.Message().Interface())
			if err != nil {
				return nil, err
			}
			var out any
			return out, json.Unmarshal(b, &out)
		}
		return encodeMessage(v.Message())
	case protoreflect.EnumKind:
		return enumString(fd.Enum(), v.Enum()), nil
	case protoreflect.BytesKind:
		return base64.StdEncoding.EncodeToString(v.Bytes()), nil
	case protoreflect.FloatKind:
		// Format at float32 precision so that 0.7 is not 0.699999988079071.
		return json.Number(strconv.FormatFloat(v.Float(), 'g', -1, 32)), nil
	}
	return v.Interface(), nil
}

func enumPrefix(ed protoreflect.EnumDescriptor) string {
	if zero := ed.Values().ByNumber(0); zero != nil {
		return strings.TrimSuffix(string(zero.Name()), "UNSPECIFIED")
	}
	return ""
}

func enumString(ed protoreflect.EnumDescriptor, n protoreflect.EnumNumber) string {
	vd := ed.Values().ByNumber(n)
	if vd == nil {
		return strconv.Itoa(int(n))
	}
	return strings.ToLower(strings.TrimPrefix(string(vd.Name()), enumPrefix(ed)))
}

// enumNumber returns the value of ed named s, or 0 if it has none.
func enumNumber(ed protoreflect.EnumDescriptor, s string) protoreflect.EnumNumber {
	if vd := ed.Values().ByName(protoreflect.Name(enumPrefix(ed) + strings.ToUpper(s))); vd != nil {
		return vd.Number()
	}
	return 0
}

func decodeMessage(obj map[string]any, m protoreflect.Message) error {
	fields := m.Descriptor().Fields()
	var inner protoreflect.Message
	if t, ok := obj[typeKey].(string); ok {
		if od := m.Descriptor().Oneofs().ByName(typeKey); od != nil {
			fd := od.Fields().ByName(protoreflect.Name(t))
			if fd == nil {
				return fmt.Errorf("%w %q for %s", errUnknownType, t, m.Descriptor().FullName())
			}
			if fd.Message() != nil {
				inner = m.Mutable(fd).Message()
			}
		}
	}
	for k, v := range obj {
		if k == typeKey || v == nil {
			continue
		}
		target := m
		fd := fields.ByName(protoreflect.Name(k))
		if fd != nil && isFlattened(fd) {
			fd = nil
		}
		if fd == nil && inner != nil {
			target, fd = inner, inner.Descriptor().Fields().ByName(protoreflect.Name(k))
		}
		if fd == nil {
			continue // a field AX does not support
		}
		if err := decodeField(v, target, fd); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

func decodeField(v any, m protoreflect.Message, fd protoreflect.FieldDescriptor) error {
	switch {
	case fd.IsMap():
		return fmt.Errorf("%s: map fields are not supported", fd.FullName())
	case fd.IsList():
		elems, ok := v.([]any)
		if !ok {
			return fmt.Errorf("want a list, got %T", v)
		}
		l := m.Mutable(fd).List()
		for _, e := range elems {
			ev, err := decodeSingular(e, fd, l.NewElement)
			if errors.Is(err, errUnknownType) {
				continue
			}
			if err != nil {
				return err
			}
			l.Append(ev)
		}
		return nil
	}
	ev, err := decodeSingular(v, fd, func() protoreflect.Value { return m.NewField(fd) })
	if errors.Is(err, errUnknownType) {
		return nil
	}
	if err != nil {
		return err
	}
	m.Set(fd, ev)
	return nil
}

func decodeSingular(v any, fd protoreflect.FieldDescriptor, newMessage func() protoreflect.Value) (protoreflect.Value, error) {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		mv := newMessage()
		if isWellKnown(fd.Message()) {
			b, err := json.Marshal(v)
			if err != nil {
				return protoreflect.Value{}, err
			}
			return mv, protojson.Unmarshal(b, mv.Message().Interface())
		}
		obj, ok := v.(map[string]any)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("want an object, got %T", v)
		}
		return mv, decodeMessage(obj, mv.Message())
	case protoreflect.StringKind:
		s, ok := v.(string)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("want a string, got %T", v)
		}
		return protoreflect.ValueOfString(s), nil
	case protoreflect.BytesKind:
		s, ok := v.(string)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("want a base64 string, got %T", v)
		}
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfBytes(b), nil
	case protoreflect.EnumKind:
		s, ok := v.(string)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("want a string, got %T", v)
		}
		return protoreflect.ValueOfEnum(enumNumber(fd.Enum(), s)), nil
	case protoreflect.BoolKind:
		b, ok := v.(bool)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("want a bool, got %T", v)
		}
		return protoreflect.ValueOfBool(b), nil
	}
	f, ok := v.(float64)
	if !ok {
		return protoreflect.Value{}, fmt.Errorf("want a number, got %T", v)
	}
	switch fd.Kind() {
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(float32(f)), nil
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(f), nil
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(int32(f)), nil
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(int64(f)), nil
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(uint32(f)), nil
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(uint64(f)), nil
	}
	return protoreflect.Value{}, fmt.Errorf("unsupported kind %s", fd.Kind())
}
