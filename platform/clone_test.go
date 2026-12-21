// SPDX-License-Identifier: MIT

package platform_test

import (
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
)

func TestStructuredClone(t *testing.T) {
	leakcheck.Check(t)
	checks(t, []sandbox.Installer{platform.StructuredClone()}, map[string]string{
		`structuredClone(42)`:   `{"ok":42}`,
		`structuredClone(null)`: `{"ok":null}`,
		`structuredClone({ a: [1, { b: "c" }], d: undefined })`:                                                                                                                                       `{"ok":{"a":[1,{"b":"c"}]}}`,
		`(() => { const o = { x: 1 }; const c = structuredClone(o); return [c !== o, c.x]; })()`:                                                                                                      `{"ok":[true,1]}`,
		`(() => { const o = {}; o.self = o; const c = structuredClone(o); return c.self === c && c !== o; })()`:                                                                                       `{"ok":true}`,
		`(() => { const s = { v: 1 }; const c = structuredClone([s, s]); return c[0] === c[1]; })()`:                                                                                                  `{"ok":true}`,
		`(() => { const d = new Date(5); const c = structuredClone(d); return [c instanceof Date, c.getTime(), c !== d]; })()`:                                                                        `{"ok":[true,5,true]}`,
		`(() => { const r = structuredClone(/a+/gi); return [r instanceof RegExp, r.source, r.flags]; })()`:                                                                                           `{"ok":[true,"a+","gi"]}`,
		`(() => { const m = structuredClone(new Map([[{ k: 1 }, new Set([1, 2])]])); const [[k, v]] = m; return [m instanceof Map, k.k, v instanceof Set, v.size]; })()`:                              `{"ok":[true,1,true,2]}`,
		`(() => { const a = new Uint8Array([1, 2, 3]); const c = structuredClone(a); a[0] = 9; return [c instanceof Uint8Array, [...c]]; })()`:                                                        `{"ok":[true,[1,2,3]]}`,
		`(() => { const b = new ArrayBuffer(8); const c = structuredClone({ x: new Uint16Array(b, 2, 2), y: new DataView(b) }); return [c.x.buffer === c.y.buffer, c.x.byteOffset, c.x.length]; })()`: `{"ok":[true,2,2]}`,
		`(() => { const e = structuredClone(new RangeError("bad", { cause: 1 })); return [e instanceof RangeError, e.message, e.cause]; })()`:                                                         `{"ok":[true,"bad",1]}`,
		`(() => { class P { constructor() { this.x = 1; } } const c = structuredClone(new P()); return [c.constructor === Object, c.x]; })()`:                                                         `{"ok":[true,1]}`,
		`typeof structuredClone(Object(1n))`:                     `{"ok":"object"}`,
		`structuredClone(() => 1)`:                               `{"threw":"DataCloneError: structuredClone: a function cannot be cloned"}`,
		`structuredClone({ s: Symbol("x") })`:                    `{"threw":"DataCloneError: structuredClone: a Symbol cannot be cloned"}`,
		`structuredClone(new WeakMap())`:                         `{"threw":"DataCloneError: structuredClone: [object WeakMap] cannot be cloned"}`,
		`structuredClone(1, { transfer: [new ArrayBuffer(1)] })`: `{"threw":"DataCloneError: structuredClone: transfer is not supported"}`,
		`(() => { const a = [1, , 3]; const c = structuredClone(a); return [c.length, 1 in c]; })()`: `{"ok":[3,false]}`,
	})
}
