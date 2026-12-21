// SPDX-License-Identifier: MIT

package host

import (
	"context"
	"fmt"
	"sync"

	"github.com/hajimehoshi/ekuma"
)

// shim is a JavaScript function, parsed once per process and bound to each
// VM that needs it.
type shim struct {
	name  string
	parse func() (*ekuma.UnboundScript, error)
}

func newShim(name, src string) shim {
	return shim{name: name, parse: sync.OnceValues(func() (*ekuma.UnboundScript, error) {
		return ekuma.ParseUnboundScript(context.Background(), name, src)
	})}
}

// evalShim evaluates the shim in vm and calls the function it evaluates to
// with args.
func evalShim(ctx context.Context, vm *ekuma.VM, s *shim, args ...any) (ekuma.Value, error) {
	u, err := s.parse()
	if err != nil {
		return ekuma.Value{}, fmt.Errorf("host: %s: %w", s.name, err)
	}
	f, err := vm.BindScript(u).Evaluate(ctx)
	if err != nil {
		return ekuma.Value{}, fmt.Errorf("host: %s: %w", s.name, err)
	}
	v, err := f.Invoke(ctx, args...)
	if err != nil {
		return ekuma.Value{}, fmt.Errorf("host: %s: %w", s.name, err)
	}
	return v, nil
}

// libShim makes the HostError class that "ajar:host" exports.
var libShim = newShim("ajar:host", `() => {
	class HostError extends Error {
		constructor(message, code = "ERR_HOST", options) {
			super(message, options);
			Object.defineProperty(this, "code", { value: String(code), enumerable: true, configurable: true });
		}
	}
	Object.defineProperty(HostError.prototype, "name", { value: "HostError", writable: true, configurable: true });
	return HostError;
}`)

// fnShim is the JavaScript side of the bridge. make(name, call) wraps a Go
// function: it encodes the argument by the Contracts' rules, awaits the Go
// result envelope, and decodes it or throws. parse is the original JSON.parse.
var fnShim = newShim("ajar:host/fn", `(HostError) => {
	const { parse, stringify } = JSON;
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
	const encode = (v) => {
		const s = stringify(v, replacer);
		return s === undefined ? "null" : s;
	};
	const fail = (e) => e.name === "TypeError" ? new TypeError(e.message) : new HostError(e.message, e.code);
	const make = (name, goCall) => ({
		async [name](...args) {
			if (args.length > 1) throw new TypeError(name + " takes one argument");
			const env = parse(await goCall(encode(args[0])));
			if (env.e) throw fail(env.e);
			return env.v;
		},
	})[name];
	return { make, parse };
}`)
