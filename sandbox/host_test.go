// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// sleepGo installs sleepGo(ms, fail), a host function that waits on a Go
// goroutine through Host.Go instead of blocking the VM.
var sleepGo = sandbox.InstallerFunc(func(h sandbox.Host) error {
	vm := h.VM()
	return vm.Global().Set(context.Background(), "sleepGo", vm.FuncOf("sleepGo", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		d := time.Duration(args[0].Int()) * time.Millisecond
		fail := args[1].Truthy()
		return h.Go(func(ctx context.Context) (any, error) {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
			if fail {
				return nil, errors.New("go side failed")
			}
			return "slept", nil
		}), nil
	}))
})

func TestHostGo(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export async function ok() { return await sleepGo(20, false); }
		export async function fail() { return await sleepGo(1, true); }
		export async function both() { return (await Promise.all([sleepGo(5, false), sleepGo(10, false)])).join(","); }
		export async function forever() { return await sleepGo(3_600_000, false); }
		export function fireAndForget() { sleepGo(30, false).then(() => { globalThis.done = true; }); }
		export function isDone() { return globalThis.done === true; }
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{sleepGo}})
	mustLoad(t, sb, "main.js")
	ctx := testContext(t)

	if got := call(t, sb, "ok"); got != `"slept"` {
		t.Fatalf("ok() = %s", got)
	}
	if got := call(t, sb, "both"); got != `"slept,slept"` {
		t.Fatalf("both() = %s", got)
	}
	_, err := sb.Call(ctx, "fail")
	if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || se.Message != "go side failed" {
		t.Fatalf("fail(): err = %v", err)
	}

	// A Go operation left pending by a Call keeps Run going until it settles.
	call(t, sb, "fireAndForget")
	if err := sb.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := call(t, sb, "isDone"); got != "true" {
		t.Fatalf("isDone() after Run = %s", got)
	}

	// A pending Go operation is not a stall, and Close ends it.
	errc := make(chan error, 1)
	go func() { _, err := sb.Call(ctx, "forever"); errc <- err }()
	time.Sleep(20 * time.Millisecond)
	sb.Close()
	if err := <-errc; !errors.Is(err, sandbox.ErrClosed) {
		t.Fatalf("forever(): err = %v, want ErrClosed", err)
	}
}

func TestDefineModule(t *testing.T) {
	leakcheck.Check(t)
	define := func(name string) sandbox.Installer {
		return sandbox.InstallerFunc(func(h sandbox.Host) error {
			vm := h.VM()
			return h.DefineModule(name, vm.NewSyntheticModule(name, map[string]ekuma.Value{"name": vm.ValueOf(name)}))
		})
	}
	dir := writeDir(t, map[string]string{"main.js": `
		import { name } from "app:one";
		export async function names() { return [name, (await import("app:two")).name]; }
		export async function missing() { try { await import("app:none"); } catch (e) { return e.message; } }
	`})
	lookup := sandbox.InstallerFunc(func(h sandbox.Host) error {
		if h.Module("app:one") == nil || h.Module("app:nope") != nil {
			return errors.New("Module lookup is wrong")
		}
		return nil
	})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{define("app:one"), define("app:two"), lookup}})
	mustLoad(t, sb, "main.js")
	if got := call(t, sb, "names"); got != `["app:one","app:two"]` {
		t.Fatalf("names() = %s", got)
	}
	if got := call(t, sb, "missing"); !strings.Contains(got, `no host module`) {
		t.Fatalf("missing() = %s", got)
	}

	for _, bad := range [][]sandbox.Installer{
		{define("app:one"), define("app:one")},
		{define("./rel.js")},
		{define("")},
	} {
		if sb, err := sandbox.New(sandbox.Config{Globals: bad}); err == nil {
			sb.Close()
			t.Errorf("New accepted %d installers defining a clashing or invalid name", len(bad))
		}
	}
}

