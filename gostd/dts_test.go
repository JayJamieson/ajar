// SPDX-License-Identifier: MIT

package gostd_test

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/internal/tsctest"
)

// The declarations name exactly what "ajar:go" exports at run time.
func TestDTSMatchesExports(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `export function names() { return Object.keys(go).sort(); }`)
	var runtime []string
	if err := json.Unmarshal([]byte(sbtest.Call(t, sb, "names")), &runtime); err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, m := range regexp.MustCompile(`export (?:function|class) (\w+)`).FindAllStringSubmatch(gostd.DTS(), -1) {
		if !slices.Contains(declared, m[1]) {
			declared = append(declared, m[1])
		}
	}
	slices.Sort(declared)
	if !slices.Equal(runtime, declared) {
		t.Fatalf("ajar:go exports %v\nbut DTS declares %v", runtime, declared)
	}
}

// surfaceJS uses most of the declared API under @ts-check.
const surfaceJS = `// @ts-check
import * as go from "ajar:go";

export async function surface() {
  const s = go.slice("int64");
  s.push(1n);
  /** @type {number | string | undefined} */
  const first = s.at(0);
  const m = go.indexed(go.map("string"));
  m.set("a", "b");
  const c = go.chan({ cap: 1, kind: "string" });
  await c.send("x");
  const r = await c.recv();
  if (r.ok) r.value.toUpperCase();
  const sel = await go.select([{ recv: c }, { after: 10 }]);
  const ctx = go.context().withTimeout(100);
  const mu = go.rwmutex();
  await mu.rLock({ ctx });
  mu.rUnlock();
  const n = await mu.with(async () => 1);
  const release = await go.semaphore(2).acquire(1);
  release();
  const wg = go.waitGroup();
  wg.add(1);
  wg.done();
  await wg.wait();
  using once = go.once();
  const v = await once.do(() => "x");
  return [first, m.a, sel.index, n, v.length, ctx.done instanceof Promise];
}
`

func TestDTSTypeChecks(t *testing.T) {
	tsc := tsctest.Find(t)
	type page struct {
		URL string `json:"url"`
	}
	pages := host.NewModule("app:pages").Func("fetchPage", host.Fn(func(context.Context, page) (string, error) { return "", nil }))
	dts := gostd.DTS() + "\n" + host.LibDTS() + "\n" + pages.DTS()
	// The design's example leaves urls untyped, which --strict rejects; the
	// checked copy says what it is.
	crawl := "// @ts-check\n" + strings.Replace(crawlJS, "export async function crawl", "/** @param {string[]} urls */\nexport async function crawl", 1)
	files := map[string]string{"modules.d.ts": dts, "crawl.js": crawl, "surface.js": surfaceJS}
	if out, err := tsctest.Check(t, tsc, files); err != nil {
		t.Fatalf("tsc rejected the examples: %v\n%s", err, out)
	}
	broken := strings.Replace(surfaceJS, `go.chan({ cap: 1, kind: "string" })`, `go.chan({ cap: "1", kind: "string" })`, 1)
	if broken == surfaceJS {
		t.Fatal("surfaceJS changed; update the broken copy")
	}
	files["surface.js"] = broken
	if out, err := tsctest.Check(t, tsc, files); err == nil || !strings.Contains(out, "surface.js") {
		t.Fatalf("tsc accepted a string capacity: %v\n%s", err, out)
	}
}
