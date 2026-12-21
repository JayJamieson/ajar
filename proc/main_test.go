// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// roleEnv gives a copy of the test binary that a test started itself, not
// through proc.New, a part to play in a hardening test.
const roleEnv = "PROC_TEST_ROLE"

func TestMain(m *testing.M) {
	switch os.Getenv(roleEnv) {
	case "nomain":
		os.Exit(noMain())
	case "orphaner":
		proc.Main(build)
		os.Exit(orphaner())
	case "hanger":
		proc.Main(build)
		os.Exit(hanger())
	}
	if role := reviewRoles[os.Getenv(roleEnv)]; role != nil {
		proc.Main(build)
		os.Exit(role())
	}
	// In a child this serves the sandbox and exits; here it returns.
	proc.Main(build)
	// A race-enabled child sleeps a second as it exits, to let racing
	// goroutines report; ours have all returned by then, and Close would
	// otherwise wait Grace for every child.
	os.Setenv("GORACE", "atexit_sleep_ms=50 "+os.Getenv("GORACE"))
	os.Exit(m.Run())
}

// params is what the tests' Builder builds a sandbox from, in a child or,
// through config, in-process.
type params struct {
	Dir      string        // the source directory
	Deadline time.Duration `json:",omitempty"` // Limits.Deadline
	Exit     int           `json:",omitempty"` // the Builder exits with this status
	Fail     string        `json:",omitempty"` // the Builder fails with this text, wrapping fs.ErrNotExist
	Corrupt  bool          `json:",omitempty"` // install corrupt(), which writes a bad frame header to the reply pipe
	Hang     string        `json:",omitempty"` // the Builder writes its process id to this file and never returns
	Nest     bool          `json:",omitempty"` // the Builder asks for a child sandbox built from the same params
	PanicLog bool          `json:",omitempty"` // the Builder sets a Log whose handler panics on every record
}

func build(raw json.RawMessage) (sandbox.Config, error) {
	var p params
	if err := json.Unmarshal(raw, &p); err != nil {
		return sandbox.Config{}, err
	}
	if p.Exit != 0 {
		os.Exit(p.Exit)
	}
	if p.Nest {
		sb, err := proc.New(context.Background(), proc.Options{Params: raw})
		if err == nil {
			sb.Close()
		}
		return sandbox.Config{}, err
	}
	if p.Hang != "" {
		os.WriteFile(p.Hang, []byte(strconv.Itoa(os.Getpid())), 0o644)
		time.Sleep(time.Hour)
	}
	if p.Fail != "" {
		return sandbox.Config{}, fmt.Errorf("%s: %w", p.Fail, fs.ErrNotExist)
	}
	return p.config(), nil
}

func (p params) config() sandbox.Config {
	globals := []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{}), testModule, natives}
	if p.Corrupt {
		globals = append(globals, corrupter)
	}
	cfg := sandbox.Config{Source: source.Dir(p.Dir), Globals: globals, Limits: limits.Call{Deadline: p.Deadline}}
	if p.PanicLog {
		cfg.Log = slog.New(panickyHandler{})
	}
	return cfg
}

// panickyHandler panics on every record it is given.
type panickyHandler struct{}

func (panickyHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (panickyHandler) Handle(context.Context, slog.Record) error { panic("handler bug") }
func (h panickyHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h panickyHandler) WithGroup(string) slog.Handler           { return h }

// testModule's pid tells a test which process serves a sandbox.
var testModule = host.NewModule("app:test").
	Func("pid", host.Fn(func(context.Context, struct{}) (int, error) { return os.Getpid(), nil }))

// natives are synchronous globals that break the process from inside the
// VM: block() never returns, as a Go function stuck without its context
// would, exit(code) ends the process, and stderr(line) writes a line to
// os.Stderr, as a logger without a prefix would.
var natives = sandbox.InstallerFunc(func(h sandbox.Host) error {
	vm := h.VM()
	ctx := context.Background()
	if err := vm.Global().Set(ctx, "block", vm.FuncOf("block", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
		time.Sleep(time.Hour)
		return nil, nil
	})); err != nil {
		return err
	}
	if err := vm.Global().Set(ctx, "stderr", vm.FuncOf("stderr", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		_, err := fmt.Fprintln(os.Stderr, args[0].String())
		return nil, err
	})); err != nil {
		return err
	}
	return vm.Global().Set(ctx, "exit", vm.FuncOf("exit", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		os.Exit(args[0].Int())
		return nil, nil
	}))
})

