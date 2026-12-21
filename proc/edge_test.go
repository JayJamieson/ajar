// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

// Adversarial review of proc. Each TestReview test reproduces one finding
// and fails on the code under review; the comment above it says what the
// test expects and why.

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

// reviewRoles are parts a copy of the test binary plays in a review test,
// started by the test itself (see TestMain).
var reviewRoles = map[string]func() int{
	"graceful": graceful,
	"replaced": replaced,
}

// The review natives extend the tests' natives in every sandbox, in-process
// and in a child. They stand in for Go code a consumer installs:
//
//	spawn(sec)       starts a helper process that sleeps sec seconds, as a
//	                 host module that runs an image converter would; returns its pid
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

const reviewJS = `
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

func reviewScripts(t testing.TB) string {
	return sbtest.WriteDir(t, map[string]string{"review.js": reviewJS, "slowrun.js": slowRunJS})
}

// bothModes runs f on an in-process sandbox and on a child, as TestContracts
// does, so a test can show the child breaking a contract the in-process
// sandbox keeps.
func bothModes(t *testing.T, opts proc.Options, f func(t *testing.T, newSandbox func(params) sandbox.Sandbox)) {
	dir := reviewScripts(t)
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

// Finding 1. A child's fds 3 and 4 are not close-on-exec, so any process
// the child's Go code starts inherits the request and reply pipes. While
// that process lives, the parent never sees end of file on the reply pipe:
// a child that dies is not noticed, its calls hang, and Close hangs, past
// Grace and every kill timer.
func TestReviewGrandchildHoldsTheReplyPipe(t *testing.T) {
	t.Run("fds 3 and 4 are close-on-exec in the child", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newChild(t, params{Dir: reviewScripts(t)}, proc.Options{})
		sbtest.Load(t, sb, "review.js")
		if got := sbtest.Call(t, sb, "fdsCloseOnExec"); got != "[true,true]" {
			t.Errorf("close-on-exec of fds 3 and 4 = %s, want [true,true]", got)
		}
	})
	t.Run("a child that started a helper process dies", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newChild(t, params{Dir: reviewScripts(t)}, proc.Options{Grace: 200 * time.Millisecond})
		sbtest.Load(t, sb, "review.js")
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

// Finding 3. Frames are encoded with json.Marshal, which HTML-escapes the
// result's json.RawMessage. A child's Call returns different bytes from an
// in-process one for any result with <, >, & or U+2028, and a result, log
// record or argument full of them grows up to six times on the wire.
func TestReviewResultBytesMatchInProcess(t *testing.T) {
	bothModes(t, proc.Options{}, func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "review.js")
		out, err := sb.Call(sbtest.Context(t), "echo", json.RawMessage(`"<b>Tom & Jerry</b>\u2028"`))
		if err != nil {
			t.Fatal(err)
		}
		if want := "[\"<b>Tom & Jerry</b>\u2028\"]"; string(out) != want {
			t.Errorf("echo returned %s, want %s", out, want)
		}
	})
}

// Finding 4a. The stderr tap scans only the first MiB of the child's stderr
// for the fatal line. A child that has written more than that before it
// runs out of memory is reported as ErrExited without ErrMemoryLimit.
func TestReviewMemoryDeathAfterAMiBOfStderr(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: reviewScripts(t)}, proc.Options{MemoryLimit: 256 << 20, Stderr: io.Discard})
	sbtest.Load(t, sb, "review.js")
	_, err := sb.Call(sbtest.Context(t), "chattyThenHungry", sbtest.Args(t, 1100)...)
	t.Logf("err = %v", err)
	if !errors.Is(err, proc.ErrExited) {
		t.Fatalf("err = %v, want ErrExited", err)
	}
	if !errors.Is(err, proc.ErrMemoryLimit) {
		t.Errorf("a child that ran out of memory after writing 1.1 MiB to stderr does not match ErrMemoryLimit")
	}
}

// Finding 4b. fatalLine takes any line that contains "ERROR: ThreadSanitizer"
// as the child's fatal line. When console output reaches the child's
// stderr, as it does with a Builder that sets Config.Log to a stderr
// handler, a script can log that text and have a later crash that has
// nothing to do with memory reported as ErrMemoryLimit. (A script can also
// hide a real memory death the same way, by logging any "fatal error:"-free
// ThreadSanitizer line first.)
func TestReviewScriptForgesTheMemoryClassification(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: reviewScripts(t)}, proc.Options{MemoryLimit: 256 << 20, Stderr: io.Discard})
	sbtest.Load(t, sb, "review.js")
	_, err := sb.Call(sbtest.Context(t), "forgeThenExit", sbtest.Args(t, 3)...)
	t.Logf("err = %v", err)
	if !errors.Is(err, proc.ErrExited) {
		t.Fatalf("err = %v, want ErrExited", err)
	}
	if errors.Is(err, proc.ErrMemoryLimit) {
		t.Errorf("a child that exited with status 3 matches ErrMemoryLimit because its script logged a ThreadSanitizer line")
	}
}

// Finding 4c. A memory death is recognised only by the first fatal line.
// When the runtime needs a new thread as memory runs out, a cgo-linked
// child (every race build, and any program that links cgo) can die with
// "runtime/cgo: pthread_create failed: Resource temporarily unavailable"
// and SIGABRT, which is not a fatal line, so the death is reported as
// ErrExited without ErrMemoryLimit. Under -race at a 64 MiB limit this was
// about half of all memory deaths; at 256 MiB none of 6.
func TestReviewMemoryDeathAsPthreadCreateFailure(t *testing.T) {
	leakcheck.Check(t)
	dir := reviewScripts(t)
	missed := 0
	const rounds = 8
	for range rounds {
		var stderr syncBuffer
		sb := newChild(t, params{Dir: dir}, proc.Options{MemoryLimit: 64 << 20, Stderr: &stderr})
		// Under -race, 64 MiB is little enough that Load itself sometimes
		// runs out; that death must be classified too.
		err := sb.Load(sbtest.Context(t), "review.js")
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

// Finding 10. New waits for the child's ready frame bounded only by ctx.
// A program that does not call Main and does not exit (any server whose
// main starts serving before it makes a sandbox) makes New with
// context.Background() wait forever, and the copy of the program it
// started keeps running, even after the parent exits, because only Main
// watches the request pipe. The hello frame Main sends at once is never
// used to bound the start.
func TestReviewStartWithoutMainIsUnbounded(t *testing.T) {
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

// Finding 12. An error crosses the wire with its text three times (the
// wireError's Text, and the ScriptError's Message and Stack), so a script
// that throws an Error with a 24 MiB message overflows the 64 MiB frame. The
// child then answers "proc: the result is too big to return", which is not
// a *ScriptError: the script's own exception reaches the caller as an
// infrastructure error. In-process it is a *ScriptError.
func TestReviewBigExceptionLosesItsType(t *testing.T) {
	bothModes(t, proc.Options{}, func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{})
		sbtest.Load(t, sb, "review.js")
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

// Finding 5. The parent starts the Limits.Deadline kill timer when the
// child's dispatcher takes a Call, but in the child that Call then waits in
// the sandbox's own queue while Run serves an event. In-process,
// Limits.Deadline starts when the call leaves that queue, so a Call made
// while a Run timer callback works for a second succeeds. In a child, the
// parent kills the whole child at Deadline + Grace, ending Run as well.
func TestReviewDeadlineKillWhileRunServesAnEvent(t *testing.T) {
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

// Finding 6. The parent arms a kill at the child's Limits.Deadline plus
// Grace without guarding the sum. A Builder that sets Limits.Deadline to
// math.MaxInt64 ("no deadline, really") overflows it to a negative
// duration, and every Load or Call kills the child at once. In-process the
// same Config works.
func TestReviewHugeDeadlineKillsEveryCall(t *testing.T) {
	bothModes(t, proc.Options{}, func(t *testing.T, newSandbox func(params) sandbox.Sandbox) {
		sb := newSandbox(params{Deadline: math.MaxInt64})
		if err := sb.Load(sbtest.Context(t), "review.js"); err != nil {
			t.Fatalf("Load: %v", err)
		}
		if out, err := sb.Call(sbtest.Context(t), "count"); err != nil || string(out) != "1" {
			t.Fatalf("count() = %s, %v", out, err)
		}
	})
}

// Finding 7. Each console record is a frame of up to 64 MiB, and the parent
// holds several copies of it at once: the frame, the Record copy
// json.Unmarshal makes, the decoded message, and the handler's output. A
// child limited to 256 MiB makes the parent's heap grow by several times
// the size of one console line, per child, however small the parent's own
// work. Measured without -race: a 16 MiB line grew the parent's heap by
// 87 MiB at its peak, a 32 MiB line (the largest a 256 MiB child could log)
// by 175 MiB, and a 60 MiB Call result by 179 MiB.
func TestReviewConsoleLineCostsTheParent(t *testing.T) {
	leakcheck.Check(t)
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	// 512 MiB so that a race build's child, whose shadow memory counts too,
	// can build the line; without -race a 256 MiB child logs 32 MiB lines.
	sb := newChild(t, params{Dir: reviewScripts(t)}, proc.Options{MemoryLimit: 512 << 20, Log: log})
	sbtest.Load(t, sb, "review.js")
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

// Finding 8. New re-executes os.Executable(), which on Linux is the path
// the program was started from, with " (deleted)" trimmed. When a deploy
// replaces the binary in place while the program runs, every later child
// runs the new program, not the parent's own code. /proc/self/exe would
// keep running the parent's binary. The "replaced" role replaces its own
// binary, as a deploy does, and then asks for a child.
func TestReviewReplacedBinary(t *testing.T) {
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
	cmd.Env = append(os.Environ(), roleEnv+"=replaced", "PROC_TEST_DIR="+reviewScripts(t))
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
	if err := sb.Load(ctx, "review.js"); err != nil {
		fmt.Println("Load:", err)
		return 1
	}
	fmt.Println("the child runs the parent's program")
	return 0
}

// Finding 9. The child stays in its parent's process group and keeps the
// default action for SIGINT, so a Ctrl-C at the terminal (or any signal to
// the group) kills every child at once, before a parent that handles
// SIGINT for a graceful shutdown can finish its calls. The parent itself
// survives, with every child sandbox poisoned.
func TestReviewInterruptKillsChildrenOfAGracefulParent(t *testing.T) {
	leakcheck.Check(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), roleEnv+"=graceful", "PROC_TEST_DIR="+reviewScripts(t))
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
	if err := sb.Load(ctx, "review.js"); err != nil {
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
