// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

func TestStalledPromise(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export async function hang() { await new Promise(() => {}); }
		export function ok() { return 1; }
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir)})
	mustLoad(t, sb, "main.js")
	if _, err := sb.Call(testContext(t), "hang"); !errors.Is(err, sandbox.ErrStalled) {
		t.Fatalf("hang: err = %v, want ErrStalled", err)
	}
	if sb.Poisoned() {
		t.Fatal("a stalled call poisoned the sandbox")
	}
	if got := call(t, sb, "ok"); got != "1" {
		t.Fatalf("ok() = %s", got)
	}
}

func TestDeadlineVariants(t *testing.T) {
	dir := writeDir(t, map[string]string{"main.js": `
		export async function sleepy() { await new Promise((r) => setTimeout(r, 3_600_000)); }
		export function spin() { for (;;) {} }
	`, "pending.js": `
		setTimeout(() => {}, 3_600_000);
		export const ok = () => 1;
	`})
	t.Run("while awaiting a timer", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Limits: limits.Call{Deadline: 50 * time.Millisecond}})
		mustLoad(t, sb, "main.js")
		if _, err := sb.Call(testContext(t), "sleepy"); !errors.Is(err, sandbox.ErrDeadline) {
			t.Fatalf("err = %v, want ErrDeadline", err)
		}
		if !sb.Poisoned() {
			t.Fatal("not poisoned")
		}
	})
	t.Run("context deadline without a limit", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir)})
		mustLoad(t, sb, "main.js")
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := sb.Call(ctx, "spin"); !errors.Is(err, sandbox.ErrDeadline) || !errors.Is(err, sandbox.ErrPoisoned) {
			t.Fatalf("err = %v, want ErrDeadline", err)
		}
	})
	t.Run("Run ended by its context stays usable", func(t *testing.T) {
		leakcheck.Check(t)
		clk := clock.NewFake(time.Unix(0, 0))
		sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Clock: clk})
		mustLoad(t, sb, "pending.js")
		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() { errc <- sb.Run(ctx) }()
		waitFor(t, "Run to block on the hour timer", func() bool { return clk.Timers() == 1 })
		cancel()
		if err := <-errc; !errors.Is(err, context.Canceled) {
			t.Fatalf("Run: err = %v, want context.Canceled", err)
		}
		if sb.Poisoned() {
			t.Fatal("Run's own context ending poisoned the sandbox")
		}
		if got := call(t, sb, "ok"); got != "1" {
			t.Fatalf("ok() after Run = %s", got)
		}
	})
	t.Run("Close stops a running call", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir)})
		mustLoad(t, sb, "main.js")
		errc := make(chan error, 1)
		go func() { _, err := sb.Call(context.Background(), "spin"); errc <- err }()
		time.Sleep(20 * time.Millisecond)
		sb.Close()
		if err := <-errc; !errors.Is(err, sandbox.ErrClosed) {
			t.Fatalf("err = %v, want ErrClosed", err)
		}
	})
}

func TestImports(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{
		"main.js": `
			import { twice } from "./lib/math.js";
			import config from "./config.json" with { type: "json" };
			export function run() { return { v: twice(config.base), name: config.name }; }
			export async function dynamic(spec) {
				try { await import(spec); return "loaded"; } catch (e) { return e.message; }
			}
		`,
		"lib/math.js": `import { one } from "../one.js"; export const twice = (x) => 2 * x + one - 1;`,
		"one.js":      `export const one = 1;`,
		"config.json": `{"base": 21, "name": "cfg"}`,
		"syntax.js":   `export const = ;`,
		"noext":       `export {}`,
		"throws.js":   `throw new Error("at load");`,
	})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir)})
	mustLoad(t, sb, "main.js")
	if got := call(t, sb, "run"); got != `{"v":42,"name":"cfg"}` {
		t.Fatalf("run() = %s", got)
	}
	for spec, want := range map[string]string{
		"./lib/../one.js": "loaded",
		"../outside.js":   "escapes the source root",
		"/etc/passwd":     "absolute import",
		"app:thing":       `no host module`,
		"./noext":         "no extension",
		"./missing.js":    "no such file",
	} {
		if got := call(t, sb, "dynamic", spec); !strings.Contains(got, want) {
			t.Errorf("import(%q) = %s, want %q", spec, got, want)
		}
	}

	err := sb.Load(testContext(t), "syntax.js")
	if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || se.Name != "SyntaxError" || !strings.Contains(se.Stack, "syntax.js:1") {
		t.Errorf("Load(syntax.js): err = %#v", err)
	}
	err = sb.Load(testContext(t), "throws.js")
	if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || se.Message != "at load" {
		t.Errorf("Load(throws.js): err = %v", err)
	}
	if sb.Poisoned() {
		t.Fatal("failed loads poisoned the sandbox")
	}
}

