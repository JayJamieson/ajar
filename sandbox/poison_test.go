// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// while(true){} is stopped at the deadline, Poisoned() is true, every
// later call fails fast with ErrPoisoned, and a new sandbox from the same
// config runs the next call.
func TestDeadlinePoisonReplace(t *testing.T) {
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

// A JS exception comes back as *ScriptError with message and stack,
// and the sandbox stays usable.
func TestScriptErrorKeepsSandboxUsable(t *testing.T) {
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
