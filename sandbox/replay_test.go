// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// record runs do on a new sandbox with a journal, closes it, and returns the
// journal.
func record(t *testing.T, cfg sandbox.Config, do func(sb sandbox.Sandbox)) []byte {
	t.Helper()
	var journal bytes.Buffer
	cfg.Journal = &journal
	sb, err := sandbox.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	do(sb)
	if err := sb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return journal.Bytes()
}

func journalLine(journal []byte, n int) string {
	return strings.Split(string(journal), "\n")[n-1]
}

// lineOf returns the number of the first journal line that contains all of
// parts.
func lineOf(t *testing.T, journal []byte, parts ...string) int {
	t.Helper()
next:
	for i, l := range strings.Split(string(journal), "\n") {
		for _, p := range parts {
			if !strings.Contains(l, p) {
				continue next
			}
		}
		return i + 1
	}
	t.Fatalf("no journal line has %q:\n%s", parts, journal)
	return 0
}

func outcomesOf(os []sandbox.Outcome) []outcome {
	var out []outcome
	for _, o := range os {
		out = append(out, outcomeOf(o.Method, o.Name, o.Result, o.Err))
	}
	return out
}

func TestReplayOfChangedCodeDivergesAtTheModule(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	src := func(code string) source.Source {
		return source.FS(fstest.MapFS{"main.js": {Data: []byte(code)}})
	}
	cfg := sandbox.Config{Source: src(`export const f = () => 1;`), Log: slog.New(slog.DiscardHandler)}
	journal := record(t, cfg, func(sb sandbox.Sandbox) { mustLoad(t, sb, "main.js") })

	if _, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal)); err != nil {
		t.Fatalf("Replay of the same code: %v", err)
	}
	cfg.Source = src(`export const f = () => 2;`)
	_, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	var d *sandbox.Divergence
	if !errors.As(err, &d) {
		t.Fatalf("Replay of changed code: %v; want a *Divergence", err)
	}
	if want := lineOf(t, journal, `"k":"mod"`, `"name":"main.js"`); d.Line != want || d.Want != journalLine(journal, want) || d.Request != 1 {
		t.Errorf("divergence at line %d, request %d, want %s; want the module's line %d in request 1", d.Line, d.Request, d.Want, want)
	}
	if !strings.Contains(d.Got, "module main.js") {
		t.Errorf("Got = %q; want it to name the module", d.Got)
	}
}

func TestReplayOfTruncatedJournal(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function spin() { console.log("spinning"); for (;;); }`)}}),
		Globals: []sandbox.Installer{platform.Console()},
		Log:     slog.New(slog.DiscardHandler),
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		deadline, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		if _, err := sb.Call(deadline, "spin"); !errors.Is(err, sandbox.ErrDeadline) {
			t.Fatalf("spin: %v", err)
		}
	})

	t.Run("mid-line", func(t *testing.T) {
		_, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal[:len(journal)-4]))
		last := bytes.Count(journal, []byte("\n"))
		if err == nil || !strings.Contains(err.Error(), "journal line "+strconv.Itoa(last)) {
			t.Errorf("Replay = %v; want an error at line %d", err, last)
		}
	})
	t.Run("inside a spinning call", func(t *testing.T) {
		cut := lineOf(t, journal, `"k":"effect"`, "spinning")
		head := strings.Join(strings.Split(string(journal), "\n")[:cut], "\n") + "\n"
		start := time.Now()
		_, err := sandbox.Replay(ctx, cfg, strings.NewReader(head))
		var d *sandbox.Divergence
		if !errors.As(err, &d) || d.Want != "the end of the journal" || d.Line != cut+1 {
			t.Errorf("Replay = %v; want a *Divergence at line %d, the end of the journal", err, cut+1)
		}
		if el := time.Since(start); el > 5*time.Second {
			t.Errorf("Replay took %v", el)
		}
	})
	t.Run("not a journal", func(t *testing.T) {
		if _, err := sandbox.Replay(ctx, cfg, strings.NewReader(`{"k":"now","t":1}`+"\n")); err == nil {
			t.Error("Replay of a journal without a header succeeded")
		}
	})
}

// goValue installs app:go, whose value() resolves through Host.Go with v.
func goValue(v func() (any, error)) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		value := vm.FuncOf("value", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
			return h.Go(ctx, func(context.Context) (any, error) { return v() }), nil
		})
		return h.DefineModule("app:go", vm.NewSyntheticModule("app:go", map[string]ekuma.Value{"value": value}))
	})
}

func TestReplayOfAGoResultJSONCannotCarry(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	cfg := sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
			import { value } from "app:go";
			export async function f() { return String(await value()); }
		`)}}),
		Globals: []sandbox.Installer{goValue(func() (any, error) { return big.NewInt(7), nil })},
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		if got := call(t, sb, "f"); got != `"7"` {
			t.Fatalf("f() = %s", got)
		}
	})
	_, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	var d *sandbox.Divergence
	if !errors.As(err, &d) {
		t.Fatalf("Replay = %v; want a *Divergence", err)
	}
	if want := lineOf(t, journal, `"k":"op"`, `big.Int`); d.Line != want || !strings.Contains(d.Got, "*big.Int") {
		t.Errorf("divergence at line %d: %s; want the op's line %d, naming *big.Int", d.Line, d.Got, want)
	}
}

