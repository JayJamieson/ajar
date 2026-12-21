// SPDX-License-Identifier: MIT

// Package bridge carries values between Go and JavaScript as JSON, by the
// Contracts' rules, for the host and gostd packages.
package bridge

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strconv"
	"time"
)

// The Go side of the JSON bridge is encoding/json/v2 with the Contracts'
// number rules added:
//
//   - 64-bit integer kinds (int, int64, uint, uint64, uintptr), and *big.Int,
//     encode as numbers while they are safe integers in JavaScript
//     (|v| <= 2^53-1) and as decimal strings beyond that.
//   - Every integer kind and *big.Int also decodes from a decimal string,
//     which is how JavaScript sends a BigInt.
//   - time.Duration, which json/v2 has no default for, crosses as its Go
//     string form, such as "1.5s".
//
// The JavaScript side of the bridge is in js.go.

const maxSafe = 1<<53 - 1

// Types the bridge treats specially.
var (
	BigIntType   = reflect.TypeFor[*big.Int]()
	DurationType = reflect.TypeFor[time.Duration]()
	TimeType     = reflect.TypeFor[time.Time]()
)

var (
	// Deterministic sorts map keys, so the same value always crosses as the
	// same JSON (the design's deterministic runs depend on it).
	marshalOpts = json.JoinOptions(json.WithMarshalers(json.MarshalToFunc(marshalSpecial)), json.Deterministic(true))
	decodeOpts  = json.WithUnmarshalers(json.UnmarshalFromFunc(unmarshalSpecial))
)

// Marshal encodes v for JavaScript.
func Marshal(v any) ([]byte, error) { return json.Marshal(v, marshalOpts) }

// Unmarshal decodes JSON from JavaScript into v.
func Unmarshal(data []byte, v any) error { return json.Unmarshal(data, v, decodeOpts) }

// marshalSpecial receives a pointer to every value being encoded and handles
// the types the Contracts treat specially; it defers the rest to json/v2.
func marshalSpecial(enc *jsontext.Encoder, p any) error {
	v := reflect.ValueOf(p).Elem()
	if stringified(enc) {
		return errors.ErrUnsupported // a `json:",string"` field keeps its own encoding
	}
	switch {
	case v.Type() == DurationType:
		return enc.WriteToken(jsontext.String(time.Duration(v.Int()).String()))
	case v.Type() == BigIntType:
		if v.IsNil() {
			return errors.ErrUnsupported
		}
		b := v.Interface().(*big.Int)
		if b.IsInt64() && safe(b.Int64()) {
			return enc.WriteToken(jsontext.Int(b.Int64()))
		}
		return enc.WriteToken(jsontext.String(b.String()))
	case v.Kind() == reflect.Int64 || v.Kind() == reflect.Int:
		if n := v.Int(); !safe(n) {
			return enc.WriteToken(jsontext.String(strconv.FormatInt(n, 10)))
		}
	case v.Kind() == reflect.Uint64 || v.Kind() == reflect.Uint || v.Kind() == reflect.Uintptr:
		if n := v.Uint(); n > maxSafe {
			return enc.WriteToken(jsontext.String(strconv.FormatUint(n, 10)))
		}
	}
	return errors.ErrUnsupported
}

func safe(n int64) bool { return n >= -maxSafe && n <= maxSafe }

func stringified(enc *jsontext.Encoder) bool {
	on, _ := json.GetOption(enc.Options(), json.StringifyNumbers)
	return on
}

