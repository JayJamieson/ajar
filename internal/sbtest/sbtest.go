// SPDX-License-Identifier: MIT

// Package sbtest has helpers for tests that run scripts in a sandbox.
package sbtest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/sandbox"
)

// WriteDir writes files (slash-separated names) into a new temporary directory.
func WriteDir(t testing.TB, files map[string]string) string {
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

// New builds a sandbox that is closed when the test ends. Call
// leakcheck.Check before it, so the leak check runs after the close.
func New(t testing.TB, cfg sandbox.Config) sandbox.Sandbox {
	t.Helper()
	sb, err := sandbox.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	return sb
}

// Context returns a context that ends with the test, or after 20 seconds.
func Context(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// Load loads entry or fails the test.
func Load(t testing.TB, sb sandbox.Sandbox, entry string) {
	t.Helper()
	if err := sb.Load(Context(t), entry); err != nil {
		t.Fatalf("Load(%q): %v", entry, err)
	}
}

// Args marshals Go values into Call arguments.
func Args(t testing.TB, args ...any) []json.RawMessage {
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

// Call calls fn with Go arguments and returns the result's JSON, or fails the
// test. Call it only from the test's goroutine.
func Call(t testing.TB, sb sandbox.Sandbox, fn string, args ...any) string {
	t.Helper()
	out, err := sb.Call(Context(t), fn, Args(t, args...)...)
	if err != nil {
		t.Fatalf("Call(%q): %v", fn, err)
	}
	return string(out)
}
