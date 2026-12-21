// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// panickyHandler panics on every record it is given.
type panickyHandler struct{}

func (panickyHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (panickyHandler) Handle(context.Context, slog.Record) error { panic("handler bug") }
func (h panickyHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h panickyHandler) WithGroup(string) slog.Handler           { return h }

// TestPanickingLogHandler gives a sandbox a log handler that panics on
// every record. Console lines are dropped, the program keeps running, the
// sandbox is not poisoned, and the panic is reported once on os.Stderr.
func TestPanickingLogHandler(t *testing.T) {
	leakcheck.Check(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	var report bytes.Buffer
	read := make(chan struct{})
	go func() { report.ReadFrom(r); close(read) }()
	restore := func() {
		if os.Stderr == w {
			os.Stderr = saved
			w.Close()
			<-read
			r.Close()
		}
	}
	t.Cleanup(restore)

	sb := newSandbox(t, sandbox.Config{
		Source: source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function say(m) { console.warn(m); return m; }`)}}),
		Log:    slog.New(panickyHandler{}),
	})
	mustLoad(t, sb, "main.js")
	for range 3 {
		if got := call(t, sb, "say", "hello"); got != `"hello"` {
			t.Fatalf("say = %s", got)
		}
	}
	if sb.Poisoned() {
		t.Error("a panicking log handler poisoned the sandbox")
	}
	if err := sb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	restore()
	if got := strings.Count(report.String(), "ajar: a log handler panicked"); got != 1 {
		t.Errorf("%d reports of the panic; want 1:\n%s", got, report.String())
	}
}