func TestHostGoPanicPoisons(t *testing.T) {
	leakcheck.Check(t)
	boom := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "boom", vm.FuncOf("boom", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.Go(func(context.Context) (any, error) { panic("worker bug") }), nil
		}))
	})
	dir := writeDir(t, map[string]string{"main.js": `export async function go() { try { await boom(); } catch { return "caught"; } }`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{boom}})
	mustLoad(t, sb, "main.js")
	_, err := sb.Call(testContext(t), "go")
	if !errors.Is(err, sandbox.ErrPoisoned) || !strings.Contains(err.Error(), "worker bug") {
		t.Fatalf("err = %v, want ErrPoisoned mentioning the panic", err)
	}
}

// cleanupRecorder installs cleanups that append to *got, and a host function
// started() that reports whether the Host.Go context has ended.
func cleanupRecorder(got *[]string, goEnded *bool) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		h.Cleanup(func() { *got = append(*got, "first") })
		h.Cleanup(func() { *got = append(*got, "second") })
		vm := h.VM()
		return vm.Global().Set(context.Background(), "watch", vm.FuncOf("watch", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			var goCtx context.Context
			ready := make(chan struct{})
			h.Go(func(ctx context.Context) (any, error) {
				goCtx = ctx
				close(ready)
				<-ctx.Done()
				return nil, nil
			})
			<-ready
			h.Cleanup(func() { *got = append(*got, "watch"); *goEnded = goCtx.Err() != nil })
			return nil, nil
		}))
	})
}

