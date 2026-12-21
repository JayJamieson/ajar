// SPDX-License-Identifier: MIT

package platform

import (
	"context"
	"fmt"
	"io"

	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// Performance installs performance.now and performance.timeOrigin, read from
// the sandbox's clock. Time starts at zero when the installer runs, so a fake
// clock gives deterministic readings.
func Performance() sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		origin := h.Clock().Now()
		now := vm.FuncOf("now", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return float64(h.Clock().Now().Sub(origin).Nanoseconds()) / 1e6, nil
		})
		return run(vm, &performanceShim, now, float64(origin.UnixNano())/1e6)
	})
}

// Crypto installs crypto.getRandomValues and crypto.randomUUID, read from the
// sandbox's Rand. Errors that the web platform raises as DOMException are
// Error objects with the DOMException's name.
func Crypto() sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		fill := vm.FuncOf("fill", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			b := make([]byte, args[1].Int())
			if _, err := io.ReadFull(h.Rand(), b); err != nil {
				return nil, fmt.Errorf("crypto: reading random bytes: %w", err)
			}
			ekuma.CopyBytesToJS(args[0], b)
			return ekuma.Undefined(), nil
		})
		uuid := vm.FuncOf("randomUUID", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			var b [16]byte
			if _, err := io.ReadFull(h.Rand(), b[:]); err != nil {
				return nil, fmt.Errorf("crypto: reading random bytes: %w", err)
			}
			b[6] = b[6]&0x0f | 0x40 // version 4
			b[8] = b[8]&0x3f | 0x80 // RFC 9562 variant
			return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
		})
		return run(vm, &cryptoShim, fill, uuid)
	})
}

var performanceShim = newShim("ajar:performance", `(goNow, timeOrigin) => {
	const performance = {};
	const method = (name, fn) => Object.defineProperty(performance, name, { value: fn, writable: true, configurable: true, enumerable: true });
	method("now", function now() { return goNow(); });
	Object.defineProperty(performance, "timeOrigin", { value: timeOrigin, enumerable: true, configurable: true });
	method("toJSON", function toJSON() { return { timeOrigin }; });
	Object.defineProperty(performance, Symbol.toStringTag, { value: "Performance", configurable: true });
	Object.defineProperty(globalThis, "performance", { value: performance, writable: true, configurable: true, enumerable: false });
}`)

var cryptoShim = newShim("ajar:crypto", `(fill, goUUID) => {
	const domError = (name, message) => { const e = new Error(message); e.name = name; return e; };
	const tag = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(Uint8Array).prototype, Symbol.toStringTag).get;
	const integer = new Set(["Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array",
		"Int32Array", "Uint32Array", "BigInt64Array", "BigUint64Array"]);
	const crypto = {};
	Object.defineProperty(crypto, "getRandomValues", { enumerable: true, configurable: true, writable: true, value: function getRandomValues(array) {
		const name = tag.call(array);
		if (name === undefined) throw new TypeError("getRandomValues: argument must be an integer typed array");
		if (!integer.has(name)) throw domError("TypeMismatchError", "getRandomValues: " + name + " is not an integer typed array");
		if (array.byteLength > 65536) throw domError("QuotaExceededError", "getRandomValues: more than 65536 bytes requested");
		fill(new Uint8Array(array.buffer, array.byteOffset, array.byteLength), array.byteLength);
		return array;
	} });
	Object.defineProperty(crypto, "randomUUID", { enumerable: true, configurable: true, writable: true, value: function randomUUID() { return goUUID(); } });
	Object.defineProperty(crypto, Symbol.toStringTag, { value: "Crypto", configurable: true });
	Object.defineProperty(globalThis, "crypto", { value: crypto, writable: true, configurable: true, enumerable: false });
}`)
