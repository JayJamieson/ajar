// SPDX-License-Identifier: MIT

package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// installSleep adds sleepGo(ms, fail), a host function that waits on a Go
// goroutine and settles its promise through the completions channel.
func installSleep(t *testing.T, sb Sandbox) {
	t.Helper()
	s := sb.(*sandbox)
	err := s.do(context.Background(), func(ctx context.Context) error {
		return s.vm.Global().Set(ctx, "sleepGo", s.vm.FuncOf("sleepGo", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			d := time.Duration(args[0].Int()) * time.Millisecond
			fail := args[1].Truthy()
			return s.goAsync(func(ctx context.Context) (any, error) {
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
	if err != nil {
		t.Fatal(err)
	}
}

func TestGoCompletions(t *testing.T) {
	leakcheck.Check(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(`
		export async function ok() { return await sleepGo(20, false); }
		export async function fail() { return await sleepGo(1, true); }
		export async function both() { return (await Promise.all([sleepGo(5, false), sleepGo(10, false)])).join(","); }
		export async function forever() { return await sleepGo(3_600_000, false); }
	`), 0o644); err != nil {
		t.Fatal(err)
	}
	sb, err := New(Config{Source: source.Dir(dir)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	installSleep(t, sb)
	ctx := context.Background()
	if err := sb.Load(ctx, "main.js"); err != nil {
		t.Fatal(err)
	}

	if out, err := sb.Call(ctx, "ok"); err != nil || string(out) != `"slept"` {
		t.Fatalf("ok() = %s, %v", out, err)
	}
	if out, err := sb.Call(ctx, "both"); err != nil || string(out) != `"slept,slept"` {
		t.Fatalf("both() = %s, %v", out, err)
	}
	_, err = sb.Call(ctx, "fail")
	if se, ok := errors.AsType[*ScriptError](err); !ok || se.Message != "go side failed" {
		t.Fatalf("fail(): err = %v", err)
	}

	// A pending Go operation is not a stall, and Close ends it.
	errc := make(chan error, 1)
	go func() { _, err := sb.Call(ctx, "forever"); errc <- err }()
	time.Sleep(20 * time.Millisecond)
	sb.Close()
	if err := <-errc; !errors.Is(err, ErrClosed) {
		t.Fatalf("forever(): err = %v, want ErrClosed", err)
	}
	if err != nil && strings.Contains(err.Error(), "never settle") {
		t.Fatal("a pending Go operation was reported as a stall")
	}
}
