// SPDX-License-Identifier: MIT

package gostd

import (
	"context"
	"errors"
	"fmt"

	"github.com/JayJamieson/ajar/internal/bridge"
	"github.com/hajimehoshi/ekuma"
)

// jsError reaches JavaScript as an error of class name with message msg. It
// also carries a JavaScript error thrown by a Once function to other callers.
type jsError struct{ name, msg string }

func (e *jsError) Error() string { return e.name + ": " + e.msg }

func typeError(format string, args ...any) error {
	return &jsError{"TypeError", fmt.Sprintf(format, args...)}
}

func rangeError(format string, args ...any) error {
	return &jsError{"RangeError", fmt.Sprintf(format, args...)}
}

// limitError is a sandbox over one of its Limits. JavaScript sees a
// HostError with its Code.
type limitError struct {
	what string // "handles", "elements" or "bytes"
	max  int64
}

func (e *limitError) Error() string {
	return fmt.Sprintf("gostd: over %d %s in this sandbox", e.max, e.what)
}

func (e *limitError) Code() string {
	switch e.what {
	case "handles":
		return "ERR_LIMIT_GO_HANDLES"
	case "elements":
		return "ERR_LIMIT_GO_ELEMENTS"
	}
	return "ERR_LIMIT_GO_BYTES"
}

// describe gives the JavaScript class, message and HostError code for err.
// A Go error without a Code() is a HostError with a generic message, as for
// host functions, so internal details stay in Go.
func describe(err error) (name, msg, code string) {
	switch {
	case errors.Is(err, errContextDone):
		return "GoContextDone", "the operation's context was cancelled", ""
	case errors.Is(err, errFreed), errors.Is(err, errEnded):
		return "GoCancelled", err.Error(), ""
	case errors.Is(err, ErrChanClosed):
		return "TypeError", "send on closed channel", ""
	case errors.Is(err, errTooLarge):
		return "RangeError", err.Error(), ""
	}
	if je, ok := errors.AsType[*jsError](err); ok {
		return je.name, je.msg, ""
	}
	if c, ok := errors.AsType[interface {
		error
		Code() string
	}](err); ok && c.Code() != "" {
		return "HostError", err.Error(), c.Code()
	}
	return "HostError", "host function failed", "ERR_HOST"
}

// Envelopes are the JSON strings that asynchronous natives settle with. The
// shim's settle unpacks them and throws for "e".
const envEmpty = "{}"

func envValue(json string) string { return `{"v":` + json + "}" }

func envError(err error) string {
	name, msg, code := describe(err)
	type jsErr struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Code    string `json:"code,omitempty"`
	}
	data, mErr := bridge.Marshal(struct {
		E jsErr `json:"e"`
	}{jsErr{name, msg, code}})
	if mErr != nil {
		return `{"e":{"name":"HostError","message":"host function failed","code":"ERR_HOST"}}`
	}
	return string(data)
}

// recvJSON is the JSON of { value, ok } for a receive.
func recvJSON(value string, ok bool) string {
	if !ok {
		return `{"ok":false}`
	}
	return `{"value":` + value + `,"ok":true}`
}

// native is the Go side of one shim call.
type native func(ctx context.Context, args []ekuma.Value) (any, error)

// wrap adapts a native to ekuma.Func, throwing its error into JavaScript as
// the class describe picks.
func (st *state) wrap(f native) ekuma.Func {
	return func(ctx context.Context, _ ekuma.Value, args []ekuma.Value) (v any, err error) {
		defer func() {
			// A value of the wrong type, which a script can cause by replacing
			// built-ins the shim uses, is a TypeError, not a poisoned sandbox.
			if p := recover(); p != nil {
				ve, ok := p.(*ekuma.ValueError)
				if !ok {
					panic(p)
				}
				v, err = nil, st.throw(ctx, typeError("gostd: an argument has the wrong type: %v", ve))
			}
		}()
		v, err = f(ctx, args)
		if err == nil {
			return v, nil
		}
		return nil, st.throw(ctx, err)
	}
}

// throw turns err into the JavaScript error describe picks.
func (st *state) throw(ctx context.Context, err error) error {
	if _, ok := errors.AsType[*ekuma.ScriptError](err); ok {
		return err
	}
	name, msg, code := describe(err)
	e, ferr := st.fail.Invoke(ctx, name, msg, code)
	if ferr != nil {
		return ferr
	}
	return &ekuma.ScriptError{Value: e}
}

// arg returns args[i], or undefined if the shim passed fewer.
func arg(args []ekuma.Value, i int) ekuma.Value {
	if i < len(args) {
		return args[i]
	}
	return ekuma.Undefined()
}
