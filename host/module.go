// SPDX-License-Identifier: MIT

// Package host turns typed Go functions into importable JavaScript modules.
//
// A Module is a sandbox.Installer that defines a synthetic module. Arguments
// and results cross as JSON, so Go signatures use ordinary types, and DTS
// generates TypeScript declarations from the same types:
//
//	geo := host.NewModule("app:geo").
//		Func("distance", host.Fn(func(ctx context.Context, a DistanceArgs) (float64, error) {
//			return haversine(a.A, a.B), nil
//		}))
//	sb, _ := sandbox.New(sandbox.Config{Globals: []sandbox.Installer{platform.Core(), geo}})
//
// Each function returns a Promise in JavaScript. The Go function runs on its
// own goroutine with the context of the JavaScript call that made it, which
// carries that call's deadline and values and ends when the call ends. A Go
// error rejects the promise with a HostError (exported by the library module
// "ajar:host"). If the error, or one it wraps, has a Code() string method
// (found with errors.As), the HostError has that code and the error's full
// text as its message. Otherwise its code is "ERR_HOST" and its message is
// "host function failed", so internal details stay in Go. A panic poisons the
// sandbox.
package host

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/JayJamieson/ajar/internal/bridge"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// Binding is a Go function prepared for a module by Fn.
type Binding struct {
	in, out reflect.Type
	call    func(ctx context.Context, arg []byte) ([]byte, error)
}

// Fn prepares f to be called from JavaScript with one argument decoded into
// A, resolving with R encoded as JSON. A struct{} A means the function takes
// no argument; a struct{} R means it resolves to undefined. Fn panics if A or
// R cannot cross the bridge, such as a channel or function type.
func Fn[A, R any](f func(ctx context.Context, a A) (R, error)) Binding {
	in, out := reflect.TypeFor[A](), reflect.TypeFor[R]()
	if err := bridge.CheckType(in); err != nil {
		panic(fmt.Sprintf("host.Fn: argument type %s: %v", in, err))
	}
	if err := bridge.CheckType(out); err != nil {
		panic(fmt.Sprintf("host.Fn: result type %s: %v", out, err))
	}
	return Binding{in: in, out: out, call: func(ctx context.Context, arg []byte) ([]byte, error) {
		var a A
		if err := bridge.Unmarshal(arg, &a); err != nil {
			return nil, &argError{err}
		}
		r, err := f(ctx, a)
		if err != nil {
			return nil, err
		}
		if out == emptyStruct {
			return nil, nil
		}
		return bridge.Marshal(r)
	}}
}

var emptyStruct = reflect.TypeFor[struct{}]()

// argError is an argument that does not decode into the Go type. It rejects
// with a TypeError rather than a HostError.
type argError struct{ err error }

func (e *argError) Error() string { return e.err.Error() }

// Module is a host module under construction. Build it, then install it in
// any number of sandboxes; it must not change once installed.
type Module struct {
	name    string
	members []member
	names   map[string]bool
}

type member struct {
	name    string
	binding *Binding // a function
	value   []byte   // a constant's JSON
	typ     reflect.Type
}

// NewModule starts a module importable as name, such as "app:geo". Library
// modules use the "ajar:" prefix; consumer modules conventionally use "app:".
func NewModule(name string) *Module { return &Module{name: name, names: map[string]bool{}} }

// Name returns the module's import specifier.
func (m *Module) Name() string { return m.name }

// Func adds an exported function. It panics if name is not a JavaScript
// identifier or is already used in the module.
func (m *Module) Func(name string, b Binding) *Module {
	m.add(name)
	m.members = append(m.members, member{name: name, binding: &b})
	return m
}

// Const adds an exported constant, encoded once as JSON. It panics if name is
// not a JavaScript identifier or is already used, or if v cannot cross the
// bridge.
func (m *Module) Const(name string, v any) *Module {
	m.add(name)
	t := reflect.TypeOf(v)
	if t != nil {
		if err := bridge.CheckType(t); err != nil {
			panic(fmt.Sprintf("host: const %s: %v", name, err))
		}
	}
	data, err := bridge.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("host: const %s: %v", name, err))
	}
	m.members = append(m.members, member{name: name, value: data, typ: t})
	return m
}

func (m *Module) add(name string) {
	if !bridge.IsIdentifier(name) {
		panic(fmt.Sprintf("host: export name %q is not a JavaScript identifier", name))
	}
	if m.names[name] {
		panic(fmt.Sprintf("host: export %q is defined twice in %s", name, m.name))
	}
	m.names[name] = true
}

// LibName is the library module that exports HostError.
const LibName = bridge.LibName

