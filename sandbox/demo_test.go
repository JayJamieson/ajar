// SPDX-License-Identifier: MIT

package sandbox_test

// The five M0 demo criteria from docs/M0.md, one test each.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// Demo 1: a script using setTimeout and promises runs to completion under Run.
func TestDemo1TimersAndPromisesUnderRun(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
		const log = [];
		async function main() {
			log.push("start");
			await sleep(20);
			log.push("slept 20ms");
			await Promise.all([
				sleep(10).then(() => log.push("10ms")),
				sleep(5).then(() => log.push("5ms")),
			]);
			queueMicrotask(() => log.push("microtask"));
			setTimeout((a, b) => log.push("args " + a + b), 0, "x", "y");
			await sleep(1);
			console.log("finished with", log.length, "entries");
		}
		main();
		export function result() { return log; }
	`})
	logs := &logBuf{}
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Log: logs.logger(), Name: "demo1"})
	mustLoad(t, sb, "main.js")

	start := time.Now()
	if err := sb.Run(testContext(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if el := time.Since(start); el < 30*time.Millisecond {
		t.Errorf("Run returned after %v; the timers need at least 31ms", el)
	}
	want := `["start","slept 20ms","5ms","10ms","microtask","args xy"]`
	if got := call(t, sb, "result"); got != want {
		t.Errorf("result = %s\nwant      %s", got, want)
	}
	if !strings.Contains(logs.String(), `level=INFO msg="finished with 6 entries" sandbox=demo1`) {
		t.Errorf("console.log record missing:\n%s", logs)
	}
}

// Demo 2: with the fake clock, Advance(10 * time.Second) fires a 10-second
// interval exactly once per step, in order.
func TestDemo2FakeClockInterval(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		const start = Date.now();
		const fired = [];
		let n = 0;
		setInterval(() => fired.push({ n: ++n, at: Date.now() - start }), 10_000);
		export function ticks() { return fired; }
	`})
	clk := clock.NewFake(time.Unix(1_700_000_000, 0))
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Clock: clk})
	mustLoad(t, sb, "main.js")

	if got := call(t, sb, "ticks"); got != "[]" {
		t.Fatalf("before advancing: %s", got)
	}
	clk.Advance(10*time.Second - time.Millisecond)
	if got := call(t, sb, "ticks"); got != "[]" {
		t.Fatalf("at 9.999s: %s", got)
	}
	clk.Advance(time.Millisecond)
	var want []string
	for step := 1; step <= 6; step++ {
		if step > 1 {
			clk.Advance(10 * time.Second)
		}
		want = append(want, fmt.Sprintf(`{"n":%d,"at":%d}`, step, step*10_000))
		if got := call(t, sb, "ticks"); got != "["+strings.Join(want, ",")+"]" {
			t.Fatalf("step %d: ticks = %s\nwant           [%s]", step, got, strings.Join(want, ","))
		}
	}
}