func TestReplayRefusesUnreplayableInstallers(t *testing.T) {
	leakcheck.Check(t)
	cfg := sandbox.Config{Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`export {};`)}})}
	journal := record(t, cfg, func(sb sandbox.Sandbox) { mustLoad(t, sb, "main.js") })
	nested := sandbox.InstallerFunc(func(h sandbox.Host) error { return gostd.Install(gostd.Options{}).Install(h) })
	for name, g := range map[string]sandbox.Installer{"direct": gostd.Install(gostd.Options{}), "nested": nested} {
		cfg.Globals = []sandbox.Installer{g}
		_, err := sandbox.Replay(testContext(t), cfg, bytes.NewReader(journal))
		if err == nil || !strings.Contains(err.Error(), "Globals[0] cannot be replayed") || !strings.Contains(err.Error(), "Go-side state") {
			t.Errorf("Replay with gostd %s = %v; want Globals[0] refused with gostd's reason", name, err)
		}
	}
}

func TestReplayHonoursItsContext(t *testing.T) {
	leakcheck.Check(t)
	cfg := sandbox.Config{Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
		export function work(n) { let x = 0; for (let i = 0; i < n; i++) x = (x + i) % 1000003; return x; }
	`)}})}
	var took time.Duration
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		start := time.Now()
		call(t, sb, "work", 2_000_000)
		took = time.Since(start)
	})

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sandbox.Replay(cancelled, cfg, bytes.NewReader(journal)); !errors.Is(err, context.Canceled) {
		t.Errorf("Replay with a cancelled context = %v", err)
	}

	short, cancel := context.WithTimeout(context.Background(), took/10)
	defer cancel()
	start := time.Now()
	outcomes, err := sandbox.Replay(short, cfg, bytes.NewReader(journal))
	el := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Replay ended by its context = %v; want context.DeadlineExceeded", err)
	}
	if len(outcomes) != 1 {
		t.Errorf("outcomes = %v; want the Load only", outcomes)
	}
	if el > took/2 {
		t.Errorf("Replay returned after %v; the recorded call took %v and the context ended after %v", el, took, took/10)
	}
	t.Logf("recorded call took %v; the replay stopped after %v", took, el)
}

// TestReplayOfRunEndedByItsContext checks a Run whose own context ends while
// it waits: that leaves the sandbox usable, so the replay must end it at the
// same point, not earlier.
func TestReplayOfRunEndedByItsContext(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	cfg := sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
			let ticks = 0;
			export function start() { setInterval(() => { ticks++; }, 5); }
			export function count() { return ticks; }
		`)}}),
		Globals: []sandbox.Installer{platform.Timers()},
	}
	var recorded []outcome
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		call(t, sb, "start")
		runCtx, stop := context.WithCancel(ctx)
		runDone := make(chan error, 1)
		go func() { runDone <- sb.Run(runCtx) }()
		waitFor(t, "three ticks", func() bool {
			n, _ := strconv.Atoi(call(t, sb, "count"))
			return n >= 3
		})
		stop()
		if err := <-runDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v; want context.Canceled", err)
		}
		out, err := sb.Call(ctx, "count")
		if err != nil {
			t.Fatalf("count after Run: %v", err)
		}
		recorded = append(recorded, outcomeOf("Call", "count", out, err))
	})
	outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got := outcomesOf(outcomes); got[len(got)-1] != recorded[0] {
		t.Errorf("count after Run replayed as %q, recorded %q", got[len(got)-1], recorded[0])
	}
}

// stopper installs stop(), which calls *cancel if it is set. Tests set it
// while recording, and a replay finds it nil.
func stopper(cancel *func()) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "stop", vm.FuncOf("stop", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			if *cancel != nil {
				(*cancel)()
			}
			return ekuma.Undefined(), nil
		}))
	})
}

