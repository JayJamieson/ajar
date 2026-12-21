// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// slowSource serves files, taking delay to open the ones in slow, and keeps
// the window, in Unix milliseconds, in which the last slow Open ran. A delay
// of zero means wait for the context.
type slowSource struct {
	files  fstest.MapFS
	slow   map[string]time.Duration
	opened chan string // a slow Open has started

	mu         sync.Mutex
	start, end int64
}

func (s *slowSource) Open(ctx context.Context, name string) ([]byte, string, error) {
	if d, ok := s.slow[name]; ok {
		s.mu.Lock()
		s.start = time.Now().UnixMilli()
		s.mu.Unlock()
		select {
		case s.opened <- name:
		default:
		}
		var after <-chan time.Time
		if d > 0 {
			after = time.After(d)
		}
		select {
		case <-after:
		case <-ctx.Done():
			return nil, "", context.Cause(ctx)
		}
		s.mu.Lock()
		s.end = time.Now().UnixMilli()
		s.mu.Unlock()
	}
	return source.FS(s.files).Open(ctx, name)
}

func (s *slowSource) window() (start, end int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.start, s.end
}

// ticking is an entry module whose 5 ms interval keeps the time of every
// tick, and slow.js re-exports what it needs.
var ticking = fstest.MapFS{
	"main.js": {Data: []byte(`
		const ticks = [];
		setInterval(() => ticks.push(Date.now()), 5);
		export function ticksIn(from, to) { return ticks.filter(t => t >= from && t <= to).length; }
	`)},
	"slow.js":   {Data: []byte(`export { ticksIn } from "./main.js";`)},
	"fast.js":   {Data: []byte(`export function ok() { return "ok"; }`)},
	"static.js": {Data: []byte(`import "./slow.js"; export { ticksIn } from "./main.js";`)},
}

// ticksDuringSlowOpen loads main.js, runs its interval, loads entry while
// Run is active, and returns how many ticks fell strictly inside slow.js's
// Open, leaving out the milliseconds it started and ended in. A non-nil
// journal records the run.
func ticksDuringSlowOpen(t *testing.T, entry string, journal *bytes.Buffer) (ticks string, cfg sandbox.Config) {
	t.Helper()
	src := &slowSource{files: ticking, slow: map[string]time.Duration{"slow.js": 60 * time.Millisecond}, opened: make(chan string, 1)}
	cfg = sandbox.Config{Source: src}
	if journal != nil {
		cfg.Journal = journal
	}
	sb := newSandbox(t, cfg)
	mustLoad(t, sb, "main.js")
	runCtx, stopRun := context.WithCancel(testContext(t))
	runDone := make(chan error, 1)
	go func() { runDone <- sb.Run(runCtx) }()
	time.Sleep(20 * time.Millisecond) // let the interval settle into its rhythm
	mustLoad(t, sb, entry)
	start, end := src.window()
	// Only the interior: a tick in the millisecond Open started or ended
	// can fire just before the owner enters Open or just after it returns.
	ticks = call(t, sb, "ticksIn", start+1, end-1)
	stopRun()
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v; want context.Canceled", err)
	}
	t.Logf("%s: slow.js took %d ms to open; %s ticks of a 5 ms interval fell inside", entry, end-start, ticks)
	if err := sb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return ticks, cfg
}

// TestSlowEntryFetchDoesNotStallTimers is the measured case from
// docs/EKUMA-PATCHES.md, item 3, with the slow module as Load's entry: a
// 5 ms interval keeps firing while the entry's Open takes 60 ms.
func TestSlowEntryFetchDoesNotStallTimers(t *testing.T) {
	leakcheck.Check(t)
	ticks, _ := ticksDuringSlowOpen(t, "slow.js", nil)
	var n int
	json.Unmarshal([]byte(ticks), &n)
	if n < 6 {
		t.Errorf("%d ticks of a 5 ms interval fell inside a 60 ms entry fetch; want 6 or more", n)
	}
}

