// SPDX-License-Identifier: MIT

package bridge

import (
	"context"
	"fmt"
	"sync"

	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// Shim is a JavaScript function, parsed once per process and bound to each VM
// that needs it.
type Shim struct {
	name  string
	parse func() (*ekuma.UnboundScript, error)
}

// NewShim returns a shim whose source src evaluates to a function.
func NewShim(name, src string) *Shim {
	return &Shim{name: name, parse: sync.OnceValues(func() (*ekuma.UnboundScript, error) {
		return ekuma.ParseUnboundScript(context.Background(), name, src)
	})}
}

// Eval evaluates the shim in vm and calls the function it evaluates to with
// args.
func (s *Shim) Eval(ctx context.Context, vm *ekuma.VM, args ...any) (ekuma.Value, error) {
	u, err := s.parse()
	if err != nil {
		return ekuma.Value{}, fmt.Errorf("%s: %w", s.name, err)
	}
	f, err := vm.BindScript(u).Evaluate(ctx)
	if err != nil {
		return ekuma.Value{}, fmt.Errorf("%s: %w", s.name, err)
	}
	v, err := f.Invoke(ctx, args...)
	if err != nil {
		return ekuma.Value{}, fmt.Errorf("%s: %w", s.name, err)
	}
	return v, nil
}

// LibName is the library module that exports HostError.
const LibName = "ajar:host"

// InstallLib returns the sandbox's HostError class, defining "ajar:host" the
// first time it is called for a sandbox.
func InstallLib(ctx context.Context, h sandbox.Host) (ekuma.Value, error) {
	if m := h.Module(LibName); m != nil {
		ns, err := m.Namespace(ctx)
		if err != nil {
			return ekuma.Value{}, err
		}
		return ns.Get(ctx, "HostError")
	}
	vm := h.VM()
	hostError, err := libShim.Eval(ctx, vm)
	if err != nil {
		return ekuma.Value{}, err
	}
	err = h.DefineModule(LibName, vm.NewSyntheticModule(LibName, map[string]ekuma.Value{"HostError": hostError}))
	return hostError, err
}

// libShim makes the HostError class that "ajar:host" exports.
var libShim = NewShim("ajar:host", `() => {
	class HostError extends Error {
		constructor(message, code = "ERR_HOST", options) {
			super(message, options);
			Object.defineProperty(this, "code", { value: String(code), enumerable: true, configurable: true });
		}
	}
	Object.defineProperty(HostError.prototype, "name", { value: "HostError", writable: true, configurable: true });
	return HostError;
}`)

// Encoder returns a JavaScript function encode(v) that writes v as JSON by
// the Contracts' rules: a BigInt as a decimal string, an ArrayBuffer or typed
// array as base64, and undefined at the top level as null. A Map, Set or
// symbol throws TypeError, and so does a cycle, through JSON.stringify.
func Encoder(ctx context.Context, vm *ekuma.VM) (ekuma.Value, error) {
	return encoderShim.Eval(ctx, vm)
}

var encoderShim = NewShim("ajar:bridge/encode", `() => {
	const { stringify } = JSON;
	const isView = ArrayBuffer.isView;
	const toBase64 = Uint8Array.prototype.toBase64;
	const call = Function.prototype.call.bind(Function.prototype.call);
	const MapC = Map, SetC = Set, ArrayBufferC = ArrayBuffer, Uint8ArrayC = Uint8Array;
	const replacer = function (key, value) {
		switch (typeof value) {
		case "bigint":
			return value.toString();
		case "symbol":
			throw new TypeError("a Symbol cannot cross to Go");
		case "object":
			if (value === null) return value;
			if (value instanceof MapC || value instanceof SetC) {
				throw new TypeError("a " + (value instanceof MapC ? "Map" : "Set") + " cannot cross to Go");
			}
			if (value instanceof ArrayBufferC) return call(toBase64, new Uint8ArrayC(value));
			if (isView(value)) return call(toBase64, new Uint8ArrayC(value.buffer, value.byteOffset, value.byteLength));
		}
		return value;
	};
	return (v) => {
		const s = stringify(v, replacer);
		return s === undefined ? "null" : s;
	};
}`)