// corrupter's corrupt() writes a frame header claiming 4 GiB to the reply
// pipe, as a child whose memory is corrupt might.
var corrupter = sandbox.InstallerFunc(func(h sandbox.Host) error {
	vm := h.VM()
	return vm.Global().Set(context.Background(), "corrupt", vm.FuncOf("corrupt", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
		_, err := syscall.Write(4, []byte{0xff, 0xff, 0xff, 0xff})
		return nil, err
	}))
})

const mainJS = `
import * as go from "ajar:go";
import { pid } from "app:test";

let n = 0;
const log = [];
export function count() { return ++n; }
export function echo(...args) { return args; }
export function mark(tag) { log.push(tag); return log.length; }
export function getLog() { return log; }
export function boom() { throw new TypeError("boom"); }
export async function sleepy(ms) { await new Promise((r) => setTimeout(r, ms)); return ms; }
export function spin() { for (;;) {} }
export async function lockTwice() { const m = go.mutex(); await m.lock(); await m.lock(); }
export function hungry() { const a = []; for (;;) a.push(new Array(1e6).fill(1)); }
export async function getPid() { return await pid(); }
export function blockVM() { block(); }
export function exitNow(code) { exit(code); }
export function corruptPipe() { corrupt(); }
export function big(n) { return "x".repeat(n); }
export function say(msg) { console.warn(msg); return msg; }
export function forge(line, code) { stderr(line); exit(code); }
export function bury(line) { stderr(line); hungry(); }
`

// writeScripts writes the tests' modules into a new directory.
func writeScripts(t testing.TB) string {
	return sbtest.WriteDir(t, map[string]string{
		"main.js": mainJS,
		"run.js": `
			const log = [];
			setTimeout(() => log.push("timer"), 300);
			export function mark() { log.push("call"); return log.length; }
			export function get() { return log; }
		`,
		"pending.js": `
			setTimeout(() => {}, 3_600_000);
			export const ok = () => 1;
			export async function sleepy(ms) { await new Promise((r) => setTimeout(r, ms)); }
		`,
	})
}

// newChild starts a child sandbox, closed when the test ends. The test
// fails if the child reports a data race.
func newChild(t *testing.T, p params, opts proc.Options) sandbox.Sandbox {
	t.Helper()
	sb, err := proc.New(sbtest.Context(t), childOptions(t, p, opts))
	if err != nil {
		t.Fatalf("proc.New: %v", err)
	}
	t.Cleanup(func() { sb.Close() })
	return sb
}

// childOptions sets Params from p, and Stderr to a buffer that is checked
// for data races when the test ends.
func childOptions(t testing.TB, p params, opts proc.Options) proc.Options {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	opts.Params = raw
	if opts.Stderr == nil {
		stderr := &syncBuffer{}
		opts.Stderr = stderr
		t.Cleanup(func() {
			if s := stderr.String(); strings.Contains(s, "WARNING: DATA RACE") {
				t.Errorf("a child reported a data race:\n%s", s)
			}
		})
	}
	return opts
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// pidOf returns the process that serves sb.
func pidOf(t *testing.T, sb sandbox.Sandbox) int {
	t.Helper()
	pid, err := strconv.Atoi(sbtest.Call(t, sb, "getPid"))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// gone reports whether a process no longer exists, or is a zombie that
// nothing has reaped yet.
func gone(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	_, rest, _ := bytes.Cut(stat, []byte(") "))
	return len(rest) > 0 && rest[0] == 'Z'
}

// waitGone fails the test unless pid is gone within d.
func waitGone(t *testing.T, pid int, d time.Duration) {
	t.Helper()
	start := time.Now()
	for !gone(pid) {
		if time.Since(start) > d {
			t.Fatalf("process %d is still running %v later", pid, d)
		}
		time.Sleep(time.Millisecond)
	}
}

func heapBytes() uint64 {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}
