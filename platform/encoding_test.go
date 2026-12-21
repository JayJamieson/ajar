// SPDX-License-Identifier: MIT

package platform_test

import (
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
)

// checks runs each JavaScript expression in a sandbox with installers and
// compares its JSON with the wanted JSON.
func checks(t *testing.T, installers []sandbox.Installer, cases map[string]string) {
	t.Helper()
	src := "export const cases = {\n"
	names := make([]string, 0, len(cases))
	for expr := range cases {
		names = append(names, expr)
		src += "  " + jsString(expr) + ": () => (" + expr + "),\n"
	}
	src += `};
export function run(expr) {
	try { return { ok: cases[expr]() }; } catch (e) { return { threw: e.name + ": " + e.message }; }
}`
	sb := load(t, src, sandbox.Config{Globals: installers})
	for _, expr := range names {
		if got := call(t, sb, "run", expr); got != cases[expr] {
			t.Errorf("%s\n got: %s\nwant: %s", expr, got, cases[expr])
		}
	}
}

func jsString(s string) string {
	out := []byte{'"'}
	for _, c := range []byte(s) {
		if c == '"' || c == '\\' {
			out = append(out, '\\')
		}
		out = append(out, c)
	}
	return string(append(out, '"'))
}

func TestEncoding(t *testing.T) {
	leakcheck.Check(t)
	checks(t, []sandbox.Installer{platform.Encoding()}, map[string]string{
		`[...new TextEncoder().encode("hé€\u{1F600}")]`:                                                           `{"ok":[104,195,169,226,130,172,240,159,152,128]}`,
		`[...new TextEncoder().encode("\ud800x")]`:                                                                `{"ok":[239,191,189,120]}`,
		`new TextEncoder().encode().length`:                                                                       `{"ok":0}`,
		`new TextEncoder().encoding`:                                                                              `{"ok":"utf-8"}`,
		`new TextEncoder().encodeInto("a€b", new Uint8Array(3))`:                                                  `{"ok":{"read":1,"written":1}}`,
		`new TextEncoder().encodeInto("a€b", new Uint8Array(5))`:                                                  `{"ok":{"read":3,"written":5}}`,
		`(() => { const d = new Uint8Array(4); new TextEncoder().encodeInto("\u{1F600}", d); return [...d]; })()`: `{"ok":[240,159,152,128]}`,

		`new TextDecoder().decode(new Uint8Array([104,195,169,226,130,172]))`:                                `{"ok":"hé€"}`,
		`new TextDecoder().decode(new Uint8Array([0xEF,0xBB,0xBF,0x41]))`:                                    `{"ok":"A"}`,
		`new TextDecoder("utf-8", { ignoreBOM: true }).decode(new Uint8Array([0xEF,0xBB,0xBF,0x41])).length`: `{"ok":2}`,
		// WHATWG replacement: one U+FFFD per maximal invalid subsequence.
		`new TextDecoder().decode(new Uint8Array([0xE2,0x82,0x41,0xFF,0xF0,0x9F,0x98]))`:                                                                       `{"ok":"�A��"}`,
		`new TextDecoder().decode(new Uint8Array([0xED,0xA0,0x80]))`:                                                                                           `{"ok":"���"}`,
		`new TextDecoder("utf-8", { fatal: true }).decode(new Uint8Array([0xFF]))`:                                                                             `{"threw":"TypeError: TextDecoder: the encoded data is not valid UTF-8"}`,
		`(() => { const d = new TextDecoder(); return d.decode(new Uint8Array([0xE2, 0x82]), { stream: true }) + "|" + d.decode(new Uint8Array([0xAC])); })()`: `{"ok":"|€"}`,
		`new TextDecoder().decode(new Uint16Array([0x4241]).buffer)`:                                                                                           `{"ok":"AB"}`,
		`new TextDecoder().decode(new DataView(new Uint8Array([0x61, 0x62]).buffer, 1))`:                                                                       `{"ok":"b"}`,
		`new TextDecoder(" UTF8 ").encoding`:                                                                                                                   `{"ok":"utf-8"}`,
		`new TextDecoder("latin1")`:                                                                                                                            `{"threw":"RangeError: TextDecoder: unsupported encoding \"latin1\""}`,
		`new TextDecoder().decode("str")`:                                                                                                                      `{"threw":"TypeError: decode: input must be an ArrayBuffer or a view of one"}`,

		`btoa("hello")`:       `{"ok":"aGVsbG8="}`,
		`btoa("ÿ\u0000")`:     `{"ok":"/wA="}`,
		`btoa("€")`:           `{"threw":"InvalidCharacterError: btoa: the string has a character outside Latin-1"}`,
		`atob("aGVsbG8=")`:    `{"ok":"hello"}`,
		`atob(" aGVs bG8 ")`:  `{"ok":"hello"}`,
		`atob("aGVsbG8")`:     `{"ok":"hello"}`,
		`atob("/wA=").length`: `{"ok":2}`,
		`atob("a")`:           `{"threw":"InvalidCharacterError: atob: the string is not valid base64"}`,
		`atob("a*==")`:        `{"threw":"InvalidCharacterError: atob: the string is not valid base64"}`,
	})
}
