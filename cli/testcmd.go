// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/bridge"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// testEpoch is where each test file's fake clock starts.
var testEpoch = time.Unix(0, 0).UTC()

// testSeed seeds Math.random and crypto in tests, so every run is the same.
var testSeed = [32]byte{'a', 'j', 'a', 'r'}

// runnerEntry is the module ajar test loads for a test file: it imports the
// file, which registers its tests, and exports the runner.
const runnerEntry = "ajar-test-runner.js"

// testSource adds the runner entry to a source.
type testSource struct {
	source.Source
	file string
}

func (s testSource) Open(ctx context.Context, name string) ([]byte, string, error) {
	if name != runnerEntry {
		return s.Source.Open(ctx, name)
	}
	spec, _ := json.Marshal("./" + s.file)
	code := "import " + string(spec) + ";\nexport { count, name, run } from \"ajar:test/runner\";\n"
	// The compile cache is keyed by name and version, and every test file's
	// entry has this name, so the version must tell them apart.
	return []byte(code), code, nil
}

func (c *command) test(args []string) int {
	if len(args) != 0 {
		return c.usageError("test takes no arguments")
	}
	if c.cfg.isS3() {
		return c.fail(errors.New("ajar test lists test files in a directory source; an s3 source cannot be listed"))
	}
	files, err := c.cfg.testFiles()
	if err != nil {
		return c.fail(err)
	}
	var passed, failed int
	for _, f := range files {
		p, fl := c.testFile(f)
		passed += p
		failed += fl
	}
	switch {
	case len(files) == 0:
		fmt.Fprintf(c.stdout, "no test files match %s\n", strings.Join(c.cfg.Test.Include, ", "))
	case failed > 0:
		fmt.Fprintf(c.stdout, "%d passed, %d failed\n", passed, failed)
		return 1
	default:
		fmt.Fprintf(c.stdout, "%d passed\n", passed)
	}
	return 0
}

// testFile runs one file's tests in order, in one sandbox that is rebuilt if
// a test poisons it.
func (c *command) testFile(file string) (passed, failed int) {
	fmt.Fprintf(c.stdout, "  %s\n", file)
	var sb sandbox.Sandbox
	open := func() error {
		clk := clock.NewFake(testEpoch)
		var err error
		sb, err = c.newSandbox(func(cfg *sandbox.Config) {
			cfg.Clock = clk
			cfg.Rand = rand.NewChaCha8(testSeed)
			cfg.Source = testSource{cfg.Source, file}
		}, testModule(clk))
		if err != nil {
			return err
		}
		return sb.Load(c.ctx, runnerEntry)
	}
	defer func() {
		if sb != nil {
			sb.Close()
		}
	}()
	if err := open(); err != nil {
		fmt.Fprintf(c.stdout, "    FAIL  %s\n", indent(errorText(err), "          "))
		return 0, 1
	}
	var n int
	if out, err := sb.Call(c.ctx, "count"); err != nil || json.Unmarshal(out, &n) != nil {
		fmt.Fprintf(c.stdout, "    FAIL  %s\n", errorText(err))
		return 0, 1
	}
	names := make([]string, n)
	width := 0
	for i := range names {
		out, _ := sb.Call(c.ctx, "name", json.RawMessage(strconv.Itoa(i)))
		json.Unmarshal(out, &names[i])
		width = max(width, len(names[i]))
	}
	for i, name := range names {
		if sb.Poisoned() {
			sb.Close()
			if err := open(); err != nil {
				fmt.Fprintf(c.stdout, "    %-*s  FAIL\n      %s\n", width, name, indent(errorText(err), "      "))
				failed++
				continue
			}
		}
		out, err := sb.Call(c.ctx, "run", json.RawMessage(strconv.Itoa(i)))
		if err != nil {
			fmt.Fprintf(c.stdout, "    %-*s  FAIL\n      %s\n", width, name, indent(errorText(err), "      "))
			failed++
			continue
		}
		var res struct {
			Advanced float64 `json:"advanced"`
		}
		json.Unmarshal(out, &res)
		note := ""
		if res.Advanced > 0 {
			note = "  (clock advanced " + formatMillis(res.Advanced) + ")"
		}
		fmt.Fprintf(c.stdout, "    %-*s  ok%s\n", width, name, note)
		passed++
	}
	return passed, failed
}

func errorText(err error) string {
	if err == nil {
		return "the runner returned an unexpected result"
	}
	if le, ok := errors.AsType[*linkError](err); ok {
		return le.err.Error()
	}
	return err.Error()
}

// formatMillis writes a duration in milliseconds the way people say it.
func formatMillis(ms float64) string {
	if ms >= 1000 && math.Mod(ms, 1000) == 0 {
		return strconv.FormatFloat(ms/1000, 'f', -1, 64) + "s"
	}
	return strconv.FormatFloat(ms, 'f', -1, 64) + "ms"
}

