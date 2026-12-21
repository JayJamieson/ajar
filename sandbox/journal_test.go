// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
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

func TestJournalRefusesGostd(t *testing.T) {
	leakcheck.Check(t)
	cfg := sandbox.Config{Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{})}}
	sb, err := sandbox.New(cfg)
	if err != nil {
		t.Fatalf("New without a journal: %v", err)
	}
	sb.Close()

	cfg.Journal = io.Discard
	sb, err = sandbox.New(cfg)
	if err == nil {
		sb.Close()
		t.Fatal("New with a journal and gostd succeeded")
	}
	if !strings.Contains(err.Error(), "Globals[1] cannot be recorded") || !strings.Contains(err.Error(), "Go-side state") {
		t.Errorf("error = %v; want it to name Globals[1] and gostd's reason", err)
	}
}

// failWriter accepts n bytes, then fails every write.
type failWriter struct{ n int }

var errJournalFull = errors.New("journal full")

func (w *failWriter) Write(p []byte) (int, error) {
	if len(p) > w.n {
		k := w.n
		w.n = 0
		return k, errJournalFull
	}
	w.n -= len(p)
	return len(p), nil
}

func TestJournalWriteErrorFromClose(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `export function f(x) { return x * 2; }`})
	sb, err := sandbox.New(sandbox.Config{Source: source.Dir(dir), Journal: &failWriter{n: 10}})
	if err != nil {
		t.Fatal(err)
	}
	mustLoad(t, sb, "main.js")
	for i := range 3 {
		if got := call(t, sb, "f", i); got != []string{"0", "2", "4"}[i] {
			t.Errorf("f(%d) = %s while the journal fails", i, got)
		}
	}
	if err := sb.Close(); !errors.Is(err, errJournalFull) {
		t.Errorf("Close = %v; want the journal's write error", err)
	}
	if err := sb.Close(); !errors.Is(err, errJournalFull) {
		t.Errorf("second Close = %v; want the same error", err)
	}
}

const sameRunJS = `
import { twice } from "app:calc";
export async function run() {
	const out = [Date.now(), Math.random(), crypto.randomUUID(), performance.now()];
	await new Promise((resolve) => setTimeout(resolve, 5));
	out.push(Date.now(), await twice(21), Math.random());
	console.log("ran", out.length);
	return out;
}
`

// TestJournalDoesNotChangeTheRun runs the same script with a fake clock and
// a seeded random source, with and without a journal, and expects the same
// results and console lines.
func TestJournalDoesNotChangeTheRun(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": sameRunJS})
	calc := host.NewModule("app:calc").Func("twice", host.Fn(func(_ context.Context, n int) (int, error) { return 2 * n, nil }))
	run := func(journal io.Writer) (string, string) {
		t.Helper()
		fake := clock.NewFake(time.Unix(1_700_000_000, 0))
		logs := &logBuf{}
		sb, err := sandbox.New(sandbox.Config{
			Source:  source.Dir(dir),
			Globals: []sandbox.Installer{platform.Core(), calc},
			Clock:   fake,
			Rand:    rand.NewChaCha8([32]byte{7}),
			Log:     logs.logger(),
			Name:    "same",
			Journal: journal,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sb.Close()
		mustLoad(t, sb, "main.js")
		res := make(chan string, 1)
		go func() {
			out, err := sb.Call(testContext(t), "run")
			if err != nil {
				t.Errorf("run: %v", err)
			}
			res <- string(out)
		}()
		waitFor(t, "the timer", func() bool { return fake.Timers() > 0 })
		fake.Advance(5 * time.Millisecond)
		return <-res, logs.String()
	}
	plainOut, plainLog := run(nil)
	var journal bytes.Buffer
	recOut, recLog := run(&journal)
	if recOut != plainOut || recLog != plainLog {
		t.Errorf("recording changed the run:\nwithout: %s\n%s\nwith:    %s\n%s", plainOut, plainLog, recOut, recLog)
	}
	if journal.Len() == 0 {
		t.Error("the journal is empty")
	}
}

// heldWriter collects writes, which wait until release is closed.
type heldWriter struct {
	release chan struct{}
	buf     bytes.Buffer
}

func (w *heldWriter) Write(p []byte) (int, error) {
	<-w.release
	return w.buf.Write(p)
}

// TestJournalBehindItsWriterIsIncomplete holds the journal's writer while a
// call reports more than 64 MiB of effects. The call finishes, and once the
// writer moves, Close reports the journal incomplete, which it is: it ends
// before the call's last effect and has no close line.
func TestJournalBehindItsWriterIsIncomplete(t *testing.T) {
	leakcheck.Check(t)
	const effects, size = 72, 1 << 20
	big := strings.Repeat("x", size)
	loud := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "loud", vm.FuncOf("loud", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			h.Effect("loud", big)
			return ekuma.Undefined(), nil
		}))
	})
	w := &heldWriter{release: make(chan struct{})}
	w.buf.Grow(effects * size) // so that no Write is slow enough for Close to give up on it
	sb, err := sandbox.New(sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f(n) { for (let i = 0; i < n; i++) loud(); return n; }`)}}),
		Globals: []sandbox.Installer{loud},
		Journal: w,
	})
	if err != nil {
		t.Fatal(err)
	}
	mustLoad(t, sb, "main.js")
	if got := call(t, sb, "f", effects); got != "72" {
		t.Errorf("f(%d) = %s while the journal's writer is held", effects, got)
	}
	close(w.release)
	if err := sb.Close(); err == nil {
		t.Error("Close = nil; want the journal reported incomplete")
	}
	journal := w.buf.Bytes()
	if n := bytes.Count(journal, []byte(`"name":"loud"`)); n == 0 || n >= effects {
		t.Errorf("the journal has %d of the %d effects; want a prefix", n, effects)
	}
	if bytes.Contains(journal, []byte(`{"k":"close"}`)) {
		t.Error("an incomplete journal has a close line")
	}
}

// TestJournalWritesARequestServedDuringRun makes a call while Run waits on a
// long timer, and expects the call in the written journal before Run ends.
func TestJournalWritesARequestServedDuringRun(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	journal, logs := &logBuf{}, &logBuf{}
	sb := newSandbox(t, sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`
			export function hold() { setTimeout(() => console.log("running"), 20); setTimeout(() => {}, 60_000); }
			export function f() { return 7; }
		`)}}),
		Log:     logs.logger(),
		Journal: journal,
	})
	mustLoad(t, sb, "main.js")
	call(t, sb, "hold")
	runCtx, stop := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- sb.Run(runCtx) }()
	waitFor(t, "Run to fire the first timer", func() bool { return strings.Contains(logs.String(), "running") })
	call(t, sb, "f")
	waitFor(t, "the call's result in the journal", func() bool { return strings.Contains(journal.String(), `"k":"done","n":4,"r":7`) })
	stop()
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v; want context.Canceled", err)
	}
}