func TestHostCleanup(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export function watch_() { watch(); }
		export function spin() { for (;;) {} }
	`})

	t.Run("close", func(t *testing.T) {
		var got []string
		var goEnded bool
		sb, err := sandbox.New(sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{cleanupRecorder(&got, &goEnded)}})
		if err != nil {
			t.Fatal(err)
		}
		mustLoad(t, sb, "main.js")
		call(t, sb, "watch_")
		if len(got) != 0 {
			t.Fatalf("cleanups ran before Close: %v", got)
		}
		sb.Close()
		if want := "watch,second,first"; strings.Join(got, ",") != want {
			t.Fatalf("after Close, cleanups ran as %v, want %s", got, want)
		}
		if !goEnded {
			t.Fatal("a cleanup ran while Host.Go work's context was still live")
		}
		sb.Close()
		if len(got) != 3 {
			t.Fatalf("a second Close ran cleanups again: %v", got)
		}
	})

	t.Run("poison", func(t *testing.T) {
		var got []string
		var goEnded bool
		sb := newSandbox(t, sandbox.Config{
			Source:  source.Dir(dir),
			Globals: []sandbox.Installer{cleanupRecorder(&got, &goEnded)},
			Limits:  limits.Call{Deadline: 50 * time.Millisecond},
		})
		mustLoad(t, sb, "main.js")
		call(t, sb, "watch_")
		if _, err := sb.Call(testContext(t), "spin"); !errors.Is(err, sandbox.ErrDeadline) {
			t.Fatalf("spin(): err = %v, want ErrDeadline", err)
		}
		if len(got) != 3 || !goEnded {
			t.Fatalf("when the poisoning Call returned, cleanups = %v and Go context ended = %v", got, goEnded)
		}
		sb.Close()
		if len(got) != 3 {
			t.Fatalf("Close after poisoning ran cleanups again: %v", got)
		}
	})

	t.Run("failed New", func(t *testing.T) {
		var ran bool
		_, err := sandbox.New(sandbox.Config{Globals: []sandbox.Installer{
			sandbox.InstallerFunc(func(h sandbox.Host) error { h.Cleanup(func() { ran = true }); return nil }),
			sandbox.InstallerFunc(func(sandbox.Host) error { return errors.New("install failed") }),
		}})
		if err == nil || !ran {
			t.Fatalf("New err = %v, cleanup ran = %v; want an error and the cleanup run", err, ran)
		}
	})
}

func TestHostNextTimer(t *testing.T) {
	leakcheck.Check(t)
	start := time.Unix(1000, 0)
	var got []string
	probe := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		next := func() {
			if due, ok := h.NextTimer(); ok {
				got = append(got, due.Sub(start).String())
			} else {
				got = append(got, "none")
			}
		}
		next()
		noop := vm.FuncOf("noop", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) { return nil, nil })
		late := h.SetTimer(noop, 5*time.Second, false)
		next()
		early := h.SetTimer(noop, 2*time.Second, true)
		next()
		h.ClearTimer(early)
		next()
		h.ClearTimer(late)
		next()
		return nil
	})
	sb := newSandbox(t, sandbox.Config{Clock: clock.NewFake(start), Globals: []sandbox.Installer{probe}})
	sb.Close()
	if want := "none,5s,2s,5s,none"; strings.Join(got, ",") != want {
		t.Fatalf("NextTimer reported %v, want %s", got, want)
	}
}

// parkGo installs park(), which starts Host.GoWait work that finishes when
// release is closed, with a blocked function that reports *blocked, and
// goSleep(ms), an ordinary Host.Go operation.
func parkGo(release chan struct{}, blocked *atomic.Bool) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		ctx := context.Background()
		if err := vm.Global().Set(ctx, "park", vm.FuncOf("park", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.GoWait(func(ctx context.Context) (any, error) {
				select {
				case <-release:
					return "released", nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}, blocked.Load), nil
		})); err != nil {
			return err
		}
		return vm.Global().Set(ctx, "goSleep", vm.FuncOf("goSleep", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			d := time.Duration(args[0].Int()) * time.Millisecond
			return h.Go(func(ctx context.Context) (any, error) {
				select {
				case <-time.After(d):
				case <-ctx.Done():
				}
				return "slept", nil
			}), nil
		}))
	})
}

func TestHostGoWaitStalls(t *testing.T) {
	leakcheck.Check(t)
	release := make(chan struct{})
	var blocked atomic.Bool
	blocked.Store(true)
	dir := writeDir(t, map[string]string{"main.js": `
		let p;
		export async function wait() { p = park(); return await p; }
		export async function waitWithTimer() { setTimeout(() => {}, 30); return await park(); }
		export async function waitWithGo() { goSleep(30); return await park(); }
		export function background() { park().then((v) => { globalThis.got = v; }); }
		export async function again() { return await p; }
		export function got() { return globalThis.got ?? null; }
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{parkGo(release, &blocked)}})
	mustLoad(t, sb, "main.js")
	ctx := testContext(t)

	start := time.Now()
	if _, err := sb.Call(ctx, "wait"); !errors.Is(err, sandbox.ErrStalled) {
		t.Fatalf("waiting on a blocked GoWait: err = %v, want ErrStalled", err)
	}
	if sb.Poisoned() || time.Since(start) > time.Second {
		t.Fatalf("the stall poisoned the sandbox or took %v", time.Since(start))
	}
	// A pending timer or an ordinary Go operation could still let JavaScript
	// run, so neither stalls; both end in another stall once they are done.
	for _, fn := range []string{"waitWithTimer", "waitWithGo"} {
		start := time.Now()
		if _, err := sb.Call(ctx, fn); !errors.Is(err, sandbox.ErrStalled) || time.Since(start) < 25*time.Millisecond {
			t.Fatalf("%s: err = %v after %v; want ErrStalled only once the timer or Go operation was done", fn, err, time.Since(start))
		}
	}
	// Run returns when only blocked waits are left.
	call(t, sb, "background")
	if err := sb.Run(ctx); err != nil {
		t.Fatalf("Run with only blocked waits pending: %v", err)
	}

	// A wait whose blocked reports false is not a stall, and the earlier
	// waits finish once released.
	blocked.Store(false)
	go func() {
		time.Sleep(30 * time.Millisecond)
		close(release)
	}()
	if got := call(t, sb, "again"); got != `"released"` {
		t.Fatalf("again() = %s", got)
	}
	if err := sb.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := call(t, sb, "got"); got != `"released"` {
		t.Fatalf("got() = %s", got)
	}
}
