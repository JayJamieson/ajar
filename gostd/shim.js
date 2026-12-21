// SPDX-License-Identifier: MIT

// The JavaScript side of "ajar:go". Install evaluates this file to a function
// and calls it with the Go natives (N), HostError and the bridge's encoder.
// Every argument a native receives is checked here first, because a native
// that receives the wrong type poisons the sandbox.
(N, HostError, encode) => {
	"use strict";
	const { parse } = JSON;
	const NumberC = Number, { isSafeInteger, isFinite } = Number, isArray = Array.isArray;
	const ArrayBufferC = ArrayBuffer, isView = ArrayBuffer.isView, ProxyC = Proxy;
	const MapC = Map, WeakMapC = WeakMap;
	const { get: reflectGet, has: reflectHas } = Reflect;

	class GoCancelled extends Error {}
	class GoContextDone extends Error {}
	for (const C of [GoCancelled, GoContextDone]) {
		Object.defineProperty(C.prototype, "name", { value: C.name, writable: true, configurable: true });
	}

	// fail builds the error a native or an envelope describes.
	const classes = new MapC([
		["TypeError", TypeError], ["RangeError", RangeError], ["Error", Error],
		["GoCancelled", GoCancelled], ["GoContextDone", GoContextDone],
	]);
	const fail = (name, message, code) => {
		if (name === "HostError") return new HostError(message, code);
		const C = classes.get(name);
		if (C) return new C(message);
		const e = new Error(message);
		e.name = name;
		return e;
	};
	const settle = (env) => {
		const x = parse(env);
		if (x.e) throw fail(x.e.name, x.e.message, x.e.code);
		return x.v;
	};
	const out = (s) => (s === undefined ? undefined : parse(s));

	const checks = new MapC([
		["json", () => true],
		["int64", (v) => isSafeInteger(v) || (typeof v === "bigint" && v >= -0x8000000000000000n && v <= 0x7fffffffffffffffn)],
		["float64", (v) => typeof v === "number" && isFinite(v)],
		["string", (v) => typeof v === "string"],
		["bool", (v) => typeof v === "boolean"],
		["bytes", (v) => v instanceof ArrayBufferC || isView(v)],
		["key", (v) => typeof v === "string" || typeof v === "boolean" || (typeof v === "number" && isFinite(v))],
	]);
	const kindName = (k) => (k === "key" ? "string, finite number or boolean key" : k + " value");
	const kindOf = (k) => {
		if (typeof k !== "string" || !checks.has(k) || k === "key") throw new TypeError("unknown kind " + String(k));
		return k;
	};

	// kinds maps a collection handle to [element kind, key kind].
	const kinds = new WeakMapC();
	const kindsOf = (h) => {
		const k = kinds.get(h);
		if (!k) throw new TypeError("not a gostd handle");
		return k;
	};
	const enc = (kind, v) => {
		if (!checks.get(kind)(v)) throw new TypeError("expected a " + kindName(kind) + ", got " + (v === null ? "null" : typeof v));
		return encode(v);
	};
	const value = (h, v) => enc(kindsOf(h)[0], v);
	const key = (h, k) => enc(kindsOf(h)[1], k);

	const int = (n, what) => {
		if (!isSafeInteger(n)) throw new TypeError(what + " must be an integer");
		return n;
	};
	const count = (n, what) => {
		if (int(n, what) < 1) throw new RangeError(what + " must be at least 1");
		return n;
	};
	const delay = (ms) => {
		const n = NumberC(ms);
		return n > 0 ? n : 0; // NaN and negative delays are zero, as for setTimeout
	};
	const ctxOf = (opts) => {
		if (opts === undefined || opts === null) return undefined;
		if (typeof opts !== "object") throw new TypeError("options must be an object");
		return opts.ctx ?? undefined;
	};

	class Handle {
		free() { N.free(this); }
		[Symbol.dispose]() { N.free(this); }
	}

	class Slice extends Handle {
		push(v) { return N.slicePush(this, value(this, v)); }
		pop() { return out(N.slicePop(this)); }
		at(i) { return out(N.sliceAt(this, int(i, "index"))); }
		set(i, v) { N.sliceSet(this, int(i, "index"), value(this, v)); }
		removeAt(i) { return parse(N.sliceRemoveAt(this, int(i, "index"))); }
		clear() { N.sliceClear(this); }
		get len() { return N.sliceLen(this); }
		toArray() { return parse(N.sliceToArray(this)); }
	}

	class GoMap extends Handle {
		get(k) { return out(N.mapGet(this, key(this, k))); }
		set(k, v) { N.mapSet(this, key(this, k), value(this, v)); return this; }
		delete(k) { return N.mapDelete(this, key(this, k)); }
		has(k) { return N.mapHas(this, key(this, k)); }
		get size() { return N.mapSize(this); }
		keys() { return parse(N.mapKeys(this)); }
		entries() { return parse(N.mapEntries(this)); }
	}

	class Chan extends Handle {
		async send(v, opts) { settle(await N.chanSend(this, value(this, v), ctxOf(opts))); }
		trySend(v) { return N.chanTrySend(this, value(this, v)); }
		async recv(opts) { return settle(await N.chanRecv(this, ctxOf(opts))); }
		tryRecv() { return out(N.chanTryRecv(this)); }
		close() { N.chanClose(this); }
		get len() { return N.chanLen(this); }
		get cap() { return N.chanCap(this); }
		async *[Symbol.asyncIterator]() {
			for (;;) {
				const { value, ok } = await this.recv();
				if (!ok) return;
				yield value;
			}
		}
	}

	class Mutex extends Handle {
		async lock(opts) { settle(await N.lock(this, ctxOf(opts))); }
		tryLock() { return N.tryLock(this); }
		unlock() { N.unlock(this); }
		async with(fn) {
			if (typeof fn !== "function") throw new TypeError("with needs a function");
			await this.lock();
			try { return await fn(); } finally { this.unlock(); }
		}
	}

	class RWMutex extends Mutex {
		async rLock(opts) { settle(await N.rLock(this, ctxOf(opts))); }
		tryRLock() { return N.tryRLock(this); }
		rUnlock() { N.rUnlock(this); }
	}

	class Semaphore extends Handle {
		async acquire(k = 1, opts) {
			const n = count(k, "permits");
			settle(await N.acquire(this, n, ctxOf(opts)));
			let released = false;
			return () => {
				if (!released) {
					released = true;
					N.release(this, n);
				}
			};
		}
		tryAcquire(k = 1) { return N.tryAcquire(this, count(k, "permits")); }
		release(k = 1) { N.release(this, count(k, "permits")); }
	}

	class WaitGroup extends Handle {
		add(n = 1) { N.wgAdd(this, int(n, "delta")); }
		done() { N.wgAdd(this, -1); }
		async wait(opts) { settle(await N.wgWait(this, ctxOf(opts))); }
	}

	// describeError reads a thrown value's name and message, which can run
	// script code that throws again. The Once must finish either way.
	const describeError = (e) => {
		try {
			if (e instanceof Error) return [String(e.name), String(e.message)];
			return ["Error", String(e)];
		} catch {
			return ["Error", "the function threw a value that cannot be described"];
		}
	};

	class Once extends Handle {
		async do(fn) {
			if (typeof fn !== "function") throw new TypeError("do needs a function");
			const r = N.onceStart(this);
			if (r !== true) return settle(await r);
			let json;
			try {
				json = encode(await fn());
			} catch (e) {
				const [name, message] = describeError(e);
				N.onceFail(this, name, message);
				throw e;
			}
			N.onceFinish(this, json);
			return parse(json);
		}
	}

	const dones = new WeakMapC();
	class Context extends Handle {
		cancel() { N.ctxCancel(this); }
		withTimeout(ms) {
			const c = new Context();
			N.ctxWithTimeout(this, c, delay(ms));
			return c;
		}
		get done() {
			let p = dones.get(this);
			if (!p) {
				const r = N.ctxDone(this);
				p = (async () => { settle(await r); })();
				dones.set(this, p);
			}
			return p;
		}
	}

	const select = async (cases, opts) => {
		if (!isArray(cases) || cases.length === 0) throw new TypeError("select needs a non-empty array of cases");
		const list = [];
		for (const c of cases) {
			if (c === null || typeof c !== "object") throw new TypeError("a select case must be an object");
			if ("recv" in c) list[list.length] = [0, c.recv, "", 0];
			else if ("send" in c) list[list.length] = [1, c.send, value(c.send, c.value), 0];
			else if ("after" in c) list[list.length] = [2, undefined, "", delay(c.after)];
			else throw new TypeError("a select case needs recv, send or after");
		}
		return settle(await N.select(list, ctxOf(opts)));
	};

	const isIndex = (p) => typeof p === "string" && /^(0|[1-9][0-9]*)$/.test(p);
	const bound = (t, p) => {
		const v = reflectGet(t, p, t);
		return typeof v === "function" ? v.bind(t) : v;
	};
	const indexed = (h) => {
		if (h instanceof Slice) {
			return new ProxyC(h, {
				get: (t, p) => (isIndex(p) ? t.at(+p) : p === "length" ? t.len : bound(t, p)),
				set: (t, p, v) => {
					if (!isIndex(p)) return false;
					t.set(+p, v);
					return true;
				},
				has: (t, p) => (isIndex(p) ? +p < t.len : reflectHas(t, p)),
			});
		}
		if (h instanceof GoMap) {
			return new ProxyC(h, {
				get: (t, p) => (typeof p === "symbol" || p in t ? bound(t, p) : t.get(p)),
				set: (t, p, v) => {
					if (typeof p === "symbol" || p in t) return false;
					t.set(p, v);
					return true;
				},
				has: (t, p) => (typeof p === "symbol" || p in t ? reflectHas(t, p) : t.has(p)),
				deleteProperty: (t, p) => (typeof p === "symbol" || p in t ? false : (t.delete(p), true)),
				ownKeys: (t) => t.keys().map(String),
				getOwnPropertyDescriptor: (t, p) => {
					if (typeof p === "symbol" || p in t || !t.has(p)) return undefined;
					return { value: t.get(p), writable: true, enumerable: true, configurable: true };
				},
			});
		}
		throw new TypeError("indexed needs a gostd slice or map");
	};

	const make = (C, attach) => {
		const h = new C();
		attach(h);
		return h;
	};
	const collection = (C, kind, keyKind, native, ...args) => {
		const h = new C();
		kinds.set(h, [kind, keyKind]);
		native(h, ...args);
		return h;
	};

	const exports = {
		slice: (kind = "json") => collection(Slice, kindOf(kind), undefined, N.newSlice, kind),
		map: (kind = "json") => collection(GoMap, kindOf(kind), "key", N.newMap, kind),
		chan: ({ cap = 0, kind = "json" } = {}) => collection(Chan, kindOf(kind), undefined, N.newChan, int(cap, "cap"), kind),
		select,
		mutex: () => make(Mutex, (h) => N.newMutex(h)),
		rwmutex: () => make(RWMutex, (h) => N.newRWMutex(h)),
		semaphore: (n) => make(Semaphore, (h) => N.newSemaphore(h, count(n, "permits"))),
		waitGroup: () => make(WaitGroup, (h) => N.newWaitGroup(h)),
		once: () => make(Once, (h) => N.newOnce(h)),
		context: (parent) => make(Context, (h) => N.newContext(h, parent)),
		indexed,
		GoCancelled,
		GoContextDone,
	};

	const types = new MapC([
		["slice", Slice], ["map", GoMap], ["chan", Chan], ["mutex", Mutex], ["rwmutex", RWMutex],
		["semaphore", Semaphore], ["waitGroup", WaitGroup], ["once", Once], ["context", Context],
	]);
	// wrap makes the object for a granted primitive, and Go attaches the handle.
	const wrap = (type, kind, keyKind) => {
		const h = new (types.get(type))();
		if (kind) kinds.set(h, [kind, keyKind || undefined]);
		return h;
	};

	return { exports: Object.entries(exports), wrap, fail };
}