// TestReplayOfACallStoppedBeforeItsFirstEvent stops a call in JavaScript
// before it reads or reports anything, so its end follows its request in the
// journal.
func TestReplayOfACallStoppedBeforeItsFirstEvent(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	var cancel func()
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f() { stop(); for (;;) {} }`)}}),
		Globals: []sandbox.Installer{stopper(&cancel)},
	}
	var callErr error
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		callCtx, stop := context.WithCancel(ctx)
		cancel = stop
		_, callErr = sb.Call(callCtx, "f")
		cancel = nil
		stop()
	})
	if !errors.Is(callErr, sandbox.ErrPoisoned) || !errors.Is(callErr, context.Canceled) {
		t.Fatalf("Call = %v; want the sandbox poisoned by context.Canceled", callErr)
	}
	if req, end := lineOf(t, journal, `"k":"req"`, `"name":"f"`), lineOf(t, journal, `"k":"end"`, `"at":"js"`); end != req+1 {
		t.Fatalf("the end is on line %d, not right after the request on line %d:\n%s", end, req, journal)
	}
	outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got := outcomes[len(outcomes)-1].Err; got == nil || got.Error() != callErr.Error() {
		t.Errorf("replayed call = %v; recorded %v", got, callErr)
	}
}

// TestReplayKeepsLogsAfterTheLastEvent has a host function log after its
// effect, just before its call is stopped. Ekuma stops JavaScript only once
// the function has returned, so the recording has the line and the replay
// must too.
func TestReplayKeepsLogsAfterTheLastEvent(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	var log lines
	noisy := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "noisy", vm.FuncOf("noisy", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
			h.Effect("noisy", "")
			h.Log().InfoContext(ctx, "after the effect")
			return ekuma.Undefined(), nil
		}))
	})
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f() { noisy(); for (;;) {} }`)}}),
		Globals: []sandbox.Installer{noisy},
		Log:     slog.New(&log),
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		callCtx, stop := context.WithTimeout(ctx, 10*time.Millisecond)
		defer stop()
		if _, err := sb.Call(callCtx, "f"); !errors.Is(err, sandbox.ErrPoisoned) {
			t.Fatalf("f = %v; want ErrPoisoned", err)
		}
	})
	recorded := log.all()
	log = lines{}
	if _, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal)); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got := log.all(); !slices.Equal(got, recorded) || !slices.Contains(got, "INFO after the effect") {
		t.Errorf("replay logged %q; the recording %q", got, recorded)
	}
}

func TestReplayOfCloseWhileACallWaits(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	waits := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		wait := vm.FuncOf("wait", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
			return h.Go(ctx, func(ctx context.Context) (any, error) { <-ctx.Done(); return nil, ctx.Err() }), nil
		})
		return h.DefineModule("app:wait", vm.NewSyntheticModule("app:wait", map[string]ekuma.Value{"wait": wait}))
	})
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`import { wait } from "app:wait"; export async function f() { await wait(); }`)}}),
		Globals: []sandbox.Installer{waits},
	}
	var callErr error
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		done := make(chan struct{})
		go func() { _, callErr = sb.Call(ctx, "f"); close(done) }()
		time.Sleep(10 * time.Millisecond)
		sb.Close()
		<-done
	})
	if !errors.Is(callErr, sandbox.ErrClosed) {
		t.Fatalf("Call during Close = %v", callErr)
	}
	outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if last := outcomes[len(outcomes)-1]; !errors.Is(last.Err, sandbox.ErrClosed) {
		t.Errorf("replayed call = %v; want ErrClosed", last.Err)
	}
}

func TestReplayWhenGoWorkReadsTheClock(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	breaksTheRule := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		now := vm.FuncOf("now", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
			return h.Go(ctx, func(context.Context) (any, error) { return float64(h.Clock().Now().UnixMilli()), nil }), nil
		})
		return h.DefineModule("app:now", vm.NewSyntheticModule("app:now", map[string]ekuma.Value{"now": now}))
	})
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`import { now } from "app:now"; export async function f() { return [await now(), Date.now()]; }`)}}),
		Globals: []sandbox.Installer{breaksTheRule},
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		call(t, sb, "f")
	})
	_, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	var d *sandbox.Divergence
	if !errors.As(err, &d) {
		t.Fatalf("Replay = %v; want a *Divergence", err)
	}
	t.Log(err)
}