func TestCompileCacheShared(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{
		"main.js": `import { v } from "./lib.js"; export const get = () => v;`,
		"lib.js":  `export const v = 1;`,
	})
	cache := sandbox.NewCache()
	cfg := sandbox.Config{Source: source.Dir(dir), Cache: cache}
	for i := range 2 {
		sb := newSandbox(t, cfg)
		mustLoad(t, sb, "main.js")
		if got := call(t, sb, "get"); got != "1" {
			t.Fatalf("sandbox %d: get() = %s", i, got)
		}
	}
	if cache.Len() != 2 {
		t.Fatalf("cache holds %d modules after two sandboxes, want 2", cache.Len())
	}
	if err := os.WriteFile(filepath.Join(dir, "lib.js"), []byte(`export const v = 2;`), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := newSandbox(t, cfg)
	mustLoad(t, sb, "main.js")
	if got := call(t, sb, "get"); got != "2" {
		t.Fatalf("after editing lib.js: get() = %s", got)
	}
	if cache.Len() != 3 {
		t.Fatalf("cache holds %d modules, want 3 (new version of lib.js)", cache.Len())
	}
}

func TestCallDuringRunAndConcurrency(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		let count = 0;
		export const log = [];
		setTimeout(() => log.push("timer"), 300);
		export function inc() { return ++count; }
		export function mark() { log.push("call"); return log.length; }
		export function get() { return { count, log }; }
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir)})
	mustLoad(t, sb, "main.js")
	runErr := make(chan error, 1)
	go func() { runErr <- sb.Run(testContext(t)) }()
	time.Sleep(20 * time.Millisecond)
	if got := call(t, sb, "mark"); got != "1" {
		t.Fatalf("mark() during Run = %s, want 1 (served before the timer)", got)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				if _, err := sb.Call(context.Background(), "inc"); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if err := <-runErr; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := call(t, sb, "get"); got != `{"count":400,"log":["call","timer"]}` {
		t.Fatalf("get() = %s", got)
	}
}

func TestHostPanicPoisons(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `export function go() { try { boom(); } catch { return "caught"; } }`})
	install := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "boom", vm.FuncOf("boom", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			panic("host bug")
		}))
	})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{install}})
	mustLoad(t, sb, "main.js")
	_, err := sb.Call(testContext(t), "go")
	if !errors.Is(err, sandbox.ErrPoisoned) || !strings.Contains(err.Error(), "host bug") {
		t.Fatalf("err = %v, want ErrPoisoned mentioning the panic", err)
	}
	if !sb.Poisoned() {
		t.Fatal("not poisoned")
	}
}

func TestInstallerErrorFailsNew(t *testing.T) {
	leakcheck.Check(t)
	bad := sandbox.InstallerFunc(func(sandbox.Host) error { return errors.New("no") })
	if _, err := sandbox.New(sandbox.Config{Globals: []sandbox.Installer{bad}}); err == nil || !strings.Contains(err.Error(), "no") {
		t.Fatalf("New: err = %v", err)
	}
}

