// SPDX-License-Identifier: MIT

package cli_test

import (
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
)

func TestRunCallsTheEntryFunction(t *testing.T) {
	leakcheck.Check(t)
	echo := `export function %s(args) { console.log(JSON.stringify(args)); }`
	files := map[string]string{
		"main.js":    strings.Replace(echo, "%s", "main", 1),
		"handler.js": strings.Replace(echo, "%s", "handler", 1) + "\n" + strings.Replace(echo, "%s", "other", 1),
		"plain.js":   `console.log("no main");`,
		"value.js":   `export const main = 7; console.log("main is not a function");`,
	}
	dir := sbtest.WriteDir(t, files)
	configured := sbtest.WriteDir(t, map[string]string{
		"ajar.json":  `{"entry": "handler.js", "run": {"export": "handler"}}`,
		"handler.js": files["handler.js"],
	})
	cases := []struct {
		name string
		dir  string
		args []string
		code int
		out  string
	}{
		{"default main with args", dir, []string{"run", "--", "--arg1", "foo", "-f", "some other", "input"}, 0, `["--arg1","foo","-f","some other","input"]` + "\n"},
		{"default main without args", dir, []string{"run", "main.js"}, 0, "[]\n"},
		{"no main", dir, []string{"run", "plain.js", "--", "x"}, 0, "no main\n"},
		{"main is not a function", dir, []string{"run", "value.js"}, 0, "main is not a function\n"},
		{"configured export", configured, []string{"run", "--", "a"}, 0, `["a"]` + "\n"},
		{"-export wins over the config", configured, []string{"run", "-export", "other", "--", "b"}, 0, `["b"]` + "\n"},
		{"-export with an entry", dir, []string{"run", "-export", "handler", "handler.js"}, 0, "[]\n"},
	}
	for _, c := range cases {
		code, out, errOut := ajar(t, c.dir, nil, c.args...)
		if code != c.code || out != c.out {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit %d, stdout %q", c.name, code, out, errOut, c.code, c.out)
		}
	}
}

func TestRunRefusesAMissingExplicitExport(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{
		"main.js":  `export function main() { console.log("main ran"); } export const notFn = 1;`,
		"other.js": `export function main() { console.log("main ran"); }`,
	})
	configured := sbtest.WriteDir(t, map[string]string{
		"ajar.json": `{"run": {"export": "handler"}}`,
		"main.js":   `export function main() { console.log("main ran"); }`,
	})
	for _, c := range []struct {
		dir  string
		args []string
		name string
	}{
		{dir, []string{"run", "-export", "handler"}, "handler"},
		{dir, []string{"run", "-export", "notFn"}, "notFn"},
		{configured, []string{"run"}, "handler"},
	} {
		code, out, errOut := ajar(t, c.dir, nil, c.args...)
		if code != 2 || strings.Contains(out, "main ran") || !strings.Contains(errOut, `no exported function "`+c.name+`"`) {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit 2 naming %q", c.args, code, out, errOut, c.name)
		}
	}
}

func TestRunEntryFunctionOutcomes(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{
		"ajar.json": `{"limits": {"deadlineMs": 50}}`,
		"rejects.js": `export async function main() {
			await new Promise((resolve) => setTimeout(resolve, 1));
			throw new RangeError("main failed");
		}`,
		"throws.js": `export function main() { throw new TypeError("main threw"); }`,
		"status.js": `export async function main() { return 3; }`,
		"big.js":    `export function main() { return 300; }`,
		"returns.js": `export function main() {
			setTimeout(() => console.log("timer after main"), 120);
			console.log("main returned");
		}`,
		"tla.js": `await new Promise((resolve) => setTimeout(resolve, 1));
		export async function main() {
			await new Promise((resolve) => setTimeout(resolve, 150));
			console.log("main ran after the top-level await");
		}`,
		"long.js": `export async function main() {
			await new Promise((resolve) => setTimeout(resolve, 150));
			console.log("outlived the deadline");
			return 0;
		}`,
	})
	cases := []struct {
		entry string
		code  int
		out   string
		err   string
	}{
		{"rejects.js", 1, "", "RangeError: main failed"},
		{"throws.js", 1, "", "TypeError: main threw"},
		{"status.js", 3, "", "exit 3 · idle · "},
		{"big.js", 0, "", "exit 0 · idle · "},
		{"returns.js", 0, "main returned\ntimer after main\n", "exit 0 · idle · "},
		{"long.js", 0, "outlived the deadline\n", "exit 0 · idle · "},
		{"tla.js", 0, "main ran after the top-level await\n", "exit 0 · idle · "},
	}
	for _, c := range cases {
		code, out, errOut := ajar(t, dir, nil, "run", c.entry)
		if code != c.code || out != c.out || !strings.Contains(errOut, c.err) {
			t.Errorf("run %s: exit %d, stdout %q, stderr %q; want exit %d, stdout %q, stderr with %q", c.entry, code, out, errOut, c.code, c.out, c.err)
		}
	}
}
