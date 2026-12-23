// SPDX-License-Identifier: MIT

package cli_test

import (
	"bytes"
	"context"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/cli"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
)

func TestMain(m *testing.M) {
	if os.Getenv("CLI_TEST_RUN_WITHOUT_MAIN") != "" {
		// A program that embeds the CLI and calls Run instead of Main.
		os.Exit(cli.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
	}
	cli.ServeChild()
	os.Exit(m.Run())
}

// ticker is a long-running script, as an actor is: it never goes idle.
const ticker = `
let n = 0;
setInterval(() => { if (++n === 3) console.log("ticked 3 times"); }, 10);
`

// interruptAfter runs the CLI in dir and ends its context with SIGINT's cause
// once stdout holds want.
func interruptAfter(t *testing.T, dir, want string, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(sbtest.Context(t))
	defer cancel(nil)
	var stdout, stderr syncBuffer
	go func() {
		for !strings.Contains(stdout.String(), want) {
			if ctx.Err() != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel(cli.SignalCause(os.Interrupt))
	}()
	code := cli.Run(ctx, append([]string{"-C", dir}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestInterruptExitsWith130(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": ticker})
	code, out, errOut := interruptAfter(t, dir, "ticked", "run")
	if code != 130 || !strings.Contains(errOut, "interrupt") {
		t.Errorf("exit %d, stdout %q, stderr %q; want 130 and the signal's name", code, out, errOut)
	}
}

func TestRunFlagErrors(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": ``})
	for _, args := range [][]string{
		{"run", "-memory", "12X"},
		{"run", "-memory", "-5M"},
		{"run", "-pids", "many"},
		{"run", "main.js", "-memory", "64M"},
	} {
		if code, _, errOut := ajar(t, dir, nil, args...); code != 2 {
			t.Errorf("%q: exit %d, stderr %q; want a usage error", args, code, errOut)
		}
	}
}

// Without a cgroup to use, ajar run's limits fail with the command that
// gives it one.
func TestRunWithoutDelegation(t *testing.T) {
	if os.Getenv("AJAR_CGROUP_PARENT") != "" {
		t.Skip("scripts/cgroup-test.sh gives this process a delegated unit, which ajar finds")
	}
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": ``})
	code, _, errOut := ajar(t, dir, nil, "run", "-memory", "64M")
	want := "systemd-run"
	if runtime.GOOS != "linux" {
		want = "need Linux"
	}
	if code != 1 || !strings.Contains(errOut, want) {
		t.Errorf("exit %d, stderr %q; want 1 and %q", code, errOut, want)
	}
}

func cgroupParent(t *testing.T) {
	t.Helper()
	if os.Getenv("AJAR_CGROUP_PARENT") == "" {
		t.Skip("AJAR_CGROUP_PARENT is not set; scripts/cgroup-test.sh sets it")
	}
}

func TestRunInAChild(t *testing.T) {
	cgroupParent(t)
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{
		"ajar.json": `{"entry": "app.js"}`,
		"app.js":    `import * as go from "ajar:go"; const m = go.mutex(); setTimeout(() => console.log("pid", typeof m), 5); console.warn("to stderr");`,
	})
	code, out, errOut := ajar(t, dir, nil, "run", "-pids", "64")
	if code != 0 || out != "pid object\n" || !strings.Contains(errOut, "to stderr\n") || !strings.Contains(errOut, "exit 0 · idle") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

// The child calls the entry function with the arguments after "--", and
// its returned status is ajar's exit status. A named function the entry
// does not export is a usage error, as it is in process.
func TestRunInAChildCallsTheEntryFunction(t *testing.T) {
	cgroupParent(t)
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"app.js": `
		export async function main(args) {
			await new Promise((r) => setTimeout(r, 5));
			console.log(JSON.stringify(args));
			return 3;
		}
		export function other(args) { console.log("other", args.length); }
	`})
	code, out, errOut := ajar(t, dir, nil, "run", "-memory", "256M", "app.js", "--", "a", "b")
	if code != 3 || out != "[\"a\",\"b\"]\n" || !strings.Contains(errOut, "exit 3 · idle") {
		t.Errorf("main: exit %d, stdout %q, stderr %q; want 3 and the arguments", code, out, errOut)
	}
	code, out, errOut = ajar(t, dir, nil, "run", "-memory", "256M", "-export", "other", "app.js", "--", "x")
	if code != 0 || out != "other 1\n" {
		t.Errorf("-export other: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	code, out, errOut = ajar(t, dir, nil, "run", "-memory", "256M", "-export", "missing", "app.js")
	if code != 2 || !strings.Contains(errOut, `app.js has no exported function "missing"`) {
		t.Errorf("-export missing: exit %d, stdout %q, stderr %q; want a usage error", code, out, errOut)
	}
}

// Under a unit with Delegate=yes and DelegateSubgroup=main, as
// scripts/cgroup-test.sh runs the tests, ajar finds the unit by itself.
func TestRunInAChildFindsItsUnit(t *testing.T) {
	cgroupParent(t)
	leakcheck.Check(t)
	t.Setenv("AJAR_CGROUP_PARENT", "")
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `console.log("in a child")`})
	code, out, errOut := ajar(t, dir, nil, "run", "-pids", "64")
	if code != 0 || out != "in a child\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestRunInAChildOutOfMemory(t *testing.T) {
	cgroupParent(t)
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `
		const hoard = [];
		setInterval(() => { for (let i = 0; i < 8; i++) hoard.push(new Array(1e6).fill(i)); }, 1);
	`})
	code, out, errOut := ajar(t, dir, nil, "run", "-memory", "64M")
	if code != 137 || !strings.HasSuffix(errOut, "ajar: killed: out of memory (memory.max 64 MiB)\n") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestRunInAChildInterrupted(t *testing.T) {
	cgroupParent(t)
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": ticker})
	code, out, errOut := interruptAfter(t, dir, "ticked", "run", "-cpus", "0.5")
	if code != 130 {
		t.Errorf("exit %d, stdout %q, stderr %q; want 130", code, out, errOut)
	}
}

// A program that calls cli.Run without cli.Main cannot serve ajar run's
// child, and says so at once rather than at StartTimeout.
func TestRunInAChildNeedsMain(t *testing.T) {
	cgroupParent(t)
	leakcheck.Check(t)
	t.Setenv("CLI_TEST_RUN_WITHOUT_MAIN", "1")
	dir := sbtest.WriteDir(t, map[string]string{"main.js": ``})
	start := time.Now()
	code, _, errOut := ajar(t, dir, nil, "run", "-pids", "64")
	t.Logf("stderr:\n%s", errOut)
	if code != 1 || !strings.Contains(errOut, "ajar run's limit flags need cli.Main") || time.Since(start) > 2*time.Second {
		t.Errorf("exit %d after %v, stderr %q; want 1, quickly, naming cli.Main", code, time.Since(start), errOut)
	}
}

// syncBuffer is a bytes.Buffer safe for one writer and one reader.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