// Install defines the module in the sandbox, and "ajar:host" with it if this
// is the sandbox's first host module.
func (m *Module) Install(h sandbox.Host) error {
	ctx := context.Background()
	vm := h.VM()
	hostError, err := bridge.InstallLib(ctx, h)
	if err != nil {
		return err
	}
	encode, err := bridge.Encoder(ctx, vm)
	if err != nil {
		return err
	}
	helpers, err := fnShim.Eval(ctx, vm, hostError, encode, vm.FuncOf("received", received))
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	exports := make(map[string]ekuma.Value, len(m.members))
	for _, mem := range m.members {
		if mem.binding == nil {
			v, err := helpers.Call(ctx, "parse", string(mem.value))
			if err != nil {
				return fmt.Errorf("host: %s.%s: %w", m.name, mem.name, err)
			}
			exports[mem.name] = v
			continue
		}
		call := vm.FuncOf(mem.name, goCall(h, m.name+"."+mem.name, mem.binding))
		fn, err := helpers.Call(ctx, "make", mem.name, call)
		if err != nil {
			return fmt.Errorf("host: %s.%s: %w", m.name, mem.name, err)
		}
		exports[mem.name] = fn
	}
	return h.DefineModule(m.name, vm.NewSyntheticModule(m.name, exports))
}

// goCall is the Go side of one exported function. It receives the argument's
// JSON, charges the call's budget, reports the call as a Host.Effect named
// "module.function" with the argument's JSON, and returns a promise of the
// result envelope that the function's JavaScript wrapper passes to received
// and unpacks.
func goCall(h sandbox.Host, name string, b *Binding) ekuma.Func {
	return func(ctx context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		arg := args[0].String()
		budget := limits.FromContext(ctx)
		if err := budget.HostCall(); err != nil {
			return envelope(nil, err), nil
		}
		if err := budget.Bridge(len(arg)); err != nil {
			return envelope(nil, err), nil
		}
		h.Effect(name, arg)
		return h.Go(func(context.Context) (any, error) {
			// ctx is the JavaScript call's context: its deadline and values
			// apply, and it ends with the call, Close or poisoning.
			out, err := b.call(ctx, []byte(arg))
			return envelope(out, err), nil
		}), nil
	}
}

// received charges a result's bytes to the budget of the request running as
// the result reaches JavaScript, and replaces the result with the limit's
// error if they are over. It runs on the owner goroutine, in the order
// results settle, which a journal records, so a replay charges the same.
func received(ctx context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
	if env := args[0].String(); strings.HasPrefix(env, resultPrefix) {
		if err := limits.FromContext(ctx).Bridge(len(env) - len(resultPrefix) - len("}")); err != nil {
			return envelope(nil, err), nil
		}
	}
	return args[0], nil
}

// resultPrefix starts an envelope that carries a result.
const resultPrefix = `{"v":`

// genericHostMessage replaces the text of a Go error that has no Code.
const genericHostMessage = "host function failed"

// codedError is a Go error that names its HostError code.
type codedError interface {
	error
	Code() string
}

// envelope is the JSON a host call resolves with: {"v": result}, {} for no
// result, or {"e": {name, message, code}} for an error.
func envelope(out []byte, err error) string {
	if err == nil {
		if out == nil {
			return "{}"
		}
		return resultPrefix + string(out) + "}"
	}
	type jsError struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Code    string `json:"code,omitempty"`
	}
	// Only an error that names its code is meant for JavaScript; any other
	// error's text may carry internal details such as paths, so it stays in Go.
	e := jsError{Name: "HostError", Message: genericHostMessage, Code: "ERR_HOST"}
	if ae, ok := errors.AsType[*argError](err); ok {
		e = jsError{Name: "TypeError", Message: bridge.ArgMessage(ae.err)}
	} else if c, ok := errors.AsType[codedError](err); ok && c.Code() != "" {
		e.Message, e.Code = err.Error(), c.Code()
	}
	data, mErr := bridge.Marshal(struct {
		E jsError `json:"e"`
	}{e})
	if mErr != nil {
		return `{"e":{"name":"HostError","message":"host: unencodable error","code":"ERR_HOST"}}`
	}
	return string(data)
}

// fnShim is the JavaScript side of the bridge. make(name, call) wraps a Go
// function: it encodes the argument by the Contracts' rules, awaits the Go
// result envelope, has received charge it, and decodes it or throws. parse
// is the original JSON.parse.
var fnShim = bridge.NewShim("ajar:host/fn", `(HostError, encode, received) => {
	const { parse } = JSON;
	const fail = (e) => e.name === "TypeError" ? new TypeError(e.message) : new HostError(e.message, e.code);
	const make = (name, goCall) => ({
		async [name](...args) {
			if (args.length > 1) throw new TypeError(name + " takes one argument");
			const env = parse(received(await goCall(encode(args[0]))));
			if (env.e) throw fail(env.e);
			return env.v;
		},
	})[name];
	return { make, parse };
}`)