// TestReplayKeepsTheClockZone has a host function on the owner goroutine
// format a clock reading with its zone, which the replay must repeat.
func TestReplayKeepsTheClockZone(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	stamper := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "stamp", vm.FuncOf("stamp", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.Clock().Now().Format(time.RFC3339 + " MST"), nil
		}))
	})
	for _, loc := range []*time.Location{time.UTC, time.FixedZone("NZDT", 13*3600), time.Local} {
		t.Run(loc.String(), func(t *testing.T) {
			cfg := sandbox.Config{
				Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f() { return stamp(); }`)}}),
				Globals: []sandbox.Installer{stamper},
				Clock:   clock.NewFake(time.Date(2026, 12, 21, 9, 30, 0, 0, loc)),
			}
			var recorded string
			journal := record(t, cfg, func(sb sandbox.Sandbox) {
				mustLoad(t, sb, "main.js")
				recorded = call(t, sb, "f")
			})
			outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			if got := string(outcomes[len(outcomes)-1].Result); got != recorded {
				t.Errorf("replayed %s, recorded %s", got, recorded)
			}
		})
	}
}

func TestReplayCatchesAnEditedResultAtTheHostCall(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	var stored []string
	kv := host.NewModule("app:kv").
		Func("get", host.Fn(func(context.Context, struct{}) (string, error) { return "original", nil })).
		Func("put", host.Fn(func(_ context.Context, v string) (struct{}, error) {
			stored = append(stored, v)
			return struct{}{}, nil
		}))
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`import { get, put } from "app:kv"; export async function copy() { await put((await get()) + "!"); }`)}}),
		Globals: []sandbox.Installer{kv},
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		call(t, sb, "copy")
	})
	if _, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal)); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(stored) != 1 {
		t.Errorf("put ran %d times; the replay must not run Go work", len(stored))
	}
	edited := bytes.Replace(journal, []byte(`\"v\":\"original\"`), []byte(`\"v\":\"edited\"`), 1)
	if bytes.Equal(edited, journal) {
		t.Fatal("nothing to edit")
	}
	_, err := sandbox.Replay(ctx, cfg, bytes.NewReader(edited))
	var d *sandbox.Divergence
	if !errors.As(err, &d) {
		t.Fatalf("Replay of the edited journal = %v; want a *Divergence", err)
	}
	if want := lineOf(t, journal, `"k":"effect"`, `"name":"app:kv.put"`); d.Line != want || !strings.Contains(d.Got, `edited!`) {
		t.Errorf("divergence at line %d: %s; want put's effect at line %d with the edited argument", d.Line, d.Got, want)
	}
}

// TestReplayOfGoWorkEndedByItsCaller records a host call that its Call does
// not await. The Call's context ends when it returns, which ends the host
// function, and a later Call takes the result. The replay must match.
func TestReplayOfGoWorkEndedByItsCaller(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	wait := host.NewModule("app:wait").Func("wait", host.Fn(func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		return "ended: " + context.Cause(ctx).Error(), nil
	}))
	cfg := sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
			import { wait } from "app:wait";
			let p;
			export function start() { p = wait(); }
			export async function result() { return await p; }
		`)}}),
		Globals: []sandbox.Installer{wait},
	}
	var recorded string
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		call(t, sb, "start")
		recorded = call(t, sb, "result")
	})
	if recorded != `"ended: context canceled"` {
		t.Fatalf("recorded result() = %s; want the host function ended by start()'s return", recorded)
	}
	outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got := string(outcomes[len(outcomes)-1].Result); got != recorded {
		t.Errorf("replayed result() = %s, recorded %s", got, recorded)
	}
}

const errorsJS = `
import { explode } from "app:panic";
export function throws() { throw new TypeError("bad input"); }
export async function stalls() { await new Promise(() => {}); }
export function late() { setTimeout(() => { throw new Error("from a timer"); }, 0); return "scheduled"; }
export async function boom() { return await explode(); }
`

func TestReplayRepeatsErrors(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	panics := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		explode := vm.FuncOf("explode", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
			return h.Go(ctx, func(context.Context) (any, error) { panic("boom") }), nil
		})
		return h.DefineModule("app:panic", vm.NewSyntheticModule("app:panic", map[string]ekuma.Value{"explode": explode}))
	})
	recLog := &lines{}
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(errorsJS)}}),
		Globals: []sandbox.Installer{platform.Core(), panics},
		Log:     slog.New(recLog),
	}
	var recorded []outcome
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		err := sb.Load(ctx, "missing.js")
		recorded = append(recorded, outcomeOf("Load", "missing.js", nil, err))
		err = sb.Load(ctx, "main.js")
		recorded = append(recorded, outcomeOf("Load", "main.js", nil, err))
		for _, fn := range []string{"throws", "stalls", "late", "boom", "late"} {
			out, err := sb.Call(ctx, fn)
			recorded = append(recorded, outcomeOf("Call", fn, out, err))
		}
	})
	want := []string{"does not exist", "", "TypeError: bad input", "can never settle", "", "panic: in Host.Go work: boom", "poisoned"}
	for i, w := range want {
		if !strings.Contains(recorded[i].err, w) || (w == "") != (recorded[i].err == "") {
			t.Fatalf("recorded %s %s: %q; want an error with %q", recorded[i].method, recorded[i].name, recorded[i].err, w)
		}
	}
	repLog := &lines{}
	cfg.Log = slog.New(repLog)
	outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	// The last call was refused before the owner goroutine took it, so it ran
	// nothing and is not in the journal.
	if got := outcomesOf(outcomes); !equalOutcomes(got, recorded[:len(recorded)-1]) {
		t.Errorf("outcomes differ:\nrecorded: %q\nreplayed: %q", recorded, got)
	}
	if rec, rep := strings.Join(recLog.all(), "\n"), strings.Join(repLog.all(), "\n"); rec != rep || !strings.Contains(rec, "uncaught exception in timer") {
		t.Errorf("log lines differ, or miss the timer's exception:\nrecorded:\n%s\nreplayed:\n%s", rec, rep)
	}
}

// TestReplayOfRunsStoppedAtRandomTimes ends Run at random moments of a busy
// event loop, so that the end lands on whatever the owner goroutine was
// doing: firing a timer, settling a Go result, waiting, or reporting
// rejections. Every recording must replay to the same outcomes and log.
func TestReplayOfRunsStoppedAtRandomTimes(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	work := host.NewModule("app:work").Func("tick", host.Fn(func(ctx context.Context, d int) (int, error) {
		select {
		case <-time.After(time.Duration(d) * time.Microsecond):
			return 1, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}))
	// arm starts the countdown to the end of a recorded Run from that Run's
	// first timer, so that the end never comes before the owner goroutine
	// takes Run.
	var arm func()
	armer := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "arm", vm.FuncOf("arm", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			if arm != nil {
				arm()
				arm = nil
			}
			return ekuma.Undefined(), nil
		}))
	})
	for i := range 20 {
		var log lines
		cfg := sandbox.Config{
			Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
				import { tick } from "app:work";
				let n = 0;
				export function start() {
					setInterval(() => {
						arm();
						n++;
						if (n % 5 === 0) Promise.reject(new Error("unhandled " + n));
					}, 0);
					(async () => {
						for (;;) {
							try { n += await tick(n % 300); } catch (e) { console.log("tick", e.message); }
						}
					})();
				}
				export function count() { return n; }
			`)}}),
			Globals: []sandbox.Installer{platform.Timers(), platform.Console(), work, armer},
			Log:     slog.New(&log),
		}
		var recorded []outcome
		journal := record(t, cfg, func(sb sandbox.Sandbox) {
			mustLoad(t, sb, "main.js")
			call(t, sb, "start")
			for range 4 {
				runCtx, stop := context.WithCancel(ctx)
				var countdown *time.Timer
				arm = func() { countdown = time.AfterFunc(time.Duration(rand.IntN(1500))*time.Microsecond, stop) }
				err := sb.Run(runCtx)
				if countdown != nil {
					countdown.Stop()
				}
				stop()
				arm = nil
				recorded = append(recorded, outcomeOf("Run", "", nil, err))
				if errors.Is(err, sandbox.ErrPoisoned) {
					return // later requests are refused before the owner goroutine sees them
				}
				out, err := sb.Call(ctx, "count")
				recorded = append(recorded, outcomeOf("Call", "count", out, err))
			}
		})
		recordedLog := log.all()
		log = lines{}
		outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
		if err != nil {
			t.Fatalf("recording %d: Replay: %v\njournal:\n%s", i, err, journal)
		}
		if got := outcomesOf(outcomes)[2:]; !equalOutcomes(got, recorded) {
			t.Fatalf("recording %d: replayed outcomes\n%q\nrecorded\n%q\njournal:\n%s", i, got, recorded, journal)
		}
		if got := log.all(); !slices.Equal(got, recordedLog) {
			t.Fatalf("recording %d: replayed log\n%q\nrecorded\n%q", i, got, recordedLog)
		}
	}
}
