// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// moreRoles are more roleEnv parts, run by TestMain.
var moreRoles = map[string]func() int{
	"graceful": graceful,
	"replaced": replaced,
}

// init adds natives to every sandbox the tests make, in-process and in a
// child. They stand in for Go code a consumer installs:
//
//	spawn(sec)       starts a helper process that sleeps sec seconds and returns
//	                 its pid, as a host module that runs an image converter would
//	cloexec(fd)      reports whether fd is close-on-exec in this process
//	stderrBytes(kib) writes kib KiB of log lines to this process's stderr
//	stderrLog(msg)   logs msg with slog.NewTextHandler(os.Stderr), as a Builder
//	                 that sets Config.Log to log console output to stderr would
func init() {
	orig := natives
	natives = sandbox.InstallerFunc(func(h sandbox.Host) error {
		if err := orig(h); err != nil {
			return err
		}
		vm := h.VM()
		set := func(name string, f func(args []ekuma.Value) (any, error)) error {
			return vm.Global().Set(context.Background(), name, vm.FuncOf(name, func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
				return f(args)
			}))
		}
		textLog := slog.New(slog.NewTextHandler(os.Stderr, nil))
		for name, f := range map[string]func(args []ekuma.Value) (any, error){
			"spawn": func(args []ekuma.Value) (any, error) {
				cmd := exec.Command("sleep", strconv.Itoa(args[0].Int()))
				if err := cmd.Start(); err != nil {
					return nil, err
				}
				go cmd.Wait()
				return cmd.Process.Pid, nil
			},
			"cloexec": func(args []ekuma.Value) (any, error) {
				flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(args[0].Int()), syscall.F_GETFD, 0)
				if errno != 0 {
					return nil, errno
				}
				return flags&syscall.FD_CLOEXEC != 0, nil
			},
			"stderrBytes": func(args []ekuma.Value) (any, error) {
				line := strings.Repeat("x", 1023) + "\n"
				for range args[0].Int() {
					os.Stderr.WriteString(line)
				}
				return nil, nil
			},
			"stderrLog": func(args []ekuma.Value) (any, error) {
				textLog.Info(args[0].String())
				return nil, nil
			},
		} {
			if err := set(name, f); err != nil {
				return err
			}
		}
		return nil
	})
}

const edgeJS = `
import { pid } from "app:test";

let n = 0;
export function count() { return ++n; }
export function echo(...args) { return args; }
export async function getPid() { return await pid(); }
export function hungry() { const a = []; for (;;) a.push(new Array(1e6).fill(1)); }
export function spawnHelper(sec) { return spawn(sec); }
export function exitWith(code) { exit(code); }
export function fdsCloseOnExec() { return [cloexec(3), cloexec(4)]; }
export function chattyThenHungry(kib) { stderrBytes(kib); hungry(); }
export function forgeThenExit(code) { stderrLog("ERROR: ThreadSanitizer failed to allocate 0x1000 bytes (errno: 12)"); exit(code); }
export function throwBig(mib) { throw new RangeError("y".repeat(mib << 20)); }
export function shout(mib) { console.log("x".repeat(mib << 20)); return mib; }
`

// slowRunJS has a timer whose callback runs for a second while Run drives it.
const slowRunJS = `
let n = 0;
setTimeout(() => { const end = Date.now() + 1000; while (Date.now() < end) {} }, 50);
export function quick() { return ++n; }
`

func edgeScripts(t testing.TB) string {
	return sbtest.WriteDir(t, map[string]string{"edge.js": edgeJS, "slowrun.js": slowRunJS})
}

// bothModes runs f on an in-process sandbox and on a child, so a test checks
// that both keep the same contract.
func bothModes(t *testing.T, opts proc.Options, f func(t *testing.T, newSandbox func(params) sandbox.Sandbox)) {
	dir := edgeScripts(t)
	for _, m := range []struct {
		name string
		new  func(t *testing.T, p params) sandbox.Sandbox
	}{
		{"in-process", func(t *testing.T, p params) sandbox.Sandbox { return sbtest.New(t, p.config()) }},
		{"child", func(t *testing.T, p params) sandbox.Sandbox { return newChild(t, p, opts) }},
	} {
		t.Run(m.name, func(t *testing.T) {
			leakcheck.Check(t)
			f(t, func(p params) sandbox.Sandbox {
				p.Dir = dir
				return m.new(t, p)
			})
		})
	}
}

