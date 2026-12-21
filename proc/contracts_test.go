// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
)

// contracts are the sandbox contracts that a child must keep. Each runs on
// an in-process sandbox and on a child, so the two cannot drift.
var contracts = []struct {
	name string
	run  func(t *testing.T, newSandbox func(params) sandbox.Sandbox)
}{
	{"FIFO from two goroutines", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "main.js")
		var wg sync.WaitGroup
		for g := range 4 {
			wg.Go(func() {
				for i := range 25 {
					out, err := sb.Call(context.Background(), "echo", sbtest.Args(t, g, i)...)
					if want := fmt.Sprintf("[%d,%d]", g, i); err != nil || string(out) != want {
						t.Errorf("echo(%d, %d) = %s, %v; want %s", g, i, out, err, want)
					}
				}
			})
		}
		wg.Wait()

		// Requests queued behind a busy call are served in the order made.
		ctx := sbtest.Context(t)
		wg.Go(func() { sb.Call(ctx, "sleepy", sbtest.Args(t, 300)...) })
		time.Sleep(50 * time.Millisecond)
		wg.Go(func() { sb.Call(ctx, "mark", sbtest.Args(t, "first")...) })
		time.Sleep(100 * time.Millisecond)
		wg.Go(func() { sb.Call(ctx, "mark", sbtest.Args(t, "second")...) })
		wg.Wait()
		if got := sbtest.Call(t, sb, "getLog"); got != `["first","second"]` {
			t.Fatalf("order served = %s", got)
		}
	}},
	{"Call during Run", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "run.js")
		runErr := make(chan error, 1)
		go func() { runErr <- sb.Run(sbtest.Context(t)) }()
		time.Sleep(50 * time.Millisecond)
		if got := sbtest.Call(t, sb, "mark"); got != "1" {
			t.Fatalf("mark() during Run = %s, want 1 (served before the timer)", got)
		}
		if err := <-runErr; err != nil {
			t.Fatalf("Run: %v", err)
		}
		if got := sbtest.Call(t, sb, "get"); got != `["call","timer"]` {
			t.Fatalf("get() = %s", got)
		}
	}},
	{"a cancelled Call poisons with the caller's cause", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "main.js")
		mine := errors.New("the caller gave up")
		ctx, cancel := context.WithCancelCause(context.Background())
		time.AfterFunc(50*time.Millisecond, func() { cancel(mine) })
		_, err := sb.Call(ctx, "sleepy", sbtest.Args(t, 3_600_000)...)
		if !errors.Is(err, sandbox.ErrPoisoned) || !errors.Is(err, mine) || err.Error() != "sandbox: poisoned: the caller gave up" {
			t.Fatalf("err = %v, want ErrPoisoned with the caller's cause", err)
		}
		if !sb.Poisoned() {
			t.Fatal("not poisoned")
		}
		if _, again := sb.Call(sbtest.Context(t), "count"); again == nil || again.Error() != err.Error() || !errors.Is(again, mine) {
			t.Fatalf("a later call returned %v, want %v", again, err)
		}
	}},
	{"a Call cancelled during Run poisons Run with the same error", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "pending.js")
		runErr := make(chan error, 1)
		go func() { runErr <- sb.Run(sbtest.Context(t)) }()
		time.Sleep(50 * time.Millisecond)
		mine := errors.New("the caller gave up")
		ctx, cancel := context.WithCancelCause(context.Background())
		time.AfterFunc(50*time.Millisecond, func() { cancel(mine) })
		_, err := sb.Call(ctx, "sleepy", sbtest.Args(t, 3_600_000)...)
		if !errors.Is(err, sandbox.ErrPoisoned) || !errors.Is(err, mine) {
			t.Fatalf("Call: err = %v, want ErrPoisoned with the caller's cause", err)
		}
		if rerr := <-runErr; !errors.Is(rerr, mine) || rerr.Error() != err.Error() {
			t.Fatalf("Run: err = %v, want %v", rerr, err)
		}
	}},
	{"a Call past its context deadline poisons with ErrDeadline", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "main.js")
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := sb.Call(ctx, "spin"); !errors.Is(err, sandbox.ErrDeadline) || !errors.Is(err, sandbox.ErrPoisoned) {
			t.Fatalf("err = %v, want ErrDeadline and ErrPoisoned", err)
		}
	}},
	{"Run ended by its context stays usable", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "pending.js")
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		if err := sb.Run(ctx); err != context.Canceled {
			t.Fatalf("Run: err = %v, want context.Canceled itself", err)
		}
		if sb.Poisoned() {
			t.Fatal("Run's own context poisoned the sandbox")
		}
		if got := sbtest.Call(t, sb, "ok"); got != "1" {
			t.Fatalf("ok() after Run = %s", got)
		}
	}},
	{"ErrStalled on a lock the sandbox holds", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "main.js")
		start := time.Now()
		if _, err := sb.Call(sbtest.Context(t), "lockTwice"); !errors.Is(err, sandbox.ErrStalled) {
			t.Fatalf("err = %v, want ErrStalled", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("ErrStalled took %v", d)
		}
		if sb.Poisoned() {
			t.Fatal("a stall poisoned the sandbox")
		}
		sbtest.Call(t, sb, "count")
	}},
	{"ScriptError fields", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "main.js")
		_, err := sb.Call(sbtest.Context(t), "boom")
		se, ok := errors.AsType[*sandbox.ScriptError](err)
		if !ok || se.Name != "TypeError" || se.Message != "boom" || !strings.HasPrefix(se.Stack, "TypeError: boom\n") || !strings.Contains(se.Stack, "main.js") {
			t.Fatalf("err = %#v, want a TypeError with its stack", err)
		}
		if sb.Poisoned() {
			t.Fatal("an exception poisoned the sandbox")
		}
	}},
	{"an argument that is not JSON", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "main.js")
		_, err := sb.Call(sbtest.Context(t), "echo", json.RawMessage("{bad json"))
		if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || se.Name != "SyntaxError" {
			t.Fatalf("err = %v, want a SyntaxError", err)
		}
		if got := sbtest.Call(t, sb, "echo", 1); got != "[1]" {
			t.Fatalf("echo(1) afterwards = %s", got)
		}
	}},
	{"a missing module", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		err := sb.Load(sbtest.Context(t), "missing.js")
		if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), `"missing.js"`) {
			t.Fatalf("err = %v, want fs.ErrNotExist naming the module", err)
		}
		if sb.Poisoned() {
			t.Fatal("a missing module poisoned the sandbox")
		}
	}},
	{"Limits.Deadline", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{Deadline: 50 * time.Millisecond})
		sbtest.Load(t, sb, "main.js")
		_, err := sb.Call(sbtest.Context(t), "spin")
		if !errors.Is(err, sandbox.ErrDeadline) || !errors.Is(err, sandbox.ErrPoisoned) || err.Error() != "sandbox: poisoned: sandbox: deadline exceeded" {
			t.Fatalf("err = %v, want the deadline to poison", err)
		}
		if errors.Is(err, proc.ErrExited) {
			t.Fatal("a deadline the VM honoured killed the child")
		}
	}},
	{"Close while a call waits returns ErrClosed", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "main.js")
		errc := make(chan error, 1)
		go func() {
			_, err := sb.Call(context.Background(), "sleepy", sbtest.Args(t, 3_600_000)...)
			errc <- err
		}()
		time.Sleep(50 * time.Millisecond)
		if err := sb.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := <-errc; err != sandbox.ErrClosed {
			t.Fatalf("err = %v, want ErrClosed itself", err)
		}
		if sb.Poisoned() {
			t.Fatal("Close poisoned the sandbox")
		}
	}},
	{"Close twice", func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "main.js")
		if err1, err2 := sb.Close(), sb.Close(); err1 != nil || err2 != nil {
			t.Fatalf("Close twice: %v, %v", err1, err2)
		}
		if _, err := sb.Call(sbtest.Context(t), "count"); err != sandbox.ErrClosed {
			t.Fatalf("Call after Close: %v, want ErrClosed", err)
		}
		if err := sb.Load(sbtest.Context(t), "main.js"); err != sandbox.ErrClosed {
			t.Fatalf("Load after Close: %v, want ErrClosed", err)
		}
	}},
}

func TestContracts(t *testing.T) {
	dir := writeScripts(t)
	modes := []struct {
		name string
		new  func(t *testing.T, p params) sandbox.Sandbox
	}{
		{"in-process", func(t *testing.T, p params) sandbox.Sandbox { return sbtest.New(t, p.config()) }},
		{"child", func(t *testing.T, p params) sandbox.Sandbox { return newChild(t, p, proc.Options{}) }},
	}
	for _, c := range contracts {
		for _, m := range modes {
			t.Run(c.name+"/"+m.name, func(t *testing.T) {
				leakcheck.Check(t)
				c.run(t, func(p params) sandbox.Sandbox {
					p.Dir = dir
					return m.new(t, p)
				})
			})
		}
	}
}
