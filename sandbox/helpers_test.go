// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
)

// writeDir writes files (slash-separated names) into a new temporary directory.
func writeDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// newSandbox builds a sandbox with platform.Core() installed ahead of
// cfg.Globals, closed when the test ends. Call leakcheck.Check before it, so
// the leak check runs after the close.
func newSandbox(t *testing.T, cfg sandbox.Config) sandbox.Sandbox {
	t.Helper()
	cfg.Globals = append([]sandbox.Installer{platform.Core()}, cfg.Globals...)
	sb, err := sandbox.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	return sb
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func mustLoad(t *testing.T, sb sandbox.Sandbox, entry string) {
	t.Helper()
	if err := sb.Load(testContext(t), entry); err != nil {
		t.Fatalf("Load(%q): %v", entry, err)
	}
}

// call calls fn with Go arguments marshalled to JSON and returns the result
// as a string of JSON.
func call(t *testing.T, sb sandbox.Sandbox, fn string, args ...any) string {
	t.Helper()
	out, err := sb.Call(testContext(t), fn, jsonArgs(t, args...)...)
	if err != nil {
		t.Fatalf("Call(%q): %v", fn, err)
	}
	return string(out)
}

func jsonArgs(t *testing.T, args ...any) []json.RawMessage {
	t.Helper()
	raw := make([]json.RawMessage, len(args))
	for i, a := range args {
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		raw[i] = b
	}
	return raw
}

// logBuf collects slog output from the sandbox goroutine.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuf) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
}

// waitFor polls cond until it holds or the test's patience runs out.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}