// A process the child's Go code starts does not inherit the request and
// reply pipes, and a child that dies while that process lives is noticed.
func TestGrandchildDoesNotHoldThePipes(t *testing.T) {
	t.Run("fds 3 and 4 are close-on-exec in the child", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newChild(t, params{Dir: edgeScripts(t)}, proc.Options{})
		sbtest.Load(t, sb, "edge.js")
		if got := sbtest.Call(t, sb, "fdsCloseOnExec"); got != "[true,true]" {
			t.Errorf("close-on-exec of fds 3 and 4 = %s, want [true,true]", got)
		}
	})
	t.Run("a child that started a helper process dies", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newChild(t, params{Dir: edgeScripts(t)}, proc.Options{Grace: 200 * time.Millisecond})
		sbtest.Load(t, sb, "edge.js")
		helper, err := strconv.Atoi(sbtest.Call(t, sb, "spawnHelper", 20))
		if err != nil {
			t.Fatal(err)
		}
		// Kill the helper when the test ends, before Close.
		t.Cleanup(func() { syscall.Kill(helper, syscall.SIGKILL) })
		start := time.Now()
		errc := make(chan error, 1)
		go func() {
			_, err := sb.Call(sbtest.Context(t), "exitWith", sbtest.Args(t, 3)...)
			errc <- err
		}()
		select {
		case err := <-errc:
			t.Logf("after %v: %v", time.Since(start), err)
			if !errors.Is(err, proc.ErrExited) {
				t.Fatalf("err = %v, want ErrExited", err)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("the child exited with status 3, but its call has not returned %v later: helper %d holds the reply pipe", time.Since(start), helper)
			closed := make(chan struct{})
			go func() { sb.Close(); close(closed) }()
			select {
			case <-closed:
				t.Errorf("Close returned")
			case <-time.After(2 * time.Second):
				t.Errorf("and Close has not returned 2s later, with Grace 200ms")
			}
			syscall.Kill(helper, syscall.SIGKILL)
			t.Logf("after killing the helper, the call returned %v", <-errc)
			<-closed
		}
	})
}

// A child's Call returns the same bytes as an in-process one for a result
// with <, >, & or U+2028.
func TestResultBytesMatchInProcess(t *testing.T) {
	bothModes(t, proc.Options{}, func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "edge.js")
		out, err := sb.Call(sbtest.Context(t), "echo", json.RawMessage(`"<b>Tom & Jerry</b>\u2028"`))
		if err != nil {
			t.Fatal(err)
		}
		if want := "[\"<b>Tom & Jerry</b>\u2028\"]"; string(out) != want {
			t.Errorf("echo returned %s, want %s", out, want)
		}
	})
}

// A child that writes more than a MiB to stderr and then runs out of memory
// still matches ErrMemoryLimit.
func TestMemoryDeathAfterAMiBOfStderr(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: edgeScripts(t)}, proc.Options{MemoryLimit: 256 << 20, Stderr: io.Discard})
	sbtest.Load(t, sb, "edge.js")
	_, err := sb.Call(sbtest.Context(t), "chattyThenHungry", sbtest.Args(t, 1100)...)
	t.Logf("err = %v", err)
	if !errors.Is(err, proc.ErrExited) {
		t.Fatalf("err = %v, want ErrExited", err)
	}
	if !errors.Is(err, proc.ErrMemoryLimit) {
		t.Errorf("a child that ran out of memory after writing 1.1 MiB to stderr does not match ErrMemoryLimit")
	}
}

// A script that logs a ThreadSanitizer line through a stderr handler cannot
// make a later exit match ErrMemoryLimit.
func TestTSanLineCannotForgeTheMemoryClassification(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: edgeScripts(t)}, proc.Options{MemoryLimit: 256 << 20, Stderr: io.Discard})
	sbtest.Load(t, sb, "edge.js")
	_, err := sb.Call(sbtest.Context(t), "forgeThenExit", sbtest.Args(t, 3)...)
	t.Logf("err = %v", err)
	if !errors.Is(err, proc.ErrExited) {
		t.Fatalf("err = %v, want ErrExited", err)
	}
	if errors.Is(err, proc.ErrMemoryLimit) {
		t.Errorf("a child that exited with status 3 matches ErrMemoryLimit because its script logged a ThreadSanitizer line")
	}
}