// testModule defines "ajar:test" and "ajar:test/runner" over a fake clock.
// With a nil clock, as for ajar check, advance throws.
func testModule(clk *clock.Fake) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		ctx := context.Background()
		vm := h.VM()
		ms := func(t time.Time) float64 { return float64(t.Sub(testEpoch)) / float64(time.Millisecond) }
		noClock := errors.New("advance needs the fake clock of ajar test")
		now := vm.FuncOf("now", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			if clk == nil {
				return nil, noClock
			}
			return ms(clk.Now()), nil
		})
		next := vm.FuncOf("next", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			due, ok := h.NextTimer()
			if !ok {
				return -1, nil
			}
			return ms(due), nil
		})
		set := vm.FuncOf("set", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			if clk == nil {
				return nil, noClock
			}
			t := testEpoch.Add(time.Duration(args[0].Float() * float64(time.Millisecond)))
			if t.After(clk.Now()) {
				clk.Set(t)
			}
			return nil, nil
		})
		api, err := testShim.Eval(ctx, vm, now, next, set)
		if err != nil {
			return err
		}
		lib, err := api.Get(ctx, "lib")
		if err != nil {
			return err
		}
		runner, err := api.Get(ctx, "runner")
		if err != nil {
			return err
		}
		exports := func(obj ekuma.Value, names ...string) (map[string]ekuma.Value, error) {
			out := map[string]ekuma.Value{}
			for _, n := range names {
				v, err := obj.Get(ctx, n)
				if err != nil {
					return nil, err
				}
				out[n] = v
			}
			return out, nil
		}
		le, err := exports(lib, "test", "advance", "assert", "assertEqual", "AssertionError")
		if err != nil {
			return err
		}
		re, err := exports(runner, "count", "name", "run")
		if err != nil {
			return err
		}
		if err := h.DefineModule("ajar:test", vm.NewSyntheticModule("ajar:test", le)); err != nil {
			return err
		}
		return h.DefineModule("ajar:test/runner", vm.NewSyntheticModule("ajar:test/runner", re))
	})
}

// testShim is "ajar:test". advance moves the fake clock to each pending
// timer's due time in turn and yields with a zero-delay timer, which fires
// after the timers due at that time, so every occurrence of an interval
// fires in order.
var testShim = bridge.NewShim("ajar:test", `(now, next, set) => {
	"use strict";
	const { stringify } = JSON;
	const later = globalThis.setTimeout;
	class AssertionError extends Error {}
	Object.defineProperty(AssertionError.prototype, "name", { value: "AssertionError", writable: true, configurable: true });

	const tests = [];
	let advanced = 0;
	const test = (name, fn) => {
		if (typeof fn !== "function") throw new TypeError("test needs a name and a function");
		tests.push([String(name), fn]);
	};
	const tick = () => {
		if (typeof later !== "function") throw new TypeError("advance needs setTimeout from the platform");
		return new Promise((resolve) => later(resolve, 0));
	};
	const advance = async (ms) => {
		ms = Number(ms);
		if (!(ms >= 0) || ms === Infinity) throw new RangeError("advance needs a finite, non-negative number of milliseconds");
		const target = now() + ms;
		for (;;) {
			const due = next();
			if (due < 0 || due > target) break;
			set(due);
			await tick();
		}
		set(target);
		await tick();
		advanced += ms;
	};
	const assert = (cond, message = "assertion failed") => {
		if (!cond) throw new AssertionError(String(message));
	};
	const show = (v) => (v === undefined ? "undefined" : stringify(v));
	const assertEqual = (actual, expected, message) => {
		const a = show(actual), e = show(expected);
		if (a !== e) throw new AssertionError((message ? message + ": " : "") + "expected " + e + ", got " + a);
	};

	const run = async (i) => {
		advanced = 0;
		await tests[i][1]();
		return { advanced };
	};
	return {
		lib: { test, advance, assert, assertEqual, AssertionError },
		runner: { count: () => tests.length, name: (i) => tests[i][0], run },
	};
}`)

// testDTS declares "ajar:test".
const testDTS = `// Code generated by ajar types. DO NOT EDIT.

declare module "ajar:test" {
  /** Registers a test. ajar test runs a file's tests in order, in one sandbox. */
  export function test(name: string, fn: () => unknown): void;
  /**
   * Moves the fake clock forward by ms, firing every timer that falls due on
   * the way at its own time, in order.
   */
  export function advance(ms: number): Promise<void>;
  export function assert(condition: unknown, message?: string): asserts condition;
  /** Compares the JSON of actual and expected. */
  export function assertEqual<T>(actual: T, expected: T, message?: string): void;
  export class AssertionError extends Error {}
}
`