// TestSlowStaticImportStillStallsTimers is the control, and documents the
// limit: a slow module imported statically by the entry is read by Ekuma's
// synchronous loader on the owner goroutine, so the interval stops while it
// is read.
func TestSlowStaticImportStillStallsTimers(t *testing.T) {
	leakcheck.Check(t)
	ticks, _ := ticksDuringSlowOpen(t, "static.js", nil)
	var n int
	json.Unmarshal([]byte(ticks), &n)
	if n > 0 {
		t.Errorf("%d ticks fell inside a 60 ms static import; the loader no longer blocks, so update the limit in the docs", n)
	}
}

// TestSlowEntryFetchReplays records a Load whose entry fetch lets the
// interval fire, and replays it: the journal records where the fetch
// settled, so the replay takes the ticks in the same order.
func TestSlowEntryFetchReplays(t *testing.T) {
	leakcheck.Check(t)
	var journal bytes.Buffer
	_, cfg := ticksDuringSlowOpen(t, "slow.js", &journal)
	cfg.Journal = nil
	cfg.Globals = newSandboxGlobals()
	if _, err := sandbox.Replay(testContext(t), cfg, bytes.NewReader(journal.Bytes())); err != nil {
		t.Fatalf("Replay: %v", err)
	}
}

// TestCloseDuringSlowEntryFetch closes a sandbox while its Load waits for an
// entry whose Open waits for its context.
func TestCloseDuringSlowEntryFetch(t *testing.T) {
	leakcheck.Check(t)
	src := &slowSource{files: ticking, slow: map[string]time.Duration{"fast.js": 0}, opened: make(chan string, 1)}
	sb := newSandbox(t, sandbox.Config{Source: src})
	loaded := make(chan error, 1)
	go func() { loaded <- sb.Load(testContext(t), "fast.js") }()
	<-src.opened
	start := time.Now()
	if err := sb.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("Close took %v during an entry fetch", el)
	}
	if err := <-loaded; !errors.Is(err, sandbox.ErrClosed) {
		t.Errorf("Load = %v; want ErrClosed", err)
	}
}

// TestDeadlineDuringSlowEntryFetch ends a Load while its entry is being
// fetched. No JavaScript ran, so the sandbox is not poisoned and a later
// Load works.
func TestDeadlineDuringSlowEntryFetch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limit  time.Duration // Limits.Deadline
		ctxTTL time.Duration // the Load's own context
	}{
		{"Limits.Deadline", 50 * time.Millisecond, 0},
		{"context deadline", 0, 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leakcheck.Check(t)
			src := &slowSource{files: ticking, slow: map[string]time.Duration{"slow.js": 0}, opened: make(chan string, 1)}
			var journal bytes.Buffer
			cfg := sandbox.Config{Source: src, Journal: &journal}
			cfg.Limits.Deadline = tc.limit
			sb := newSandbox(t, cfg)
			ctx := testContext(t)
			if tc.ctxTTL > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.ctxTTL)
				defer cancel()
			}
			err := sb.Load(ctx, "slow.js")
			if !errors.Is(err, sandbox.ErrDeadline) {
				t.Errorf("Load = %v; want ErrDeadline", err)
			}
			if errors.Is(err, sandbox.ErrPoisoned) || sb.Poisoned() {
				t.Errorf("Load = %v, Poisoned = %v; a deadline before any JavaScript ran must not poison", err, sb.Poisoned())
			}
			mustLoad(t, sb, "fast.js")
			if got := call(t, sb, "ok"); got != `"ok"` {
				t.Errorf("ok() = %s after the stopped Load", got)
			}
			if err := sb.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			cfg.Journal = nil
			cfg.Globals = newSandboxGlobals()
			if _, err := sandbox.Replay(testContext(t), cfg, bytes.NewReader(journal.Bytes())); err != nil {
				t.Errorf("Replay: %v", err)
			}
		})
	}
}

// newSandboxGlobals is what newSandbox installs, for a replay of its run.
func newSandboxGlobals() []sandbox.Installer { return []sandbox.Installer{platform.Core()} }