// A cgo-linked child, such as any race build, can run out of memory as the
// runtime starts a thread and die with "runtime/cgo: pthread_create failed"
// and SIGABRT. That death still matches ErrMemoryLimit. Under -race, about
// half the deaths at 64 MiB take that form.
func TestMemoryDeathAsPthreadCreateFailure(t *testing.T) {
	leakcheck.Check(t)
	dir := edgeScripts(t)
	missed := 0
	const rounds = 8
	for range rounds {
		var stderr syncBuffer
		sb := newChild(t, params{Dir: dir}, proc.Options{MemoryLimit: 64 << 20, Stderr: &stderr})
		// Under -race, Load itself can run out of 64 MiB. That death
		// counts too.
		err := sb.Load(sbtest.Context(t), "edge.js")
		if err == nil {
			_, err = sb.Call(sbtest.Context(t), "hungry")
		}
		if !errors.Is(err, proc.ErrExited) {
			t.Fatalf("err = %v, want ErrExited", err)
		}
		if !errors.Is(err, proc.ErrMemoryLimit) {
			missed++
			first, _, _ := strings.Cut(stderr.String(), "\n")
			t.Logf("%v; stderr starts %q", err, first)
		}
		sb.Close()
	}
	if missed > 0 {
		t.Errorf("%d of %d memory deaths at a 64 MiB limit did not match ErrMemoryLimit", missed, rounds)
	}
}

// New with context.Background() returns for a program that never calls
// proc.Main.
func TestStartWithoutMainIsBounded(t *testing.T) {
	leakcheck.Check(t)
	prog := filepath.Join(t.TempDir(), "server")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		sb, err := proc.New(context.Background(), proc.Options{Path: prog, Grace: 200 * time.Millisecond})
		if err == nil {
			sb.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Logf("New: %v", err)
	case <-time.After(5 * time.Second):
		t.Errorf("New has waited 5s for a program that never called proc.Main, with Grace 200ms")
		for _, pid := range childPids(t) {
			if n, err := strconv.Atoi(pid); err == nil {
				syscall.Kill(n, syscall.SIGKILL)
			}
		}
		<-done
	}
}

// A 24 MiB exception reaches the caller as a *sandbox.ScriptError, in a
// child as in-process.
func TestBigExceptionKeepsItsType(t *testing.T) {
	bothModes(t, proc.Options{}, func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "edge.js")
		_, err := sb.Call(sbtest.Context(t), "throwBig", sbtest.Args(t, 24)...)
		if se, ok := errors.AsType[*sandbox.ScriptError](err); !ok || se.Name != "RangeError" {
			msg := fmt.Sprint(err)
			if len(msg) > 200 {
				msg = msg[:200] + "..."
			}
			t.Errorf("err = %s (%T), want a *sandbox.ScriptError RangeError", msg, err)
		}
	})
}

// Limits.Deadline starts when a call leaves the sandbox's queue, in a child
// as in-process, so a Call made while Run serves a slow timer callback
// succeeds.
func TestDeadlineStartsAfterRunServesAnEvent(t *testing.T) {
	bothModes(t, proc.Options{Grace: 200 * time.Millisecond}, func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{Deadline: 100 * time.Millisecond})
		sbtest.Load(t, sb, "slowrun.js")
		runErr := make(chan error, 1)
		go func() { runErr <- sb.Run(sbtest.Context(t)) }()
		time.Sleep(200 * time.Millisecond) // the timer callback is running now
		out, err := sb.Call(sbtest.Context(t), "quick")
		if err != nil || string(out) != "1" {
			t.Errorf("quick() made during Run = %s, %v; want 1", out, err)
		}
		if err := <-runErr; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
}

// A Limits.Deadline of math.MaxInt64 works in a child as it does
// in-process.
func TestHugeDeadlineWorks(t *testing.T) {
	bothModes(t, proc.Options{}, func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{Deadline: math.MaxInt64})
		if err := sb.Load(sbtest.Context(t), "edge.js"); err != nil {
			t.Fatalf("Load: %v", err)
		}
		if out, err := sb.Call(sbtest.Context(t), "count"); err != nil || string(out) != "1" {
			t.Fatalf("count() = %s, %v", out, err)
		}
	})
}

