// SPDX-License-Identifier: MIT

package sandbox_test

// Reproductions from the M5 review of record and replay. Each test fails on
// the code it was written against (m5-hardening at 3de231c) and passes once
// the finding it names is fixed.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// TestReviewReplayChargesHostResultBytes records a call that a host
// function's result pushes over Limits.MaxBridgeBytes. host charges the
// result's bytes inside its Host.Go work, which a replay never runs, so the
// replay's budget is short by those bytes, the call succeeds, and a faithful
// journal of unchanged code is reported as a divergence.
func TestReviewReplayChargesHostResultBytes(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	big := strings.Repeat("x", 1000)
	kv := host.NewModule("app:kv").Func("get", host.Fn(func(context.Context, struct{}) (string, error) { return big, nil }))
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`import { get } from "app:kv"; export async function f() { return await get(); }`)}}),
		Globals: []sandbox.Installer{kv},
		Limits:  limits.Call{MaxBridgeBytes: 1500},
	}
	var callErr error
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		_, callErr = sb.Call(ctx, "f")
	})
	if _, ok := errors.AsType[*limits.Error](callErr); !ok {
		t.Fatalf("recorded f() = %v; want a *limits.Error (the 1002-byte result counted twice is over 1500)", callErr)
	}
	outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	if err != nil {
		t.Errorf("Replay of an unchanged run: %.200s...", err)
	}
	if len(outcomes) == 2 {
		t.Logf("replayed f() = %.20s... %v", outcomes[1].Result, outcomes[1].Err)
	}
}

// TestReviewNestedGostdSlipsPastTheRefusal wraps gostd's installer in an
// InstallerFunc, as a consumer bundling its installers (like platform.Core)
// would. checkReplayable looks only at the top level of Config.Globals, so
// New records gostd and Replay replays it, and the replay's synchronous
// trySend really sends on a channel that Go owns.
func TestReviewNestedGostdSlipsPastTheRefusal(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	inbox := gostd.NewChan[int](10)
	bundle := sandbox.InstallerFunc(func(h sandbox.Host) error {
		return gostd.Install(gostd.Options{Grant: map[string]any{"inbox": inbox}}).Install(h)
	})
	cfg := sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
			import { inbox } from "ajar:go/granted";
			export function f() { return inbox.trySend(1); }
		`)}}),
		Globals: []sandbox.Installer{platform.Core(), bundle},
		Log:     slog.New(slog.DiscardHandler),
	}
	var journal bytes.Buffer
	cfg.Journal = &journal
	sb, err := sandbox.New(cfg)
	if err == nil {
		mustLoad(t, sb, "main.js")
		call(t, sb, "f")
		sb.Close()
		t.Errorf("New with a Journal accepted gostd inside an InstallerFunc; want it refused as when it is listed directly")
	} else {
		return // fixed
	}
	cfg.Journal = nil
	if _, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal.Bytes())); err == nil {
		t.Errorf("Replay with gostd inside an InstallerFunc succeeded")
	}
	if n := inbox.Len(); n != 1 {
		t.Errorf("inbox holds %d values after the recording and the replay; the replay sent on a Go channel", n)
	}
}

// blockingWriter blocks every Write until release is closed.
type blockingWriter struct{ release chan struct{} }

func (w blockingWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}

// TestReviewBlockingJournalBlocksTheOwner gives the sandbox a journal whose
// writer stalls, such as a pipe or a network stream that has stopped
// draining. The owner goroutine writes and flushes the journal itself, so a
// Load ignores its context, Limits.Deadline cannot stop it, and Close does
// not return until the writer moves again.
func TestReviewBlockingJournalBlocksTheOwner(t *testing.T) {
	leakcheck.Check(t)
	w := blockingWriter{make(chan struct{})}
	unblocked := false
	unblock := func() {
		if !unblocked {
			unblocked = true
			close(w.release)
		}
	}
	defer unblock()
	sb, err := sandbox.New(sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export {};`)}}),
		Limits:  limits.Call{Deadline: 50 * time.Millisecond},
		Journal: w,
	})
	if err != nil {
		t.Fatal(err)
	}
	loadCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	loaded := make(chan error, 1)
	go func() { loaded <- sb.Load(loadCtx, "main.js") }()
	returned := false
	select {
	case err := <-loaded:
		returned = true
		t.Logf("Load returned %v", err)
	case <-time.After(2 * time.Second):
		t.Errorf("Load did not return 2s after its 100ms context and 50ms deadline ended: the owner is blocked writing the journal")
	}
	closed := make(chan error, 1)
	go func() { closed <- sb.Close() }()
	select {
	case err := <-closed:
		if err == nil {
			t.Errorf("Close = nil while the journal writer is stalled; want the journal reported incomplete")
		}
		closed <- err
	case <-time.After(time.Second):
		t.Errorf("Close did not return within 1s while the journal writer is stalled")
	}
	unblock()
	<-closed
	if !returned {
		<-loaded
	}
}

