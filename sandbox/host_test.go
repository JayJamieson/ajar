// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// sleepGo installs sleepGo(ms, fail), a host function that waits on a Go
// goroutine through Host.Go instead of blocking the VM.
var sleepGo = sandbox.InstallerFunc(func(h sandbox.Host) error {
	vm := h.VM()
	return vm.Global().Set(context.Background(), "sleepGo", vm.FuncOf("sleepGo", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		d := time.Duration(args[0].Int()) * time.Millisecond
		fail := args[1].Truthy()
		return h.Go(func(ctx context.Context) (any, error) {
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

func TestHostGo(t *testing.T) {
	leakcheck.Check(t)
	dir := writeDir(t, map[string]string{"main.js": `
		export async function ok() { return await sleepGo(20, false); }
		export async function fail() { return await sleepGo(1, true); }
		export async function both() { return (await Promise.all([sleepGo(5, false), sleepGo(10, false)])).join(","); }
		export async function forever() { return await sleepGo(3_600_000, false); }
		export function fireAndForget() { sleepGo(30, false).then(() => { globalThis.done = true; }); }
		export function isDone() { return globalThis.done === true; }
	`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{sleepGo}})
	mustLoad(t, sb, "main.js")
	ctx := testContext(t)

	if got := call(t, sb, "ok"); got != `"slept"` {
		t.Fatalf("ok() = %s", got)
	}
	if got := call(t, sb, "both"); got != `"slept,slept"` {
		t.Fatalf("both() = %s", got)
	}
	_, err := sb.Call(ctx, "fail")
	if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || se.Message != "go side failed" {
		t.Fatalf("fail(): err = %v", err)
	}

	// A Go operation left pending by a Call keeps Run going until it settles.
	call(t, sb, "fireAndForget")
	if err := sb.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := call(t, sb, "isDone"); got != "true" {
		t.Fatalf("isDone() after Run = %s", got)
	}

	// A pending Go operation is not a stall, and Close ends it.
	errc := make(chan error, 1)
	go func() { _, err := sb.Call(ctx, "forever"); errc <- err }()
	time.Sleep(20 * time.Millisecond)
	sb.Close()
	if err := <-errc; !errors.Is(err, sandbox.ErrClosed) {
		t.Fatalf("forever(): err = %v, want ErrClosed", err)
	}
}

func TestDefineModule(t *testing.T) {
	leakcheck.Check(t)
	define := func(name string) sandbox.Installer {
		return sandbox.InstallerFunc(func(h sandbox.Host) error {
			vm := h.VM()
			return h.DefineModule(name, vm.NewSyntheticModule(name, map[string]ekuma.Value{"name": vm.ValueOf(name)}))
		})
	}
	dir := writeDir(t, map[string]string{"main.js": `
		import { name } from "app:one";
		export async function names() { return [name, (await import("app:two")).name]; }
		export async function missing() { try { await import("app:none"); } catch (e) { return e.message; } }
	`})
	lookup := sandbox.InstallerFunc(func(h sandbox.Host) error {
		if h.Module("app:one") == nil || h.Module("app:nope") != nil {
			return errors.New("Module lookup is wrong")
		}
		return nil
	})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{define("app:one"), define("app:two"), lookup}})
	mustLoad(t, sb, "main.js")
	if got := call(t, sb, "names"); got != `["app:one","app:two"]` {
		t.Fatalf("names() = %s", got)
	}
	if got := call(t, sb, "missing"); !strings.Contains(got, `no host module`) {
		t.Fatalf("missing() = %s", got)
	}

	for _, bad := range [][]sandbox.Installer{
		{define("app:one"), define("app:one")},
		{define("./rel.js")},
		{define("")},
	} {
		if sb, err := sandbox.New(sandbox.Config{Globals: bad}); err == nil {
			sb.Close()
			t.Errorf("New accepted %d installers defining a clashing or invalid name", len(bad))
		}
	}
}

func TestHostGoPanicPoisons(t *testing.T) {
	leakcheck.Check(t)
	boom := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "boom", vm.FuncOf("boom", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			return h.Go(func(context.Context) (any, error) { panic("worker bug") }), nil
		}))
	})
	dir := writeDir(t, map[string]string{"main.js": `export async function go() { try { await boom(); } catch { return "caught"; } }`})
	sb := newSandbox(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{boom}})
	mustLoad(t, sb, "main.js")
	_, err := sb.Call(testContext(t), "go")
	if !errors.Is(err, sandbox.ErrPoisoned) || !strings.Contains(err.Error(), "worker bug") {
		t.Fatalf("err = %v, want ErrPoisoned mentioning the panic", err)
	}
}