// Demo 3: while(true){} is stopped at the deadline, Poisoned() is true, every
// later call fails fast with ErrPoisoned, and a new sandbox from the same
// config runs the next call.
func TestDemo3DeadlinePoisonReplace(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export function spin() { while (true) {} }
		export function ok(x) { return { ok: x }; }
	`})
	cfg := sandbox.Config{Source: source.Dir(dir), Limits: limits.Call{Deadline: 100 * time.Millisecond}}
	sb := newSandbox(t, cfg)
	mustLoad(t, sb, "main.js")
	ctx := testContext(t)

	start := time.Now()
	_, err := sb.Call(ctx, "spin")
	el := time.Since(start)
	if !errors.Is(err, sandbox.ErrDeadline) || !errors.Is(err, sandbox.ErrPoisoned) {
		t.Fatalf("spin: err = %v, want ErrDeadline and ErrPoisoned", err)
	}
	if el < 100*time.Millisecond || el > 2*time.Second {
		t.Errorf("spin stopped after %v, want about 100ms", el)
	}
	if !sb.Poisoned() {
		t.Fatal("Poisoned() = false after the deadline")
	}

	later := map[string]func() error{
		"Call": func() error { _, err := sb.Call(ctx, "ok", []byte("1")); return err },
		"Load": func() error { return sb.Load(ctx, "main.js") },
		"Run":  func() error { return sb.Run(ctx) },
	}
	for name, f := range later {
		start := time.Now()
		err := f()
		if !errors.Is(err, sandbox.ErrPoisoned) {
			t.Errorf("%s after poisoning: err = %v, want ErrPoisoned", name, err)
		}
		if el := time.Since(start); el > 50*time.Millisecond {
			t.Errorf("%s after poisoning took %v, want fail-fast", name, el)
		}
	}

	replacement := newSandbox(t, cfg)
	mustLoad(t, replacement, "main.js")
	if got := call(t, replacement, "ok", 1); got != `{"ok":1}` {
		t.Errorf("replacement ok(1) = %s", got)
	}
}

// Demo 4: a JS exception comes back as *ScriptError with message and stack,
// and the sandbox stays usable.
func TestDemo4ScriptErrorKeepsSandboxUsable(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		function check(x) {
			if (x < 0) throw new RangeError("negative: " + x);
			return x;
		}
		// Not a tail call: Ekuma implements proper tail calls in strict code,
		// so "return check(x)" would drop fail's frame from the stack.
		export function fail(x) { const v = check(x); return v; }
		export async function failLater() { await null; throw new TypeError("later"); }
		export function ok() { return "fine"; }
	`})
	logs := &logBuf{}
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Log: logs.logger()})
	mustLoad(t, sb, "main.js")
	ctx := testContext(t)

	_, err := sb.Call(ctx, "fail", []byte("-1"))
	se, ok := errors.AsType[*sandbox.ScriptError](err)
	if !ok {
		t.Fatalf("fail(-1): err = %#v, want *ScriptError", err)
	}
	if se.Name != "RangeError" || se.Message != "negative: -1" {
		t.Errorf("ScriptError = %q %q", se.Name, se.Message)
	}
	for _, want := range []string{"RangeError: negative: -1", "at check (main.js:", "at fail (main.js:"} {
		if !strings.Contains(se.Stack, want) {
			t.Errorf("stack lacks %q:\n%s", want, se.Stack)
		}
	}
	if sb.Poisoned() {
		t.Fatal("a JS exception poisoned the sandbox")
	}
	if got := call(t, sb, "ok"); got != `"fine"` {
		t.Errorf("ok() after the exception = %s", got)
	}

	_, err = sb.Call(ctx, "failLater")
	if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || se.Name != "TypeError" || se.Message != "later" {
		t.Errorf("failLater: err = %v, want a TypeError ScriptError", err)
	}
	if got := call(t, sb, "ok"); got != `"fine"` {
		t.Errorf("ok() after the rejection = %s", got)
	}
	if strings.Contains(logs.String(), "uncaught") {
		t.Errorf("a rejection returned to Go was also logged as unhandled:\n%s", logs)
	}
}

// Demo 5: Close during a pending timer returns without leaking goroutines.
func TestDemo5CloseDuringPendingTimer(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		setTimeout(() => {}, 3_600_000);
		export async function wait() { await new Promise((r) => setTimeout(r, 3_600_000)); }
	`})
	clk := clock.NewFake(time.Unix(0, 0))
	sb, err := sandbox.New(sandbox.Config{Source: source.Dir(dir), Clock: clk, Globals: []sandbox.Installer{platform.Core()}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := testContext(t)
	if err := sb.Load(ctx, "main.js"); err != nil {
		t.Fatal(err)
	}

	runErr := make(chan error, 1)
	go func() { runErr <- sb.Run(ctx) }()
	waitFor(t, "Run to block on the hour timer", func() bool { return clk.Timers() == 1 })
	callErr := make(chan error, 1)
	go func() { _, err := sb.Call(ctx, "wait"); callErr <- err }()
	waitFor(t, "the Call inside Run to block on its timer", func() bool { return clk.Timers() == 2 })

	closed := make(chan struct{})
	go func() { sb.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if err := <-runErr; !errors.Is(err, sandbox.ErrClosed) {
		t.Errorf("Run: err = %v, want ErrClosed", err)
	}
	if err := <-callErr; !errors.Is(err, sandbox.ErrClosed) {
		t.Errorf("Call: err = %v, want ErrClosed", err)
	}
	if err := sb.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := sb.Call(context.Background(), "wait"); !errors.Is(err, sandbox.ErrClosed) {
		t.Errorf("Call after Close: err = %v, want ErrClosed", err)
	}
	if clk.Timers() != 0 {
		t.Errorf("%d fake-clock timers still registered after Close", clk.Timers())
	}
	// leakcheck verifies on cleanup that the owner goroutine and every other
	// goroutine started by this test have exited.
}