// flagger installs flag(), a synchronous native that reads *on. Its value
// is not journaled: a replay calls it again.
func flagger(on *atomic.Bool) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "flag", vm.FuncOf("flag", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return on.Load(), nil
		}))
	})
}

// TestReviewReplayRunsPastTheRecordedDeadline records a call that returns at
// once under a 100ms Limits.Deadline. In the replay a synchronous native
// returns another value and the same code spins without reading the journal.
// The journal's header holds the deadline, but the replay ignores it, so only
// Replay's own context ends the replay, and with context.Background it never
// returns. The difference is never reported as a Divergence.
func TestReviewReplayRunsPastTheRecordedDeadline(t *testing.T) {
	leakcheck.Check(t)
	var on atomic.Bool
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f() { while (flag()) {} return 1; }`)}}),
		Globals: []sandbox.Installer{flagger(&on)},
		Limits:  limits.Call{Deadline: 100 * time.Millisecond},
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		call(t, sb, "f")
	})
	on.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	el := time.Since(start)
	var d *sandbox.Divergence
	if !errors.As(err, &d) || el > time.Second {
		t.Errorf("Replay = %v after %v; want a *Divergence soon after the recorded 100ms deadline", err, el.Round(time.Millisecond))
	}
}

// TestReviewReplayOfAJournalWithoutItsEnd deletes the end line of a call
// that a deadline stopped in JavaScript. Nothing tells the replay to stop the
// spin, so it runs until Replay's context ends.
func TestReviewReplayOfAJournalWithoutItsEnd(t *testing.T) {
	leakcheck.Check(t)
	cfg := sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function spin() { for (;;); }`)}}),
		Log:    slog.New(slog.DiscardHandler),
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		deadline, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := sb.Call(deadline, "spin"); !errors.Is(err, sandbox.ErrDeadline) {
			t.Fatalf("spin: %v", err)
		}
	})
	end := lineOf(t, journal, `"k":"end"`, `"at":"js"`)
	ls := strings.Split(string(journal), "\n")
	edited := strings.Join(append(ls[:end-1:end-1], ls[end:]...), "\n")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := sandbox.Replay(ctx, cfg, strings.NewReader(edited))
	el := time.Since(start)
	var d *sandbox.Divergence
	if !errors.As(err, &d) || el > time.Second {
		t.Errorf("Replay of a journal without the call's end = %v after %v; want a prompt *Divergence", err, el.Round(time.Millisecond))
	}
}

