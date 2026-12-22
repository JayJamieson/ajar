// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// A script using setTimeout and promises runs to completion under Run.
func TestTimersAndPromisesUnderRun(t *testing.T) {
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
	start := time.Now() // main's timers start while the module loads
	mustLoad(t, sb, "main.js")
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

// With the fake clock, Advance(10 * time.Second) fires a 10-second
// interval exactly once per step, in order.
func TestFakeClockInterval(t *testing.T) {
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

// Close during a pending timer returns without leaking goroutines.
func TestCloseDuringPendingTimer(t *testing.T) {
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
}