func TestUncaughtErrors(t *testing.T) {
	dir := writeDir(t, map[string]string{
		"timer.js":  `setTimeout(() => { throw new Error("in timer"); }, 1); setTimeout(() => {}, 50);`,
		"reject.js": `Promise.reject(new Error("nobody listens")); export const x = 1;`,
	})
	t.Run("timer exception ends Run", func(t *testing.T) {
		leakcheck.Check(t)
		logs := &logBuf{}
		sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Log: logs.logger()})
		mustLoad(t, sb, "timer.js")
		err := sb.Run(testContext(t))
		if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || se.Message != "in timer" {
			t.Fatalf("Run: err = %v", err)
		}
		if !strings.Contains(logs.String(), "uncaught exception in timer") {
			t.Errorf("not logged:\n%s", logs)
		}
		if sb.Poisoned() {
			t.Fatal("an uncaught exception poisoned the sandbox")
		}
	})
	t.Run("unhandled rejection is logged", func(t *testing.T) {
		leakcheck.Check(t)
		logs := &logBuf{}
		sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Log: logs.logger()})
		mustLoad(t, sb, "reject.js")
		if !strings.Contains(logs.String(), `uncaught promise rejection`) || !strings.Contains(logs.String(), "nobody listens") {
			t.Errorf("not logged:\n%s", logs)
		}
	})
}

// TestStoppedWhileReportingARejection ends a request's context from a getter
// that reporting an unhandled rejection runs. The stopped VM is unusable, so
// the request must fail with the sandbox poisoned by that context's cause.
func TestStoppedWhileReportingARejection(t *testing.T) {
	errStop := errors.New("stopped by a getter")
	var stop context.CancelCauseFunc
	stopper := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "stop", vm.FuncOf("stop", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			stop(errStop)
			return ekuma.Undefined(), nil
		}))
	})
	dir := writeDir(t, map[string]string{"main.js": `
		const reason = () => ({ get name() { stop(); return "E"; }, message: "m" });
		export function later() { setTimeout(() => { Promise.reject(reason()); }, 5); }
		export async function now() { Promise.reject(reason()); await null; return 1; }
	`})
	for _, tc := range []struct {
		name string
		do   func(ctx context.Context, sb sandbox.Sandbox) error
	}{
		{"Run", func(ctx context.Context, sb sandbox.Sandbox) error {
			if _, err := sb.Call(testContext(t), "later"); err != nil {
				return err
			}
			return sb.Run(ctx)
		}},
		{"Call", func(ctx context.Context, sb sandbox.Sandbox) error {
			_, err := sb.Call(ctx, "now")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leakcheck.Check(t)
			sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{platform.Timers(), stopper}})
			mustLoad(t, sb, "main.js")
			ctx, cancel := context.WithCancelCause(testContext(t))
			defer cancel(nil)
			stop = cancel
			if err := tc.do(ctx, sb); !errors.Is(err, sandbox.ErrPoisoned) || !errors.Is(err, errStop) {
				t.Fatalf("err = %v; want the sandbox poisoned by %v", err, errStop)
			}
		})
	}
}

func TestCallArgumentsAndResults(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export function echo(...args) { return args; }
		export function nothing() {}
		export async function later(x) { await null; return x * 2; }
		export const notFn = 1;
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir)})
	ctx := testContext(t)
	if _, err := sb.Call(ctx, "echo"); err == nil || !strings.Contains(err.Error(), "before Load") {
		t.Fatalf("Call before Load: err = %v", err)
	}
	mustLoad(t, sb, "main.js")
	if got := call(t, sb, "echo", map[string]any{"a": []int{1, 2}}, "s", nil, true); got != `[{"a":[1,2]},"s",null,true]` {
		t.Errorf("echo = %s", got)
	}
	if got := call(t, sb, "nothing"); got != "null" {
		t.Errorf("undefined result = %s, want null", got)
	}
	if got := call(t, sb, "later", 21); got != "42" {
		t.Errorf("later(21) = %s", got)
	}
	if _, err := sb.Call(ctx, "notFn"); err == nil || !strings.Contains(err.Error(), "no exported function") {
		t.Errorf("notFn: err = %v", err)
	}
	if _, err := sb.Call(ctx, "echo", []byte("{bad json")); !isScriptErrorNamed(err, "SyntaxError") {
		t.Errorf("bad JSON argument: err = %v", err)
	}
}

func isScriptErrorNamed(err error, name string) bool {
	se, ok := errors.AsType[*sandbox.ScriptError](err)
	return ok && se.Name == name
}

