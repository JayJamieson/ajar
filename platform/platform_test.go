// SPDX-License-Identifier: MIT

package platform_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// load builds a sandbox over one main.js, loads it, and closes it when the
// test ends.
func load(t *testing.T, mainJS string, cfg sandbox.Config) sandbox.Sandbox {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(mainJS), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Source = source.Dir(dir)
	sb, err := sandbox.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	if err := sb.Load(context.Background(), "main.js"); err != nil {
		t.Fatal(err)
	}
	return sb
}

func call(t *testing.T, sb sandbox.Sandbox, fn string, args ...any) string {
	t.Helper()
	raw := make([]json.RawMessage, len(args))
	for i, a := range args {
		raw[i], _ = json.Marshal(a)
	}
	out, err := sb.Call(context.Background(), fn, raw...)
	if err != nil {
		t.Fatalf("Call(%q): %v", fn, err)
	}
	return string(out)
}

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

func TestCoreInstallsConsoleAndTimers(t *testing.T) {
	leakcheck.Check(t)
	// Every global the Contracts list.
	sb := load(t, `export const kinds = () => [
		console, setTimeout, setInterval, clearTimeout, clearInterval, queueMicrotask, URL, URLSearchParams,
		TextEncoder, TextDecoder, structuredClone, atob, btoa, performance.now, crypto.getRandomValues, crypto.randomUUID,
	].map((v) => typeof v);`,
		sandbox.Config{Globals: []sandbox.Installer{platform.Core()}})
	want := `["object"` + strings.Repeat(`,"function"`, 15) + `]`
	if got := call(t, sb, "kinds"); got != want {
		t.Fatalf("kinds() = %s\nwant      %s", got, want)
	}
}

func TestConsoleAlone(t *testing.T) {
	leakcheck.Check(t)
	sb := load(t, `export const kinds = () => [typeof console, typeof setTimeout];`,
		sandbox.Config{Globals: []sandbox.Installer{platform.Console()}})
	if got := call(t, sb, "kinds"); got != `["object","undefined"]` {
		t.Fatalf("kinds() = %s", got)
	}
}

func TestConsoleLevels(t *testing.T) {
	leakcheck.Check(t)
	const mainJS = `
		console.log("log", 1, { a: [1, 2] }, null, undefined, 5n);
		console.info("info");
		console.warn("warn");
		console.error("error", new TypeError("boom"));
		console.debug("debug");
	`
	logs := &logBuf{}
	load(t, mainJS, sandbox.Config{Log: logs.logger(), Name: "c1", Globals: []sandbox.Installer{platform.Console()}})
	out := logs.String()
	for _, want := range []string{
		`level=INFO msg="log 1 {\"a\":[1,2]} null undefined 5n" sandbox=c1`,
		`level=INFO msg=info sandbox=c1`,
		`level=WARN msg=warn sandbox=c1`,
		`level=ERROR msg="error TypeError: boom`,
		`level=DEBUG msg=debug sandbox=c1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\nin:\n%s", want, out)
		}
	}
}

func TestTimerOrderAndClear(t *testing.T) {
	leakcheck.Check(t)
	const mainJS = `
		const log = [];
		setTimeout(() => log.push("30"), 30);
		setTimeout(() => log.push("10a"), 10);
		setTimeout(() => log.push("10b"), 10);
		const gone = setTimeout(() => log.push("cleared"), 5);
		clearTimeout(gone);
		let n = 0;
		const iv = setInterval(() => { log.push("iv" + ++n); if (n === 2) clearInterval(iv); }, 8);
		setTimeout(() => setTimeout(() => log.push("nested0"), 0), 20);
		export function get() { return log; }
		export function pending() {
			clearTimeout("not a number");
			return typeof setTimeout(() => {}, 1e12);
		}
	`
	clk := clock.NewFake(time.Unix(0, 0))
	sb := load(t, mainJS, sandbox.Config{Clock: clk, Globals: []sandbox.Installer{platform.Timers()}})
	for range 40 {
		clk.Advance(time.Millisecond)
		call(t, sb, "get")
	}
	want := `["iv1","10a","10b","iv2","nested0","30"]`
	if got := call(t, sb, "get"); got != want {
		t.Fatalf("order = %s\nwant    %s", got, want)
	}
	if got := call(t, sb, "pending"); got != `"number"` {
		t.Fatalf("pending() = %s", got)
	}
}
