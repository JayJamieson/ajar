// SPDX-License-Identifier: MIT

package sandbox_test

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
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// TestReplayOfAv020Journal replays a journal whose header carries v0.2.0's
// limits. Without budgets it replays. With one it fails and says why.
func TestReplayOfAv020Journal(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	cfg := sandbox.Config{Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f() { return 1; }`)}})}
	journal := record(t, cfg, func(sb sandbox.Sandbox) {
		mustLoad(t, sb, "main.js")
		if _, err := sb.Call(ctx, "f"); err != nil {
			t.Fatal(err)
		}
	})
	withLimits := func(limits string) []byte {
		return bytes.Replace(journal, []byte(`"k":"hdr",`), []byte(`"k":"hdr","limits":`+limits+`,`), 1)
	}
	if _, err := sandbox.Replay(ctx, cfg, bytes.NewReader(withLimits(`{"Deadline":50000000,"MaxHostCalls":0,"MaxBridgeBytes":0}`))); err != nil {
		t.Errorf("Replay of a v0.2.0 journal without budgets: %v", err)
	}
	_, err := sandbox.Replay(ctx, cfg, bytes.NewReader(withLimits(`{"Deadline":0,"MaxHostCalls":3,"MaxBridgeBytes":0}`)))
	if err == nil || !strings.Contains(err.Error(), "MaxHostCalls 3") || !strings.Contains(err.Error(), "removed") {
		t.Errorf("Replay of a v0.2.0 journal with a budget returned %v, want an error naming the removed budget", err)
	}
}

// TestJournalRefusesNestedGostd wraps gostd's installer in an
// InstallerFunc, as a consumer bundling its installers would. New with a
// Journal refuses it as it refuses gostd listed directly.
func TestJournalRefusesNestedGostd(t *testing.T) {
	leakcheck.Check(t)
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
		sb.Close()
		t.Fatal("New with a Journal accepted gostd inside an InstallerFunc; want it refused as when it is listed directly")
	}
}

// blockingWriter blocks every Write until release is closed.
type blockingWriter struct{ release chan struct{} }

func (w blockingWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}

// TestBlockingJournalDoesNotBlockTheSandbox gives the sandbox a journal whose
// writer stalls, like a pipe nobody drains. Load still ends with its context,
// and Close returns and reports the journal incomplete.
func TestBlockingJournalDoesNotBlockTheSandbox(t *testing.T) {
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
		Source:      source.FS(fstest.MapFS{"main.js": {Data: []byte(`export {};`)}}),
		CallTimeout: 50 * time.Millisecond,
		Journal:     w,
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

// TestReplayStopsPastTheRecordedDeadline records a call that returns at
// once under a 100ms CallTimeout. In the replay an unjournaled native
// makes it spin, and Replay reports a Divergence soon after the recorded
// deadline.
func TestReplayStopsPastTheRecordedDeadline(t *testing.T) {
	leakcheck.Check(t)
	var on atomic.Bool
	cfg := sandbox.Config{
		Source:      source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f() { while (flag()) {} return 1; }`)}}),
		Globals:     []sandbox.Installer{flagger(&on)},
		CallTimeout: 100 * time.Millisecond,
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

// TestReplayOfAJournalWithoutItsEnd deletes the end line of a call
// that a deadline stopped in JavaScript. The replay reports a Divergence
// instead of spinning until Replay's context ends.
func TestReplayOfAJournalWithoutItsEnd(t *testing.T) {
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

// TestEffectInACleanupReplays has an installer report an effect from a
// Host.Cleanup. The journal keeps the effect, and the replay matches it.
func TestEffectInACleanupReplays(t *testing.T) {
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

// TestReplayMayDropALogAfterTheLastEvent extends
// TestReplayKeepsLogsAfterTheLastEvent with a second native, quiet, that
// logs without an effect after the call's last event. The replay may stop
// before quiet runs, as Replay documents, but logs nothing the recording did
// not.
func TestReplayMayDropALogAfterTheLastEvent(t *testing.T) {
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

// TestReplayOfGCDependentRun records a run in which a WeakRef's target
// is collected and a FinalizationRegistry callback logs between two calls.
// Ekuma backs both with Go weak pointers and cleanups, so the replay is a
// Divergence unless its collector runs at the same points.
func TestReplayOfGCDependentRun(t *testing.T) {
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

// TestStallProbeClockReadIsNotJournaled has a Host.GoWait whose blocked
// function reads Host.Clock. A replay never calls blocked, so the recording
// must not journal that reading.
func TestStallProbeClockReadIsNotJournaled(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	waiter := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		wait := vm.FuncOf("wait", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
			deadline := h.Clock().Now().Add(time.Hour)
			return h.GoWait(ctx,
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