func TestInjectedClockAndRand(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export function sample() { return { now: Date.now(), r: [Math.random(), Math.random()] }; }
	`})
	run := func(r any) string {
		cfg := sandbox.Config{Source: source.Dir(dir), Clock: clock.NewFake(time.UnixMilli(1234))}
		if r != nil {
			cfg.Rand = r.(interface{ Read([]byte) (int, error) })
		}
		sb := newSandbox(t, cfg)
		mustLoad(t, sb, "main.js")
		return call(t, sb, "sample")
	}
	a := run(rand.NewChaCha8([32]byte{1}))
	b := run(rand.NewChaCha8([32]byte{1}))
	c := run(strings.NewReader(strings.Repeat("abcdefgh", 2)))
	d := run(strings.NewReader(strings.Repeat("abcdefgh", 2)))
	if a != b || c != d {
		t.Fatalf("same seed, different runs:\n%s\n%s\n%s\n%s", a, b, c, d)
	}
	if a == c || !strings.HasPrefix(a, `{"now":1234,`) {
		t.Fatalf("unexpected samples: %s %s", a, c)
	}
	if run(nil) == run(nil) {
		t.Fatal("default crypto/rand produced identical samples")
	}
}

func TestBusyIntervalDoesNotStarveRequests(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		let ticks = 0;
		// Each callback outlasts the interval, so a timer is always due.
		setInterval(() => { const end = Date.now() + 3; while (Date.now() < end) {} ticks++; }, 1);
		export function ticked() { return ticks; }
		export function thrown() { throw "plain"; }
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir)})
	mustLoad(t, sb, "main.js")
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- sb.Run(ctx) }()
	time.Sleep(20 * time.Millisecond)
	done := make(chan string, 1)
	go func() {
		out, err := sb.Call(context.Background(), "ticked")
		if err != nil {
			t.Error(err)
		}
		done <- string(out)
	}()
	select {
	case got := <-done:
		if got == "0" {
			t.Errorf("ticked() = 0; Run never fired the interval")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a Call made during a busy Run was never served")
	}
	_, err := sb.Call(context.Background(), "thrown")
	if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || !strings.Contains(se.Message, "plain") {
		t.Errorf("throw of a string: err = %#v", err)
	}
	cancel()
	if err := <-runErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
}

func TestBareSandboxHasNoPlatformGlobals(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export function probe() {
			return ["console", "setTimeout", "setInterval", "clearTimeout", "queueMicrotask", "Intl"]
				.map((k) => k + ":" + typeof globalThis[k]).join(" ");
		}
	`})
	sb, err := sandbox.New(sandbox.Config{Source: source.Dir(dir)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	mustLoad(t, sb, "main.js")
	want := `"console:undefined setTimeout:undefined setInterval:undefined clearTimeout:undefined queueMicrotask:undefined Intl:undefined"`
	if got := call(t, sb, "probe"); got != want {
		t.Fatalf("probe() = %s\nwant      %s", got, want)
	}
}

func TestCallBridgeBytesLimit(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export function echo(x) { return x; }
		export function big() { return "x".repeat(100); }
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Limits: limits.Call{MaxBridgeBytes: 50}})
	mustLoad(t, sb, "main.js")
	ctx := testContext(t)
	isLimit := func(err error) bool {
		e, ok := errors.AsType[*limits.Error](err)
		return ok && e.Limit == limits.BridgeBytes
	}
	if got := call(t, sb, "echo", "small"); got != `"small"` {
		t.Fatalf("echo = %s", got)
	}
	if _, err := sb.Call(ctx, "echo", jsonArgs(t, strings.Repeat("y", 60))...); !isLimit(err) {
		t.Fatalf("large argument: err = %v", err)
	}
	if _, err := sb.Call(ctx, "big"); !isLimit(err) {
		t.Fatalf("large result: err = %v", err)
	}
	if sb.Poisoned() {
		t.Fatal("a limit poisoned the sandbox")
	}
	if got := call(t, sb, "echo", "again"); got != `"again"` {
		t.Fatalf("each call gets a fresh budget: echo = %s", got)
	}
}
