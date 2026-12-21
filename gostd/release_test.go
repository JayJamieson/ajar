// SPDX-License-Identifier: MIT

package gostd_test

// Regression tests for release paths that an adversarial review broke.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
)

// A select waiting only on { after } ends with the sandbox, on Close and on
// poisoning, instead of holding either until its timer fires.
func TestSelectAfterEndsWithSandbox(t *testing.T) {
	leakcheck.Check(t)
	script := `
		export function wait() { go.select([{ after: 3_600_000 }]); }
		export function spin() { for (;;) {} }
	`
	sb := newGo(t, gostd.Options{}, script)
	sbtest.Call(t, sb, "wait")
	start := time.Now()
	sb.Close()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Close took %v with a pending select on after", d)
	}

	sb = newGo(t, gostd.Options{}, script, func(c *sandbox.Config) { c.Limits = limits.Call{Deadline: 50 * time.Millisecond} })
	sbtest.Call(t, sb, "wait")
	start = time.Now()
	if _, err := sb.Call(sbtest.Context(t), "spin"); !errors.Is(err, sandbox.ErrDeadline) {
		t.Fatalf("spin: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the poisoning call took %v with a pending select on after", d)
	}
}

// A function given to once.do that throws something without a readable name
// or message still finishes the Once, so later callers do not wait forever.
func TestOnceThrowingOddValues(t *testing.T) {
	leakcheck.Check(t)
	once := gostd.NewOnce()
	sb := newGo(t, gostd.Options{Grant: map[string]any{"once": once}}, `
		import { once } from "ajar:go/granted";
		export async function run() {
			const local = go.once();
			const first = await name(() => local.do(() => { throw Object.create(null); }));
			const second = await name(() => local.do(() => 1));
			const trap = new Proxy({}, { getPrototypeOf() { throw new Error("trap"); } });
			const granted = await name(() => once.do(() => { throw trap; }));
			return [first, second, granted];
		}
	`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan string, 1)
	go func() { done <- sbtest.Call(t, sb, "run") }()
	select {
	case got := <-done:
		if got != `["undefined","Error","undefined"]` {
			t.Fatalf("run() = %s", got)
		}
	case <-ctx.Done():
		t.Fatal("a second once.do waited forever after the first threw an odd value")
	}
	if _, err := once.Do(ctx, nil); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Go's Do on the granted Once: %v; want the script's error at once", err)
	}
}

// Script code that replaces built-ins cannot make a native receive the wrong
// type and poison the sandbox.
func TestReplacedBuiltinsDoNotPoison(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{Limits: gostd.Limits{MaxBytes: 12}}, `
		export async function run() {
			const savedNumber = globalThis.Number, savedPush = Array.prototype.push;
			try {
				globalThis.Number = () => 5n;
				const timeout = await name(() => go.context().withTimeout(1).free());
				globalThis.Number = savedNumber;
				Array.prototype.push = function (x) { this[this.length + 1] = x; return this.length; };
				const c = go.chan({ cap: 1 });
				const sel = await name(() => go.select([{ recv: c }, { after: 1 }]));
				c.free();
				return [timeout, sel];
			} finally {
				globalThis.Number = savedNumber;
				Array.prototype.push = savedPush;
			}
		}
	`)
	expect(t, sb, map[string]string{"run": `["ok","ok"]`})
}

// A sandbox's unmatched WaitGroup adds are released when it closes, and a Go
// worker that later calls Done for one of them does not panic.
func TestWaitGroupDoneAfterRelease(t *testing.T) {
	leakcheck.Check(t)
	wg := gostd.NewWaitGroup()
	sb := newGo(t, gostd.Options{Grant: map[string]any{"wg": wg}}, `
		import { wg } from "ajar:go/granted";
		export function hand() { wg.add(1); }
	`)
	sbtest.Call(t, sb, "hand")
	sb.Close()
	if err := wg.Wait(sbtest.Context(t)); err != nil {
		t.Fatalf("Wait after the sandbox closed: %v", err)
	}
	wg.Done() // the Go worker the script handed the job to finishes it
	wg.Add(1)
	done := make(chan error, 1)
	go func() { done <- wg.Wait(context.Background()) }()
	select {
	case <-done:
		t.Fatal("the forgiven Done was applied to a new Add")
	case <-time.After(20 * time.Millisecond):
	}
	wg.Done()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A Go function given to Once.Do that returns no result gives JavaScript
// null, and one that panics still finishes the Once for other callers.
func TestOnceGoSide(t *testing.T) {
	leakcheck.Check(t)
	empty := gostd.NewOnce()
	if _, err := empty.Do(context.Background(), func() (json.RawMessage, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	sb := newGo(t, gostd.Options{Grant: map[string]any{"empty": empty}}, `
		import { empty } from "ajar:go/granted";
		export async function run() { return [await empty.do(() => 1)]; }
	`)
	expect(t, sb, map[string]string{"run": `[null]`})

	panicky := gostd.NewOnce()
	func() {
		defer func() { recover() }()
		panicky.Do(context.Background(), func() (json.RawMessage, error) { panic("boom") })
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := panicky.Do(ctx, nil); err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("Do after a panicking function: %v; want its panic as an error", err)
	}
}
