// SPDX-License-Identifier: MIT

package sandbox

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/hajimehoshi/ekuma"
)

// globalsJS installs console, the timer functions and queueMicrotask. It is a
// function of the host functions it wraps, so none of them is reachable from
// JavaScript except through these wrappers.
const globalsJS = `(log, addTimer, clearTimer) => {
	const { stringify } = JSON;
	const then = Promise.prototype.then;
	const resolved = Promise.resolve();
	const format = (args) => args.map((a) => {
		if (typeof a === "string") return a;
		if (a instanceof Error) return a.stack || String(a);
		if (typeof a === "bigint") return a + "n";
		if (typeof a === "object" && a !== null) {
			try { return stringify(a); } catch { /* fall through */ }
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

	const schedule = (name, repeat) => function (fn, ms = 0, ...args) {
		if (typeof fn !== "function") throw new TypeError(name + ": callback must be a function");
		const cb = args.length ? () => fn(...args) : () => fn();
		return addTimer(cb, Number(ms), repeat);
	};
	const cancel = function (id) { if (typeof id === "number") clearTimer(id); };
	define(globalThis, "setTimeout", schedule("setTimeout", false));
	define(globalThis, "setInterval", schedule("setInterval", true));
	define(globalThis, "clearTimeout", cancel);
	define(globalThis, "clearInterval", cancel);
	define(globalThis, "queueMicrotask", function queueMicrotask(fn) {
		if (typeof fn !== "function") throw new TypeError("queueMicrotask: callback must be a function");
		then.call(resolved, () => fn());
	});
}`

var parseGlobals = sync.OnceValues(func() (*ekuma.UnboundScript, error) {
	return ekuma.ParseUnboundScript(context.Background(), "ajar:globals", globalsJS)
})

// setup builds the VM on the owner goroutine.
func (s *sandbox) setup() (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("sandbox: setup panicked: %v", p)
		}
	}()
	ctx := context.Background()
	vm := new(ekuma.VM)
	vm.SetClock(s.cfg.Clock.Now)
	vm.SetRandomSource(randSource(s.cfg.Rand))
	vm.SetModuleLoader(s.loadImport)
	vm.SetUnhandledRejection(s.onUnhandledRejection)
	s.vm = vm

	json, err := vm.Global().Get(ctx, "JSON")
	if err != nil {
		return err
	}
	if s.jsonParse, err = json.Get(ctx, "parse"); err != nil {
		return err
	}
	if s.jsonStr, err = json.Get(ctx, "stringify"); err != nil {
		return err
	}

	u, err := parseGlobals()
	if err != nil {
		return fmt.Errorf("sandbox: globals shim: %w", err)
	}
	install, err := vm.BindScript(u).Evaluate(ctx)
	if err != nil {
		return fmt.Errorf("sandbox: globals shim: %w", err)
	}
	h := host{s}
	logFn := vm.FuncOf("log", func(ctx context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		h.Log().Log(ctx, slog.Level(args[0].Int()), args[1].String())
		return ekuma.Undefined(), nil
	})
	addTimer := vm.FuncOf("addTimer", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		ms := args[1].Float()
		if math.IsNaN(ms) || ms < 0 {
			ms = 0
		}
		delay := time.Duration(min(ms, float64(maxDelay/time.Millisecond)) * float64(time.Millisecond))
		return h.SetTimer(args[0], delay, args[2].Bool()), nil
	})
	clearTimer := vm.FuncOf("clearTimer", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		h.ClearTimer(args[0].Int())
		return ekuma.Undefined(), nil
	})
	if _, err := install.Invoke(ctx, logFn, addTimer, clearTimer); err != nil {
		return fmt.Errorf("sandbox: globals shim: %w", err)
	}

	for i, g := range s.cfg.Globals {
		if err := g.Install(h); err != nil {
			return fmt.Errorf("sandbox: Globals[%d]: %w", i, err)
		}
	}
	return nil
}