// unmarshalSpecial receives a pointer to every value being decoded. It accepts
// decimal strings for integers and *big.Int, and Go duration strings.
func unmarshalSpecial(dec *jsontext.Decoder, p any) error {
	v := reflect.ValueOf(p).Elem()
	if dec.PeekKind() != '"' {
		return errors.ErrUnsupported
	}
	if on, _ := json.GetOption(dec.Options(), json.StringifyNumbers); on {
		return errors.ErrUnsupported
	}
	t := v.Type()
	switch {
	case t == DurationType:
		s, err := readString(dec)
		if err != nil {
			return err
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return valueError(fmt.Sprintf("invalid duration %q", s))
		}
		v.SetInt(int64(d))
		return nil
	case t == BigIntType:
		s, err := readString(dec)
		if err != nil {
			return err
		}
		b, ok := new(big.Int).SetString(s, 10)
		if !ok {
			return valueError(fmt.Sprintf("invalid integer %q", s))
		}
		v.Set(reflect.ValueOf(b))
		return nil
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		s, err := readString(dec)
		if err != nil {
			return err
		}
		n, err := strconv.ParseInt(s, 10, t.Bits())
		if err != nil {
			return valueError(fmt.Sprintf("invalid %s %q", t, s))
		}
		v.SetInt(n)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		s, err := readString(dec)
		if err != nil {
			return err
		}
		n, err := strconv.ParseUint(s, 10, t.Bits())
		if err != nil {
			return valueError(fmt.Sprintf("invalid %s %q", t, s))
		}
		v.SetUint(n)
		return nil
	}
	return errors.ErrUnsupported
}

// valueError is a value the bridge's own decoding rejects.
type valueError string

func (e valueError) Error() string { return string(e) }

// ArgMessage describes an argument that did not decode, in stable words of
// the bridge's own rather than json/v2's, whose wording may change.
func ArgMessage(err error) string {
	se, ok := errors.AsType[*json.SemanticError](err)
	if !ok {
		return "invalid argument"
	}
	msg := "invalid argument"
	if se.JSONPointer != "" {
		msg += " at " + string(se.JSONPointer)
	}
	if ve, ok := errors.AsType[valueError](err); ok {
		return msg + ": " + string(ve)
	}
	if se.GoType != nil {
		msg += ": expected Go " + se.GoType.String()
		if se.JSONKind != 0 {
			msg += ", got JSON " + se.JSONKind.String()
		}
	}
	return msg
}

func readString(dec *jsontext.Decoder) (string, error) {
	tok, err := dec.ReadToken()
	if err != nil {
		return "", err
	}
	return tok.String(), nil
}

// CheckType reports whether t can cross the bridge, so that a bad binding
// fails when it is declared rather than when it is first called.
func CheckType(t reflect.Type) error { return checkTypeSeen(t, map[reflect.Type]bool{}) }

func checkTypeSeen(t reflect.Type, seen map[reflect.Type]bool) error {
	if seen[t] {
		return nil
	}
	seen[t] = true
	if t == TimeType || t == BigIntType || t == DurationType || Custom(t) != "" {
		return nil
	}
	switch t.Kind() {
	case reflect.Bool, reflect.String, reflect.Float32, reflect.Float64, reflect.Interface,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return nil
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return checkTypeSeen(t.Elem(), seen)
	case reflect.Map:
		if !mapKeyOK(t.Key()) {
			return fmt.Errorf("map key type %s cannot cross the bridge", t.Key())
		}
		return checkTypeSeen(t.Elem(), seen)
	case reflect.Struct:
		for _, f := range StructFields(t) {
			if err := checkTypeSeen(f.Type, seen); err != nil {
				return fmt.Errorf("field %s: %w", f.GoName, err)
			}
		}
		return nil
	}
	return fmt.Errorf("type %s cannot cross the bridge", t)
}

func mapKeyOK(k reflect.Type) bool {
	switch k.Kind() {
	case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return Custom(k) == "string"
}

var (
	marshalerType     = reflect.TypeFor[json.Marshaler]()
	marshalerToType   = reflect.TypeFor[json.MarshalerTo]()
	textMarshalerType = reflect.TypeFor[interface{ MarshalText() ([]byte, error) }]()
)

// Custom returns the TypeScript type of a type that encodes itself: "unknown"
// for JSON marshalers, "string" for text marshalers, or "" for neither.
func Custom(t reflect.Type) string {
	if t == TimeType || t == BigIntType {
		return ""
	}
	impl := func(i reflect.Type) bool { return t.Implements(i) || reflect.PointerTo(t).Implements(i) }
	switch {
	case impl(marshalerType), impl(marshalerToType):
		return "unknown"
	case impl(textMarshalerType):
		return "string"
	}
	return ""
}
