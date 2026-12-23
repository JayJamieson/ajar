// SPDX-License-Identifier: MIT

package cli_test

import (
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
)

func TestRun(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{
		"hello.js":  `setTimeout(() => console.log("hello after 100ms"), 100); console.warn("starting");`,
		"throws.js": `setTimeout(() => { throw new RangeError("late failure"); }, 1);`,
		"main.js":   `console.log("default entry");`,
	})
	code, out, errOut := ajar(t, dir, nil, "run", "hello.js")
	if code != 0 || out != "hello after 100ms\n" || !strings.HasPrefix(errOut, "starting\nexit 0 · idle · ") {
		t.Fatalf("run hello.js: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, out, _ := ajar(t, dir, nil, "run"); code != 0 || out != "default entry\n" {
		t.Fatalf("run with the default entry: exit %d, stdout %q", code, out)
	}
	code, _, errOut = ajar(t, dir, nil, "run", "throws.js")
	if code != 1 || !strings.Contains(errOut, "RangeError: late failure") {
		t.Fatalf("run throws.js: exit %d, stderr %q", code, errOut)
	}
	if code, _, _ := ajar(t, dir, nil, "run", "missing.js"); code != 1 {
		t.Fatalf("run missing.js: exit %d", code)
	}
}

func TestCall(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"jobs.js": `
		export function sumSquares(xs) { return xs.reduce((a, x) => a + x * x, 0); }
		export async function later() { return { done: true }; }
		export function fail() { throw new TypeError("bad input"); }
	`})
	cases := []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"call", "jobs.js", "sumSquares", "[[1,2,3,4]]"}, 0, "30\n"},
		{[]string{"call", "jobs.js", "later"}, 0, `{"done":true}` + "\n"},
		{[]string{"call", "jobs.js", "fail"}, 1, ""},
		{[]string{"call", "jobs.js", "sumSquares", "{}"}, 2, ""},
		{[]string{"call", "jobs.js"}, 2, ""},
	}
	for _, c := range cases {
		code, out, errOut := ajar(t, dir, nil, c.args...)
		if code != c.code || out != c.out {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit %d, stdout %q", c.args, code, out, errOut, c.code, c.out)
		}
	}
	if _, _, errOut := ajar(t, dir, nil, "call", "jobs.js", "fail"); !strings.Contains(errOut, "TypeError: bad input") {
		t.Errorf("a failing call printed %q", errOut)
	}
}

func TestCheck(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{
		"main.js":                `import { helper } from "./lib/helper.js"; import "ajar:go"; export const x = helper;`,
		"lib/helper.js":          `export const helper = 1; throw new Error("check must not run code");`,
		"ok.test.js":             `import { test } from "ajar:test"; test("t", () => {});`,
		"missing.test.js":        `import { nope } from "./lib/nope.js";`,
		"syntax.test.js":         `export const = ;`,
		"badname.test.js":        `import { nothing } from "./lib/helper.js";`,
		"hostmod.test.js":        `import "app:absent";`,
		"node_modules/x.test.js": `this file is skipped`,
	})
	code, out, _ := ajar(t, dir, nil, "check")
	t.Logf("ajar check:\n%s", out)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, want := range []string{
		"ok    main.js", "ok    ok.test.js",
		"FAIL  missing.test.js", "FAIL  syntax.test.js", "FAIL  badname.test.js", "FAIL  hostmod.test.js",
		"4 of 6 modules failed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q", want)
		}
	}
	if strings.Contains(out, "node_modules") {
		t.Error("check looked inside node_modules")
	}
}

func TestConfigLimits(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{
		"ajar.json": `{
			"source": { "dir": "./src" },
			"entry": "main.js",
			"limits": { "deadlineMs": 100 },
			"gostd": { "maxHandles": 1 },
			"test": { "include": ["tests/**/*.js"] }
		}`,
		"src/main.js": `
			import * as go from "ajar:go";
			export function spin() { for (;;) {} }
			export function handles() { go.mutex(); try { go.mutex(); return "no limit"; } catch (e) { return e.code; } }
		`,
		"src/tests/deep/a.js": `import { test } from "ajar:test"; test("found", () => {});`,
		"src/other.test.js":   `throw new Error("not included");`,
	})
	if code, _, errOut := ajar(t, dir, nil, "call", "main.js", "spin"); code != 1 || !strings.Contains(errOut, "deadline") {
		t.Errorf("spin: exit %d, stderr %q; want the deadline from ajar.json", code, errOut)
	}
	if code, out, _ := ajar(t, dir, nil, "call", "main.js", "handles"); code != 0 || out != `"ERR_LIMIT_GO_HANDLES"`+"\n" {
		t.Errorf("handles: exit %d, stdout %q", code, out)
	}
	if code, out, _ := ajar(t, dir, nil, "test"); code != 0 || !strings.Contains(out, "tests/deep/a.js") || strings.Contains(out, "other.test.js") {
		t.Errorf("test with include: exit %d\n%s", code, out)
	}

	bad := sbtest.WriteDir(t, map[string]string{"ajar.json": `{"limits": {"deadline": 5}}`})
	if code, _, errOut := ajar(t, bad, nil, "run"); code != 1 || !strings.Contains(errOut, "deadline") {
		t.Errorf("an unknown ajar.json field: exit %d, stderr %q", code, errOut)
	}
	removed := sbtest.WriteDir(t, map[string]string{"ajar.json": `{"limits": {"deadlineMs": 100, "hostCalls": 10}}`})
	if code, _, errOut := ajar(t, removed, nil, "run"); code != 1 || !strings.Contains(errOut, "removed in ajar v0.3.0") {
		t.Errorf("a removed ajar.json field: exit %d, stderr %q", code, errOut)
	}
}

// A test that poisons its sandbox fails, and the file's later tests run in a
// rebuilt sandbox.
func TestTestRecoversFromPoison(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{
		"ajar.json": `{"limits": {"deadlineMs": 100}}`,
		"p.test.js": `import { test, assert, advance } from "ajar:test";
let runs = 0;
test("spins", () => { for (;;) {} });
test("fresh module state", () => { runs++; assert(runs === 1, "module state survived the poisoning"); });
test("advance rejects a negative step", async () => {
  try { await advance(-1); } catch (e) { assert(e instanceof RangeError); return; }
  assert(false, "advance(-1) did not throw");
});
`,
	})
	code, out, _ := ajar(t, dir, nil, "test")
	t.Logf("ajar test:\n%s", out)
	if code != 1 || !strings.Contains(out, "spins") || !strings.Contains(out, "2 passed, 1 failed") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestUsage(t *testing.T) {
	leakcheck.Check(t)
	dir := t.TempDir()
	for _, args := range [][]string{{}, {"nonsense"}, {"run", "a.js", "b.js"}, {"check", "x"}, {"types", "extra"}} {
		if code, _, _ := ajar(t, dir, nil, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code, out, _ := ajar(t, dir, nil, "test"); code != 0 || !strings.Contains(out, "no test files") {
		t.Errorf("test with no files: exit %d, %q", code, out)
	}
}
