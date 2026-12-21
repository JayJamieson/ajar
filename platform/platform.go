// SPDX-License-Identifier: MIT

// Package platform installs the web-platform globals that scripts expect,
// as sandbox installers. A sandbox gets none of them unless its
// Config.Globals lists them; Core installs them all.
package platform

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// Core installs Console, Timers, Encoding, StructuredClone, Performance,
// Crypto and URL.
func Core() sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		for _, in := range []sandbox.Installer{Console(), Timers(), Encoding(), StructuredClone(), Performance(), Crypto(), URL()} {
			if err := in.Install(h); err != nil {
				return err
			}
		}
		return nil
	})
}

// Console installs console.log, info, warn, error and debug. They write to
// the sandbox's logger at Info, Info, Warn, Error and Debug, with the
// arguments formatted into the message: strings as they are, errors as their
// stack, objects as JSON where possible. Each line is also reported as a
// Host.Effect named "console." and the level in lower case, such as
// "console.warn".
func Console() sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		log := vm.FuncOf("log", func(ctx context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			level, msg := slog.Level(args[0].Int()), args[1].String()
			h.Effect("console."+strings.ToLower(level.String()), msg)
			h.Log().Log(ctx, level, msg)
			return ekuma.Undefined(), nil
		})
		return run(vm, &consoleShim, log)
	})
}

// Timers installs setTimeout, setInterval, clearTimeout, clearInterval and
// queueMicrotask on the sandbox's event loop. Timer callbacks must be
// functions. There is no string eval.
func Timers() sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		add := vm.FuncOf("addTimer", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			return h.SetTimer(args[0], millis(args[1].Float()), args[2].Bool()), nil
		})
		clear := vm.FuncOf("clearTimer", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			h.ClearTimer(args[0].Int())
			return ekuma.Undefined(), nil
		})
		return run(vm, &timersShim, add, clear)
	})
}

// millis converts a JavaScript delay in milliseconds to a Duration without
// overflowing. The sandbox applies the browser bounds.
func millis(ms float64) time.Duration {
	if math.IsNaN(ms) || ms < 0 {
		return 0
	}
	return time.Duration(min(ms, math.MaxInt32) * float64(time.Millisecond))
}

// shim is a JavaScript function, parsed once per process, that installs
// globals around the host functions it is called with. The host functions
// are reachable from JavaScript only through its wrappers.
type shim struct {
	name, src string
	parse     func() (*ekuma.UnboundScript, error)
}

func newShim(name, src string) shim {
	return shim{name: name, src: src, parse: sync.OnceValues(func() (*ekuma.UnboundScript, error) {
		return ekuma.ParseUnboundScript(context.Background(), name, src)
	})}
}

func run(vm *ekuma.VM, s *shim, args ...any) error {
	u, err := s.parse()
	if err != nil {
		return fmt.Errorf("platform: %s: %w", s.name, err)
	}
	ctx := context.Background()
	install, err := vm.BindScript(u).Evaluate(ctx)
	if err == nil {
		_, err = install.Invoke(ctx, args...)
	}
	if err != nil {
		return fmt.Errorf("platform: %s: %w", s.name, err)
	}
	return nil
}

var consoleShim = newShim("ajar:console", `(log) => {
	const { stringify } = JSON;
	const format = (args) => args.map((a) => {
		if (typeof a === "string") return a;
		if (a instanceof Error) return a.stack || String(a);
		if (typeof a === "bigint") return a + "n";
		if (typeof a === "object" && a !== null) {
			try { return stringify(a); } catch {}
		}
		try { return String(a); } catch { return Object.prototype.toString.call(a); }
	}).join(" ");
	const level = (n) => function (...args) { log(n, format(args)); };
	const define = (obj, name, value) =>
		Object.defineProperty(obj, name, { value, writable: true, configurable: true, enumerable: false });
	const console = {};
	define(console, "log", level(0));
	define(console, "info", level(0));
	define(console, "warn", level(4));
	define(console, "error", level(8));
	define(console, "debug", level(-4));
	define(globalThis, "console", console);
}`)

var timersShim = newShim("ajar:timers", `(addTimer, clearTimer) => {
	const then = Promise.prototype.then;
	const resolved = Promise.resolve();
	const define = (name, value) =>
		Object.defineProperty(globalThis, name, { value, writable: true, configurable: true, enumerable: false });
	const schedule = (name, repeat) => function (fn, ms = 0, ...args) {
		if (typeof fn !== "function") throw new TypeError(name + ": callback must be a function");
		const cb = args.length ? () => fn(...args) : () => fn();
		return addTimer(cb, Number(ms), repeat);
	};
	const cancel = function (id) { if (typeof id === "number") clearTimer(id); };
	define("setTimeout", schedule("setTimeout", false));
	define("setInterval", schedule("setInterval", true));
	define("clearTimeout", cancel);
	define("clearInterval", cancel);
	define("queueMicrotask", function queueMicrotask(fn) {
		if (typeof fn !== "function") throw new TypeError("queueMicrotask: callback must be a function");
		then.call(resolved, () => fn());
	});
}`)
