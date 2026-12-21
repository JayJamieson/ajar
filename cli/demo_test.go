// SPDX-License-Identifier: MIT

package cli_test

// The M3 demo criteria from docs/M3.md.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/cli"
	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/internal/tsctest"
)

// ajar runs the CLI in dir and returns its exit status, stdout and stderr.
func ajar(t *testing.T, dir string, opts []cli.Option, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Run(sbtest.Context(t), append([]string{"-C", dir}, args...), &stdout, &stderr, opts...)
	return code, stdout.String(), stderr.String()
}

const timersTest = `import { test, advance, assertEqual } from "ajar:test";
import * as go from "ajar:go";

test("interval fires every 10s", async () => {
  /** @type {number[]} */
  const fired = [];
  const id = setInterval(() => fired.push(performance.now()), 10_000);
  await advance(60_000);
  clearInterval(id);
  assertEqual(fired, [10_000, 20_000, 30_000, 40_000, 50_000, 60_000]);
});

test("channel send wakes receiver", async () => {
  const ch = go.chan();
  const got = ch.recv();
  await ch.send("hello");
  assertEqual(await got, { value: "hello", ok: true });
});
`

// Demo 1: ajar test advances a fake clock to fire a 10-second interval.
func TestDemo1TestFiresInterval(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"timers.test.js": timersTest})
	code, out, errOut := ajar(t, dir, nil, "test")
	t.Logf("ajar test:\n%s", out)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	for _, want := range []string{
		"timers.test.js",
		"interval fires every 10s     ok  (clock advanced 60s)",
		"channel send wakes receiver  ok",
		"2 passed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q", want)
		}
	}

	if err := os.WriteFile(filepath.Join(dir, "broken.test.js"), []byte(`import { test, assertEqual } from "ajar:test";
test("one is two", () => assertEqual(1, 2, "arithmetic"));
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ = ajar(t, dir, nil, "test")
	t.Logf("ajar test with a failing file:\n%s", out)
	if code != 1 || !strings.Contains(out, "AssertionError: arithmetic: expected 2, got 1") || !strings.Contains(out, "2 passed, 1 failed") {
		t.Fatalf("exit %d, want 1 with the assertion message:\n%s", code, out)
	}
}

// The design's examples, in the form the Contracts allow. The tick loop's
// spawn takes one argument, because a host function takes one.
var examples = map[string]string{
	"crawl.js": `// @ts-check
import * as go from "ajar:go";
import { fetchPage } from "app:pages";

/** @param {string[]} urls */
export async function crawl(urls) {
  const jobs = go.chan({ cap: 16 });
  const results = go.map();
  const gate = go.semaphore(4);

  async function worker() {
    for await (const url of jobs) {
      const release = await gate.acquire();
      try { results.set(url, await fetchPage({ url })); }
      finally { release(); }
    }
  }

  const workers = Array.from({ length: 8 }, worker);
  for (const url of urls) await jobs.send(url);
  jobs.close();
  await Promise.all(workers);
  return results.size;
}
`,
	"onsave.js": `// @ts-check
import { inbox } from "ajar:go/granted";

/** @param {{ id: number }} doc */
export async function onSave(doc) {
  await inbox.send({ kind: "saved", id: doc.id });
}
`,
	"geo.js": `// @ts-check
import { distance } from "app:geo";

/** @param {import("app:geo").Point} a @param {import("app:geo").Point} b */
export async function far(a, b) {
  return (await distance({ A: a, B: b })) > 1000;
}
`,
	"game/main.js": `// @ts-check
import { spawn } from "game:world";

let wave = 0;
export function update() {
  if (performance.now() > (wave + 1) * 5000) spawn({ kind: "slime", x: Math.floor(Math.random() * 10), wave: ++wave });
}
`,
	"timers.test.js": "// @ts-check\n" + timersTest,
}

type Point struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}
type DistanceArgs struct{ A, B Point }
type spawnArgs struct {
	Kind string `json:"kind"`
	X    int    `json:"x"`
	Wave int    `json:"wave"`
}
type page struct {
	URL string `json:"url"`
}

// exampleCLI is a consumer's CLI with the examples' host modules and grant.
func exampleCLI() []cli.Option {
	geo := host.NewModule("app:geo").Func("distance", host.Fn(func(context.Context, DistanceArgs) (float64, error) { return 0, nil }))
	world := host.NewModule("game:world").Func("spawn", host.Fn(func(context.Context, spawnArgs) (struct{}, error) { return struct{}{}, nil }))
	pages := host.NewModule("app:pages").Func("fetchPage", host.Fn(func(context.Context, page) (string, error) { return "", nil }))
	type event struct {
		Kind string `json:"kind"`
		ID   int64  `json:"id"`
	}
	return []cli.Option{
		cli.WithModules(geo, world, pages),
		cli.WithGrants(map[string]any{"inbox": gostd.NewChan[event](256)}),
	}
}

// Demo 2: the output of ajar types type-checks the examples.
func TestDemo2TypesCheckExamples(t *testing.T) {
	tsc := tsctest.Find(t)
	dir := t.TempDir()
	code, out, errOut := ajar(t, dir, exampleCLI(), "types", "-o", "types")
	if code != 0 {
		t.Fatalf("ajar types: exit %d\n%s%s", code, out, errOut)
	}
	t.Logf("ajar types wrote:\n%s", out)
	files := map[string]string{}
	for name, body := range examples {
		files[name] = body
	}
	entries, err := os.ReadDir(filepath.Join(dir, "types"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		body, err := os.ReadFile(filepath.Join(dir, "types", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files["types/"+e.Name()] = string(body)
	}
	if len(entries) != 8 {
		t.Errorf("ajar types wrote %d files, want 8 (4 library, 1 granted, 3 host modules)", len(entries))
	}
	if out, err := tsctest.Check(t, tsc, files); err != nil {
		t.Fatalf("tsc rejected the examples: %v\n%s", err, out)
	}
	for _, c := range []struct{ file, from, what string }{
		{"game/main.js", `kind: "slime"`, "spawn's kind"},
		{"onsave.js", `kind: "saved"`, "inbox's event kind"},
	} {
		files[c.file] = strings.Replace(examples[c.file], c.from, `kind: 7`, 1)
		if files[c.file] == examples[c.file] {
			t.Fatalf("%s changed; update the broken copy", c.file)
		}
		if out, err := tsctest.Check(t, tsc, files); err == nil || !strings.Contains(out, c.file) {
			t.Fatalf("tsc accepted a number for %s: %v\n%s", c.what, err, out)
		}
		files[c.file] = examples[c.file]
	}
}

// The examples also run: ajar check resolves every import, and the
// worker pool returns its count through ajar call.
func TestExamplesRun(t *testing.T) {
	leakcheck.Check(t)
	files := map[string]string{"ajar.json": `{"entry": "crawl.js"}`}
	for name, body := range examples {
		files[name] = body
	}
	dir := sbtest.WriteDir(t, files)
	if code, out, errOut := ajar(t, dir, exampleCLI(), "check"); code != 0 {
		t.Fatalf("ajar check: exit %d\n%s%s", code, out, errOut)
	}
	code, out, errOut := ajar(t, dir, exampleCLI(), "call", "crawl.js", "crawl", `[["a", "b", "c"]]`)
	if code != 0 || out != "3\n" {
		t.Fatalf("ajar call crawl: exit %d, stdout %q\n%s", code, out, errOut)
	}
}