// TestReviewEffectInACleanup has an installer report an effect from a
// Host.Cleanup, on the owner goroutine as Effect asks. release writes the
// close line and flushes the journal before it runs the cleanups, so the
// recording loses the effect, and the replay, which runs the same cleanup
// after the journal's close, reports a divergence for an unchanged run.
func TestReviewEffectInACleanup(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	closer := sandbox.InstallerFunc(func(h sandbox.Host) error {
		h.Cleanup(func() { h.Effect("app:conn.close", "") })
		return nil
	})
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f() { return 1; }`)}}),
		Globals: []sandbox.Installer{closer},
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		call(t, sb, "f")
	})
	if !bytes.Contains(journal, []byte("app:conn.close")) {
		t.Errorf("the journal has no line for the cleanup's effect:\n%s", journal)
	}
	if _, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal)); err != nil {
		t.Errorf("Replay of an unchanged run: %v", err)
	}
}

// TestReviewReplayDropsALaterNativesLog extends
// TestReplayKeepsLogsAfterTheLastEvent: the call's last event is noisy's
// effect, and a second native, quiet, logs through Host.Log without an
// effect before the call spins into its deadline. The replay ends the call's
// context as noisy returns, so quiet never runs and its line is missing.
// Replay documents that it compares only effects and results, so it reports
// no difference, and the replay logs nothing the recording did not.
func TestReviewReplayDropsALaterNativesLog(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	var log lines
	natives := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		g := vm.Global()
		if err := g.Set(context.Background(), "noisy", vm.FuncOf("noisy", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			h.Effect("noisy", "")
			return ekuma.Undefined(), nil
		})); err != nil {
			return err
		}
		return g.Set(context.Background(), "quiet", vm.FuncOf("quiet", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
			h.Log().InfoContext(ctx, "quiet ran")
			return ekuma.Undefined(), nil
		}))
	})
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f() { noisy(); quiet(); for (;;) {} }`)}}),
		Globals: []sandbox.Installer{natives},
		Log:     slog.New(&log),
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		callCtx, stop := context.WithTimeout(ctx, 20*time.Millisecond)
		defer stop()
		if _, err := sb.Call(callCtx, "f"); !errors.Is(err, sandbox.ErrPoisoned) {
			t.Fatalf("f = %v; want ErrPoisoned", err)
		}
	})
	recorded := log.all()
	log = lines{}
	if _, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal)); err != nil {
		t.Fatalf("Replay of an unchanged run: %v", err)
	}
	for _, l := range log.all() {
		if !slices.Contains(recorded, l) {
			t.Errorf("the replay logged %q, which the recording %q did not", l, recorded)
		}
	}
}

// TestReviewReplayOfGCDependentRun records a run in which a WeakRef's target
// is collected and a FinalizationRegistry callback logs between two calls.
// Ekuma backs both with Go weak pointers and cleanups, so what a script sees
// depends on when Go's collector ran. The journal records neither, and an
// unchanged run diverges when the replay's collector does not run at the
// same point. Replay documents this: the replay is a Divergence, or, if its
// collector ran at the same points, the same run.
func TestReviewReplayOfGCDependentRun(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	cfg := sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
			let w;
			const reg = new FinalizationRegistry((held) => console.log("finalized", held));
			export function make() { w = new WeakRef({}); reg.register({}, "tmp"); return 1; }
			export function check() { return typeof w.deref(); }
		`)}}),
		Globals: []sandbox.Installer{platform.Console()},
	}
	var got string
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		call(t, sb, "make")
		runtime.GC()
		runtime.GC()
		got = call(t, sb, "check")
	})
	t.Logf("recorded check() = %s", got)
	outcomes, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal))
	var d *sandbox.Divergence
	switch {
	case errors.As(err, &d):
		t.Logf("the replay diverged, as Replay documents: %v", err)
	case err != nil:
		t.Errorf("Replay = %v; want nil or a *Divergence", err)
	case len(outcomes) != 3 || string(outcomes[2].Result) != got:
		t.Errorf("Replay = nil with outcomes %v; want check() = %s as recorded", outcomes, got)
	}
}

// TestReviewStallProbeReadsTheClock has a Host.GoWait whose blocked
// function reads Host.Clock. Both are on the owner goroutine, which the
// Journal and GoWait docs allow, so the recording journals the reading. A
// replay takes the idle decision from the journal and never calls blocked,
// so it does not consume the reading and an unchanged run diverges. (The
// recording's probe count and order also follow Go's map iteration order in
// stalled, so a replay could not repeat them either.)
func TestReviewStallProbeReadsTheClock(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	waiter := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		wait := vm.FuncOf("wait", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			deadline := h.Clock().Now().Add(time.Hour)
			return h.GoWait(
				func(ctx context.Context) (any, error) { <-ctx.Done(); return nil, ctx.Err() },
				func() bool { return h.Clock().Now().Before(deadline) },
			), nil
		})
		return h.DefineModule("app:wait", vm.NewSyntheticModule("app:wait", map[string]ekuma.Value{"wait": wait}))
	})
	cfg := sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`import { wait } from "app:wait"; export async function f() { await wait(); }`)}}),
		Globals: []sandbox.Installer{waiter},
	}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		if _, err := sb.Call(ctx, "f"); !errors.Is(err, sandbox.ErrStalled) {
			t.Fatalf("f = %v; want ErrStalled", err)
		}
	})
	if _, err := sandbox.Replay(ctx, cfg, bytes.NewReader(journal)); err != nil {
		t.Errorf("Replay of an unchanged run: %v", err)
	}
}
