// SPDX-License-Identifier: MIT

package platform

import "github.com/JayJamieson/ajar/sandbox"

// StructuredClone installs structuredClone, written in JavaScript as the
// design prescribes. It clones primitives, plain objects and arrays (own
// enumerable string keys), Date, RegExp, Map, Set, ArrayBuffer, typed arrays,
// DataView, Error types and primitive wrappers, keeping shared and cyclic
// references. Functions, symbols, class instances' prototypes and other
// objects with internal state (WeakMap, Promise, SharedArrayBuffer and so on)
// are not cloneable: the first two throw an Error named "DataCloneError", as
// does the transfer option, which is not supported.
func StructuredClone() sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error { return run(h.VM(), &cloneShim) })
}

var cloneShim = newShim("ajar:structuredClone", `() => {
	const dataCloneError = (message) => { const e = new Error(message); e.name = "DataCloneError"; return e; };
	const brand = (fn) => (v) => { try { fn.call(v); return true; } catch { return false; } };
	const getter = (proto, name) => Object.getOwnPropertyDescriptor(proto, name).get;
	const TypedArray = Object.getPrototypeOf(Uint8Array);
	const isDate = brand(Date.prototype.getTime);
	// RegExp.prototype's source getter accepts RegExp.prototype itself, so exclude it.
	const isRegExpObject = brand(getter(RegExp.prototype, "source"));
	const isRegExp = (v) => v !== RegExp.prototype && isRegExpObject(v);
	const isMap = brand(getter(Map.prototype, "size"));
	const isSet = brand(getter(Set.prototype, "size"));
	const isArrayBuffer = brand(getter(ArrayBuffer.prototype, "byteLength"));
	const isSharedArrayBuffer = typeof SharedArrayBuffer === "function" ? brand(getter(SharedArrayBuffer.prototype, "byteLength")) : () => false;
	const isDataView = brand(getter(DataView.prototype, "byteLength"));
	const typedArrayName = getter(TypedArray.prototype, Symbol.toStringTag);
	const isWeak = [WeakMap.prototype.has, WeakSet.prototype.has].map((f) => (v) => { try { f.call(v, {}); return true; } catch { return false; } });
	const isWeakRef = typeof WeakRef === "function" ? brand(WeakRef.prototype.deref) : () => false;
	const wrappers = [
		[brand(Boolean.prototype.valueOf), (v) => Object(Boolean.prototype.valueOf.call(v))],
		[brand(Number.prototype.valueOf), (v) => Object(Number.prototype.valueOf.call(v))],
		[brand(String.prototype.valueOf), (v) => Object(String.prototype.valueOf.call(v))],
		[brand(BigInt.prototype.valueOf), (v) => Object(BigInt.prototype.valueOf.call(v))],
	];
	const errorTypes = { Error, EvalError, RangeError, ReferenceError, SyntaxError, TypeError, URIError };
	const { keys, hasOwn, defineProperty } = Object;

	function structuredClone(value, options) {
		if (arguments.length === 0) throw new TypeError("structuredClone: 1 argument required");
		const transfer = options?.transfer;
		if (transfer !== undefined && [...transfer].length > 0) throw dataCloneError("structuredClone: transfer is not supported");
		const memory = new Map();
		const remember = (v, out) => { memory.set(v, out); return out; };

		const clone = (v) => {
			if (typeof v === "symbol") throw dataCloneError("structuredClone: a Symbol cannot be cloned");
			if (typeof v === "function") throw dataCloneError("structuredClone: a function cannot be cloned");
			if (typeof v !== "object" || v === null) return v;
			if (memory.has(v)) return memory.get(v);

			for (const [is, copy] of wrappers) if (is(v)) return remember(v, copy(v));
			if (isDate(v)) return remember(v, new Date(v.getTime()));
			if (isRegExp(v)) return remember(v, new RegExp(v.source, v.flags));
			if (isSharedArrayBuffer(v)) throw dataCloneError("structuredClone: a SharedArrayBuffer cannot be cloned");
			if (isArrayBuffer(v)) {
				const out = v.resizable ? new ArrayBuffer(v.byteLength, { maxByteLength: v.maxByteLength }) : new ArrayBuffer(v.byteLength);
				new Uint8Array(out).set(new Uint8Array(v));
				return remember(v, out);
			}
			if (isDataView(v)) {
				return remember(v, new DataView(clone(v.buffer), v.byteOffset, v.byteLength));
			}
			const ta = typedArrayName.call(v);
			if (ta !== undefined) {
				const C = globalThis[ta];
				return remember(v, new C(clone(v.buffer), v.byteOffset, v.length));
			}
			if (isMap(v)) {
				const out = remember(v, new Map());
				for (const [k, x] of [...v]) out.set(clone(k), clone(x));
				return out;
			}
			if (isSet(v)) {
				const out = remember(v, new Set());
				for (const x of [...v]) out.add(clone(x));
				return out;
			}
			if (Error.isError(v)) {
				const C = errorTypes[v.name] ?? Error;
				const out = remember(v, hasOwn(v, "message") ? new C(String(v.message)) : new C());
				if (hasOwn(v, "cause")) defineProperty(out, "cause", { value: clone(v.cause), writable: true, configurable: true });
				if (typeof v.stack === "string") defineProperty(out, "stack", { value: v.stack, writable: true, configurable: true });
				return out;
			}
			if (isWeak.some((is) => is(v)) || isWeakRef(v) || v instanceof Promise) {
				throw dataCloneError("structuredClone: " + Object.prototype.toString.call(v) + " cannot be cloned");
			}
			if (Array.isArray(v)) {
				const out = remember(v, new Array(v.length));
				for (const k of keys(v)) out[k] = clone(v[k]);
				return out;
			}
			const out = remember(v, {});
			for (const k of keys(v)) out[k] = clone(v[k]);
			return out;
		};
		return clone(value);
	}
	Object.defineProperty(globalThis, "structuredClone", { value: structuredClone, writable: true, configurable: true, enumerable: false });
}`)
