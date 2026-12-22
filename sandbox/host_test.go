// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// sleepGo installs sleepGo(ms, fail), a host function that waits on a Go
// goroutine through Host.Go instead of blocking the VM. Only the sandbox's
// end cuts the sleep short, not the end of the call that started it.
var sleepGo = sandbox.InstallerFunc(func(h sandbox.Host) error {
	vm := h.VM()
	return vm.Global().Set(context.Background(), "sleepGo", vm.FuncOf("sleepGo", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		d := time.Duration(args[0].Int()) * time.Millisecond
		fail := args[1].Truthy()
		return h.Go(context.Background(), func(ctx context.Context) (any, error) {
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

type probeKey struct{}

// waitWith installs wait(), a host function whose Host.Go work runs with ctx
// rather than the JavaScript call's context. The work sends on started, waits
// for its context to end, then sends the cause on ended and rejects with it.
// value() resolves with the work context's value for probeKey{}.
func waitWith(ctx context.Context, started chan<- struct{}, ended chan<- error) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		if err := vm.Global().Set(context.Background(), "wait", vm.FuncOf("wait", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.Go(ctx, func(ctx context.Context) (any, error) {
				started <- struct{}{}
				<-ctx.Done()
				ended <- context.Cause(ctx)
				return nil, context.Cause(ctx)
			}), nil
		})); err != nil {
			return err
		}
		return vm.Global().Set(context.Background(), "value", vm.FuncOf("value", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.Go(ctx, func(ctx context.Context) (any, error) { return ctx.Value(probeKey{}), nil }), nil
		}))
	})
}

// endedWith returns the cause that waitWith's work sent on ended.
func endedWith(t *testing.T, ended <-chan error) error {
	t.Helper()
	select {
	case err := <-ended:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the work's context did not end")
		return nil
	}
}

func TestHostGoContext(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export async function waitFor() { try { await wait(); return "fulfilled"; } catch (e) { return e.message; } }
		export async function valueOf() { return await value(); }
		export function start() { wait().catch(() => {}); }
		export function spin() { for (;;) {} }
		export const ping = () => "pong";
	`})

	t.Run("caller ends first", func(t *testing.T) {
		caller, cancel := context.WithCancelCause(context.WithValue(context.Background(), probeKey{}, "the caller's"))
		defer cancel(nil)
		started, ended := make(chan struct{}, 1), make(chan error, 1)
		sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{waitWith(caller, started, ended)}})
		mustLoad(t, sb, "main.js")
		if got := call(t, sb, "valueOf"); got != `"the caller's"` {
			t.Fatalf("valueOf() = %s; the work's context must carry the caller's values", got)
		}
		gaveUp := errors.New("the caller gave up")
		go func() {
			<-started
			cancel(gaveUp)
		}()
		if got := call(t, sb, "waitFor"); got != `"the caller gave up"` {
			t.Fatalf("waitFor() = %s; want the promise rejected with the caller's cause", got)
		}
		if err := endedWith(t, ended); err != gaveUp {
			t.Fatalf("the work's context ended with %v, want the caller's cause", err)
		}
		if sb.Poisoned() || call(t, sb, "ping") != `"pong"` {
			t.Fatal("the caller's end left the sandbox unusable")
		}
	})

	t.Run("Close ends first", func(t *testing.T) {
		started, ended := make(chan struct{}, 1), make(chan error, 1)
		sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{waitWith(context.Background(), started, ended)}})
		mustLoad(t, sb, "main.js")
		ctx := testContext(t)
		errc := make(chan error, 1)
		go func() { _, err := sb.Call(ctx, "waitFor"); errc <- err }()
		<-started
		sb.Close()
		if err := endedWith(t, ended); !errors.Is(err, sandbox.ErrClosed) {
			t.Fatalf("the work's context ended with %v, want ErrClosed", err)
		}
		if err := <-errc; !errors.Is(err, sandbox.ErrClosed) {
			t.Fatalf("waitFor() during Close: err = %v, want ErrClosed", err)
		}
	})

	t.Run("poisoning ends first", func(t *testing.T) {
		started, ended := make(chan struct{}, 1), make(chan error, 1)
		sb := newSandbox(t, sandbox.Config{
			Source:  source.Dir(dir),
			Globals: []sandbox.Installer{waitWith(context.Background(), started, ended)},
			Limits:  limits.Call{Deadline: 50 * time.Millisecond},
		})
		mustLoad(t, sb, "main.js")
		call(t, sb, "start")
		<-started
		if _, err := sb.Call(testContext(t), "spin"); !errors.Is(err, sandbox.ErrDeadline) {
			t.Fatalf("spin(): err = %v, want ErrDeadline", err)
		}
		if err := endedWith(t, ended); !errors.Is(err, sandbox.ErrPoisoned) || !errors.Is(err, sandbox.ErrDeadline) {
			t.Fatalf("the work's context ended with %v, want the poisoned error", err)
		}
	})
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
		return vm.Global().Set(context.Background(), "boom", vm.FuncOf("boom", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
			return h.Go(ctx, func(context.Context) (any, error) { panic("worker bug") }), nil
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

// A nil context passed to Host.Go is a bug in the host function. It poisons
// the sandbox, as a panic in Go work does, instead of crashing the program.
func TestHostGoWithANilContextPoisons(t *testing.T) {
	leakcheck.Check(t)
	noContext := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "noContext", vm.FuncOf("noContext", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			var none context.Context
			return h.Go(none, func(context.Context) (any, error) { return "ran", nil }), nil
		}))
	})
	dir := writeDir(t, map[string]string{"main.js": `export async function go() { try { return await noContext(); } catch { return "caught"; } }`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{noContext}})
	mustLoad(t, sb, "main.js")
	if _, err := sb.Call(testContext(t), "go"); !errors.Is(err, sandbox.ErrPoisoned) {
		t.Fatalf("err = %v, want ErrPoisoned", err)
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
			h.Go(context.Background(), func(ctx context.Context) (any, error) {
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
// goSleep(ms), an ordinary Host.Go operation. Both outlive the call that
// starts them.
func parkGo(release chan struct{}, blocked *atomic.Bool) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		ctx := context.Background()
		if err := vm.Global().Set(ctx, "park", vm.FuncOf("park", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.GoWait(context.Background(), func(ctx context.Context) (any, error) {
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
			return h.Go(context.Background(), func(ctx context.Context) (any, error) {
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
	// run, so neither stalls. Both end in another stall once they are done.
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

// armedClock is the real clock, except that it runs an armed function before
// a chosen reading.
type armedClock struct {
	clock.Clock
	armed atomic.Pointer[func()]
}

// arm makes the nth reading from now run f first. Only the owner goroutine
// reads the clock while it is armed.
func (c *armedClock) arm(n int, f func()) {
	g := func() {
		if n--; n == 0 {
			c.armed.Store(nil)
			f()
		}
	}
	c.armed.Store(&g)
}

func (c *armedClock) Now() time.Time {
	if f := c.armed.Load(); f != nil {
		(*f)()
	}
	return c.Clock.Now()
}

// TestGoResultOutlivesARunEndedAsItArrives ends Run's context just as a step
// takes a Go result. The result must stay for the next step, and the
// recording must replay. With a timer pending, a step reads the clock first in
// its timer pass and then to set its timer before it waits.
func TestGoResultOutlivesARunEndedAsItArrives(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ready bool // the result is waiting before Run, or arrives as the step waits
		runs  int
	}{
		{"ready", true, 1},
		// The waiting step's select sees the end and the result together and
		// picks one at random. The journal is the same either way.
		{"waiting", false, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leakcheck.Check(t)
			for range tc.runs {
				synctest.Test(t, func(t *testing.T) { endRunAsAGoResultArrives(t, tc.ready) })
			}
		})
	}
}

func endRunAsAGoResultArrives(t *testing.T, ready bool) {
	release := make(chan struct{})
	clk := &armedClock{Clock: clock.Real()}
	cfg := sandbox.Config{
		Clock: clk,
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
			import { value } from "app:go";
			let timer, result;
			export function start() {
				timer = setTimeout(() => {}, 3_600_000);
				result = value();
			}
			export async function finish() {
				clearTimeout(timer);
				return await result;
			}
		`)}}),
		Globals: []sandbox.Installer{platform.Timers(), goValue(func() (any, error) {
			<-release
			return "done", nil
		})},
	}
	ctx := testContext(t)
	var recorded []outcome
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		call(t, sb, "start")
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		if ready {
			close(release)
			synctest.Wait() // the Go work has returned and waits to hand over its result
			clk.arm(1, stop)
		} else {
			clk.arm(2, func() {
				stop()
				close(release)
				synctest.Wait()
			})
		}
		err := sb.Run(runCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v; want context.Canceled", err)
		}
		recorded = append(recorded, outcomeOf("Run", "", nil, err))
		out, err := sb.Call(ctx, "finish")
		if err != nil || string(out) != `"done"` {
			t.Fatalf("finish() = %s, %v; want the Go result", out, err)
		}
		recorded = append(recorded, outcomeOf("Call", "finish", out, err))
	})
	outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	if err != nil {
		t.Fatalf("Replay: %v\njournal:\n%s", err, journal)
	}
	if got := outcomesOf(outcomes)[2:]; !equalOutcomes(got, recorded) {
		t.Fatalf("replayed outcomes\n%q\nrecorded\n%q\njournal:\n%s", got, recorded, journal)
	}
}

