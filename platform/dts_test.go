// SPDX-License-Identifier: MIT

package platform_test

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/internal/tsctest"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// The declarations name exactly the globals Core adds to a bare VM.
func TestDTSMatchesGlobals(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `
		const bare = new Set(globalThis.bareNames);
		export function added() {
			return Object.getOwnPropertyNames(globalThis).filter((n) => !bare.has(n) && n !== "bareNames").sort();
		}
	`})
	bare := sandbox.InstallerFunc(func(h sandbox.Host) error {
		s, err := h.VM().ParseScript(t.Context(), "bare.js", "globalThis.bareNames = Object.getOwnPropertyNames(globalThis)")
		if err != nil {
			return err
		}
		_, err = s.Evaluate(t.Context())
		return err
	})
	sb := sbtest.New(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{bare, platform.Core()}})
	sbtest.Load(t, sb, "main.js")
	var added []string
	if err := json.Unmarshal([]byte(sbtest.Call(t, sb, "added")), &added); err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, m := range regexp.MustCompile(`(?m)^declare (?:var|function|class) (\w+)`).FindAllStringSubmatch(platform.DTS(), -1) {
		if !slices.Contains(declared, m[1]) {
			declared = append(declared, m[1])
		}
	}
	slices.Sort(declared)
	if !slices.Equal(added, declared) {
		t.Fatalf("Core adds %v\nbut DTS declares %v", added, declared)
	}
}

const globalsJS = `// @ts-check
console.log("x", 1);
const id = setTimeout((a) => console.info(a), 10, "arg");
clearTimeout(id);
clearInterval(setInterval(() => {}, 5));
queueMicrotask(() => {});
const bytes = new TextEncoder().encode("hé");
/** @type {string} */
const text = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
const u = new URL("/p?q=1", "https://example.com");
u.searchParams.append("r", "2");
for (const [k, v] of u.searchParams) console.debug(k, v);
/** @type {number} */
const now = performance.now();
const uuid = crypto.randomUUID();
crypto.getRandomValues(new Uint32Array(4));
structuredClone({ a: [1] }).a.push(2);
btoa(atob("aGk="));
export { text, now, uuid };
`

func TestDTSTypeChecks(t *testing.T) {
	tsc := tsctest.Find(t)
	files := map[string]string{"platform.d.ts": platform.DTS(), "globals.js": globalsJS}
	if out, err := tsctest.Check(t, tsc, files); err != nil {
		t.Fatalf("tsc rejected the globals script: %v\n%s", err, out)
	}
	files["globals.js"] = strings.Replace(globalsJS, `performance.now()`, `performance.now("ms")`, 1)
	if out, err := tsctest.Check(t, tsc, files); err == nil {
		t.Fatalf("tsc accepted an argument to performance.now:\n%s", out)
	}
}