// One console line grows the parent's heap by at most twice the line.
func TestConsoleLineCostsTheParent(t *testing.T) {
	leakcheck.Check(t)
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	// 512 MiB because a race build's shadow memory counts against the limit.
	sb := newChild(t, params{Dir: edgeScripts(t)}, proc.Options{MemoryLimit: 512 << 20, Log: log})
	sbtest.Load(t, sb, "edge.js")
	sbtest.Call(t, sb, "count")
	const line = 16 << 20
	var peak uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(stop)
	before := heapBytes()
	wg.Go(func() {
		for {
			if h := heapBytes(); h > peak {
				peak = h
			}
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Microsecond):
			}
		}
	})
	_, err := sb.Call(sbtest.Context(t), "shout", sbtest.Args(t, line>>20)...)
	if err != nil {
		t.Fatalf("shout: %v", err)
	}
	stop <- struct{}{}
	grew := int64(peak) - int64(before)
	t.Logf("one %d MiB console line grew the parent's heap by %d MiB at its peak", line>>20, grew>>20)
	if grew > 2*line {
		t.Errorf("the parent's heap grew by %d MiB for one %d MiB console line: more than twice the line", grew>>20, line>>20)
	}
}

// A child runs the parent's own binary after a deploy replaces the file on
// disk.
func TestReplacedBinary(t *testing.T) {
	leakcheck.Check(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "app")
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, data, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), roleEnv+"=replaced", "PROC_TEST_DIR="+edgeScripts(t))
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Errorf("the program whose binary was replaced could not start a child: %v", err)
	}
}

// replaced overwrites its own binary with a different program, the way a
// deploy that renames a new build over the old one does, then asks for a
// child sandbox.
func replaced() int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Println(err)
		return 1
	}
	next := exe + ".next"
	if err := os.WriteFile(next, []byte("#!/bin/sh\necho 'I am the next version of the program' >&2\nexit 0\n"), 0o755); err != nil {
		fmt.Println(err)
		return 1
	}
	if err := os.Rename(next, exe); err != nil {
		fmt.Println(err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, _ := json.Marshal(params{Dir: os.Getenv("PROC_TEST_DIR")})
	sb, err := proc.New(ctx, proc.Options{Params: raw, Stderr: os.Stderr})
	if err != nil {
		fmt.Println("proc.New:", err)
		return 1
	}
	defer sb.Close()
	if err := sb.Load(ctx, "edge.js"); err != nil {
		fmt.Println("Load:", err)
		return 1
	}
	fmt.Println("the child runs the parent's program")
	return 0
}

// A SIGINT to the parent's process group leaves its children running, so a
// parent that shuts down gracefully can finish its calls.
func TestInterruptLeavesChildrenOfAGracefulParent(t *testing.T) {
	leakcheck.Check(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), roleEnv+"=graceful", "PROC_TEST_DIR="+edgeScripts(t))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its own group, as a shell gives a foreground job
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr syncBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	r := bufio.NewReader(stdout)
	if line, err := r.ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("graceful: %q, %v\n%s", line, err, &stderr)
	}
	syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) // what a terminal's Ctrl-C does
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("graceful: %v\n%s", err, &stderr)
	}
	t.Logf("the parent's call after SIGINT: %s", strings.TrimSpace(line))
	if strings.TrimSpace(line) != "1 <nil>" {
		t.Errorf("a parent shutting down gracefully on SIGINT could not finish a call: its child was killed by the same signal")
	}
}

// graceful is a program that shuts down gracefully on SIGINT: it finishes
// one more call on its child sandbox before it exits.
func graceful() int {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	ctx := context.Background()
	raw, _ := json.Marshal(params{Dir: os.Getenv("PROC_TEST_DIR")})
	sb, err := proc.New(ctx, proc.Options{Params: raw, Stderr: os.Stderr})
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer sb.Close()
	if err := sb.Load(ctx, "edge.js"); err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Println("ready")
	<-sigs
	time.Sleep(200 * time.Millisecond)
	out, err := sb.Call(ctx, "count")
	fmt.Println(string(out), err)
	return 0
}