// A GoWait whose caller's context has ended is about to return, so it is not
// a stall, even while its probe still reports it blocked.
func TestHostGoWaitWithAnEndedCallerIsNotAStall(t *testing.T) {
	leakcheck.Check(t)
	caller, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	release := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	// The work goes on waiting for release after its context ends, as work
	// that has yet to see the end does. Its probe always reports blocked.
	park := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "park", vm.FuncOf("park", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.GoWait(caller, func(ctx context.Context) (any, error) {
				<-ctx.Done()
				<-release
				return context.Cause(ctx).Error(), nil
			}, func() bool { return true }), nil
		}))
	})
	dir := writeDir(t, map[string]string{"main.js": `
		let p;
		export async function wait() { p = park(); return await p; }
		export async function again() { return await p; }
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{park}})
	mustLoad(t, sb, "main.js")

	if _, err := sb.Call(testContext(t), "wait"); !errors.Is(err, sandbox.ErrStalled) {
		t.Fatalf("wait() while the caller's context is live: err = %v, want ErrStalled", err)
	}
	cancel(errors.New("the caller gave up"))
	go func() {
		time.Sleep(30 * time.Millisecond)
		letGo()
	}()
	if got := call(t, sb, "again"); got != `"the caller gave up"` {
		t.Fatalf("again() = %s; want the work's result once it returned", got)
	}
}
