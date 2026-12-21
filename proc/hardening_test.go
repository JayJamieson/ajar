// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
)

func TestOversizedFrameKillsTheChild(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: writeScripts(t), Corrupt: true}, proc.Options{})
	sbtest.Load(t, sb, "main.js")
	pid := pidOf(t, sb)
	before := heapBytes()
	_, err := sb.Call(sbtest.Context(t), "corruptPipe")
	if !errors.Is(err, sandbox.ErrPoisoned) || !errors.Is(err, proc.ErrExited) || !strings.Contains(err.Error(), "4294967295 bytes is over the limit") {
		t.Fatalf("err = %v, want a protocol error that poisons", err)
	}
	if !sb.Poisoned() {
		t.Fatal("not poisoned")
	}
	if grew := int64(heapBytes()) - int64(before); grew > 16<<20 {
		t.Errorf("the parent's heap grew by %d bytes", grew)
	}
	waitGone(t, pid, time.Second)
}

func TestUnansweredCallIsKilledAtGrace(t *testing.T) {
	const grace = 200 * time.Millisecond
	mine := errors.New("the caller gave up")
	for _, tc := range []struct {
		name     string
		deadline time.Duration // Limits.Deadline
		ctx      func() (context.Context, context.CancelFunc)
		want     error
	}{
		{"context deadline", 0, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}, sandbox.ErrDeadline},
		{"cancelled context", 0, func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancelCause(context.Background())
			t := time.AfterFunc(100*time.Millisecond, func() { cancel(mine) })
			return ctx, func() { t.Stop(); cancel(nil) }
		}, mine},
		{"Limits.Deadline", 100 * time.Millisecond, func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}, sandbox.ErrDeadline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leakcheck.Check(t)
			sb := newChild(t, params{Dir: writeScripts(t), Deadline: tc.deadline}, proc.Options{Grace: grace})
			sbtest.Load(t, sb, "main.js")
			pid := pidOf(t, sb)
			ctx, cancel := tc.ctx()
			defer cancel()
			start := time.Now()
			_, err := sb.Call(ctx, "blockVM")
			took := time.Since(start)
			t.Logf("%v after %v", err, took)
			if !errors.Is(err, tc.want) || !errors.Is(err, sandbox.ErrPoisoned) || !errors.Is(err, proc.ErrExited) || errors.Is(err, proc.ErrMemoryLimit) {
				t.Fatalf("err = %v, want %v, ErrPoisoned and ErrExited", err, tc.want)
			}
			if !strings.Contains(err.Error(), "did not stop within 200ms and was killed") {
				t.Errorf("err = %v, want it to say the child was killed", err)
			}
			if took < 300*time.Millisecond || took > 3*time.Second {
				t.Errorf("killed after %v, want about 100ms + Grace", took)
			}
			if _, again := sb.Call(sbtest.Context(t), "count"); again == nil || again.Error() != err.Error() {
				t.Errorf("a later call returned %v, want %v", again, err)
			}
			waitGone(t, pid, time.Second)
		})
	}
}

// A child whose sandbox is poisoned exits without waiting for Close, so a
// poisoned sandbox that is never closed holds no process.
func TestPoisonedChildExitsWithoutClose(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: writeScripts(t), Deadline: 50 * time.Millisecond}, proc.Options{})
	sbtest.Load(t, sb, "main.js")
	pid := pidOf(t, sb)
	if _, err := sb.Call(sbtest.Context(t), "spin"); !errors.Is(err, sandbox.ErrDeadline) || errors.Is(err, proc.ErrExited) {
		t.Fatalf("err = %v, want the child's own deadline", err)
	}
	waitGone(t, pid, 2*time.Second)
}

// Close ends a child whose VM is stuck in Go code within Grace; in-process,
// Close would wait for the VM forever.
func TestCloseEndsAStuckChild(t *testing.T) {
	leakcheck.Check(t)
	const grace = 200 * time.Millisecond
	sb := newChild(t, params{Dir: writeScripts(t)}, proc.Options{Grace: grace})
	sbtest.Load(t, sb, "main.js")
	pid := pidOf(t, sb)
	stuck := make(chan error, 1)
	go func() {
		_, err := sb.Call(context.Background(), "blockVM")
		stuck <- err
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	sb.Close()
	if took := time.Since(start); took > 3*grace {
		t.Errorf("Close took %v with Grace %v", took, grace)
	}
	if err := <-stuck; err != sandbox.ErrClosed {
		t.Fatalf("the stuck call: err = %v, want ErrClosed", err)
	}
	if !gone(pid) {
		t.Fatalf("child %d outlived Close", pid)
	}
}

// A request whose context ends while it waits behind a stuck one returns at
// once, unpoisoned, as it does in-process.
func TestQueuedRequestEndsWithoutWaiting(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: writeScripts(t)}, proc.Options{Grace: 200 * time.Millisecond})
	sbtest.Load(t, sb, "main.js")
	stuck, cancelStuck := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelStuck()
	stuckErr := make(chan error, 1)
	go func() {
		_, err := sb.Call(stuck, "blockVM")
		stuckErr <- err
	}()
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := sb.Call(ctx, "count"); err != context.DeadlineExceeded {
		t.Fatalf("queued call: err = %v, want context.DeadlineExceeded itself", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("the queued call returned after %v", took)
	}
	if sb.Poisoned() {
		t.Fatal("a queued call's context poisoned the sandbox")
	}
	cancelStuck()
	if err := <-stuckErr; !errors.Is(err, proc.ErrExited) {
		t.Fatalf("stuck call: err = %v, want ErrExited", err)
	}
}

func TestChildThatExits(t *testing.T) {
	dir := writeScripts(t)
	t.Run("in the Builder", func(t *testing.T) {
		leakcheck.Check(t)
		_, err := proc.New(sbtest.Context(t), childOptions(t, params{Dir: dir, Exit: 3}, proc.Options{}))
		if !errors.Is(err, proc.ErrExited) || errors.Is(err, proc.ErrMemoryLimit) || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "while it was building its sandbox") {
			t.Fatalf("err = %v, want ErrExited with its status", err)
		}
	})
	t.Run("Builder error", func(t *testing.T) {
		leakcheck.Check(t)
		_, err := proc.New(sbtest.Context(t), childOptions(t, params{Dir: dir, Fail: "no such tenant"}, proc.Options{}))
		if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, proc.ErrExited) || !strings.Contains(err.Error(), "no such tenant") {
			t.Fatalf("err = %v, want the Builder's error", err)
		}
	})
	t.Run("during a call", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newChild(t, params{Dir: dir}, proc.Options{})
		sbtest.Load(t, sb, "main.js")
		pid := pidOf(t, sb)
		_, err := sb.Call(sbtest.Context(t), "exitNow", sbtest.Args(t, 3)...)
		if !errors.Is(err, proc.ErrExited) || !errors.Is(err, sandbox.ErrPoisoned) || errors.Is(err, proc.ErrMemoryLimit) || err.Error() != "sandbox: poisoned: proc: child process exited (exit status 3)" {
			t.Fatalf("err = %v, want ErrExited and ErrPoisoned", err)
		}
		if _, again := sb.Call(sbtest.Context(t), "count"); again == nil || again.Error() != err.Error() {
			t.Errorf("a later call returned %v, want %v", again, err)
		}
		waitGone(t, pid, time.Second)
	})
	t.Run("killed from outside", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newChild(t, params{Dir: dir}, proc.Options{})
		sbtest.Load(t, sb, "main.js")
		syscall.Kill(pidOf(t, sb), syscall.SIGKILL)
		deadline := time.Now().Add(time.Second)
		for !sb.Poisoned() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		_, err := sb.Call(sbtest.Context(t), "count")
		if !sb.Poisoned() || !errors.Is(err, proc.ErrExited) || !strings.Contains(err.Error(), "signal: killed") {
			t.Fatalf("Poisoned() = %v, err = %v; want ErrExited without waiting for a call", sb.Poisoned(), err)
		}
	})
}

// noMain is a program that forgot proc.Main: it asks for a child sandbox,
// whose copy of the program asks for one too. It prints New's error on
// stdout, which in the copy is the parent's Options.Stderr.
func noMain() int {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sb, err := proc.New(ctx, proc.Options{Stderr: os.Stderr})
	if err != nil {
		fmt.Printf("process %d: ErrExited=%v: %v\n", os.Getpid(), errors.Is(err, proc.ErrExited), err)
		return 1
	}
	sb.Close()
	return 0
}

func TestProgramWithoutMain(t *testing.T) {
	leakcheck.Check(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), roleEnv+"=nomain")
	var stdout, stderr syncBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	cmd.Run()
	t.Logf("took %v\nstdout: %s\nstderr: %s", time.Since(start), &stdout, &stderr)
	if !strings.Contains(stdout.String(), "ErrExited=true: proc: child process exited (exit status 1), before it called proc.Main; the program must call proc.Main first") {
		t.Errorf("New's error in the program does not name proc.Main")
	}
	if n := strings.Count(stderr.String(), "ErrExited=false: proc: New was called in a child process that did not call proc.Main"); n != 1 {
		t.Errorf("the child refused New %d times, want once: no fork loop", n)
	}
}

// orphaner starts a child, prints its process id, and waits to be killed.
func orphaner() int {
	ctx := context.Background()
	raw, _ := json.Marshal(params{Dir: os.Getenv("PROC_TEST_DIR")})
	sb, err := proc.New(ctx, proc.Options{Params: raw, Grace: 200 * time.Millisecond, Stderr: os.Stderr})
	if err == nil {
		err = sb.Load(ctx, "main.js")
	}
	var out json.RawMessage
	if err == nil {
		out, err = sb.Call(ctx, "getPid")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if os.Getenv("PROC_TEST_BLOCK") != "" {
		go sb.Call(ctx, "blockVM")
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Println(string(out))
	time.Sleep(time.Hour)
	return 0
}

func TestParentDeathLeavesNoChild(t *testing.T) {
	dir := writeScripts(t)
	for _, block := range []string{"", "1"} {
		t.Run("VM stuck="+strconv.FormatBool(block != ""), func(t *testing.T) {
			leakcheck.Check(t)
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), roleEnv+"=orphaner", "PROC_TEST_DIR="+dir, "PROC_TEST_BLOCK="+block)
			var stderr syncBuffer
			cmd.Stderr = &stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			line, err := bufio.NewReader(stdout).ReadString('\n')
			pid, perr := strconv.Atoi(strings.TrimSpace(line))
			if err != nil || perr != nil {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatalf("reading the child's pid: %v %v\n%s", err, perr, &stderr)
			}
			if gone(pid) {
				t.Fatalf("child %d is not running before its parent dies", pid)
			}
			killed := time.Now()
			cmd.Process.Kill()
			cmd.Wait()
			waitGone(t, pid, 5*time.Second)
			t.Logf("child %d gone %v after its parent was killed", pid, time.Since(killed))
		})
	}
}

func TestConsoleReachesTheParentLog(t *testing.T) {
	leakcheck.Check(t)
	var buf syncBuffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	sb := newChild(t, params{Dir: writeScripts(t)}, proc.Options{Log: log, Name: "acme"})
	sbtest.Load(t, sb, "main.js")
	sbtest.Call(t, sb, "say", "hello from the child")
	var rec map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &rec); err != nil {
		t.Fatalf("log: %v\n%s", err, &buf)
	}
	if rec["level"] != "WARN" || rec["msg"] != "hello from the child" || rec["sandbox"] != "acme" || rec["time"] == nil {
		t.Fatalf("record = %v", rec)
	}
}

func TestFrameLimit(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: writeScripts(t)}, proc.Options{})
	sbtest.Load(t, sb, "main.js")
	ctx := sbtest.Context(t)
	huge := make(json.RawMessage, 64<<20+2)
	for i := range huge {
		huge[i] = 'x'
	}
	huge[0], huge[len(huge)-1] = '"', '"'
	if _, err := sb.Call(ctx, "echo", huge); err == nil || !strings.Contains(err.Error(), "over the frame limit") {
		t.Fatalf("a 64 MiB argument: err = %v, want the frame limit", err)
	}
	if _, err := sb.Call(ctx, "big", sbtest.Args(t, 64<<20)...); err == nil || !strings.Contains(err.Error(), "too big to return") {
		t.Fatalf("a 64 MiB result: err = %v, want the frame limit", err)
	}
	if sb.Poisoned() {
		t.Fatal("the frame limit poisoned the sandbox")
	}
	if got := sbtest.Call(t, sb, "echo", 1); got != "[1]" {
		t.Fatalf("echo(1) afterwards = %s", got)
	}
}

func TestOptionsRefused(t *testing.T) {
	leakcheck.Check(t)
	for _, opts := range []proc.Options{
		{MemoryLimit: -1},
		{Grace: -time.Second},
		{Params: json.RawMessage("{not json")},
	} {
		if sb, err := proc.New(sbtest.Context(t), opts); err == nil {
			sb.Close()
			t.Errorf("New(%+v) succeeded", opts)
		}
	}
}

// A child that exits while a process it started holds the pipes is noticed
// without end of file on the reply pipe, and the parent's write of Params
// larger than a pipe's buffer, which the helper never reads, does not block
// for good.
func TestChildWhoseHelperHoldsThePipes(t *testing.T) {
	var out syncBuffer
	// The helper outlives the leak check.
	t.Cleanup(func() {
		if pid, err := strconv.Atoi(strings.TrimSpace(out.String())); err == nil {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	leakcheck.Check(t)
	prog := filepath.Join(t.TempDir(), "forks")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\nsleep 30 &\necho $!\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		params := json.RawMessage(`"` + strings.Repeat("x", 1<<20) + `"`)
		sb, err := proc.New(context.Background(), proc.Options{Path: prog, Params: params, Grace: 200 * time.Millisecond, Stderr: &out})
		if err == nil {
			sb.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Logf("New after %v: %v", time.Since(start), err)
		if !errors.Is(err, proc.ErrExited) || !strings.Contains(err.Error(), "exit status 3") {
			t.Fatalf("err = %v, want ErrExited with exit status 3", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("New has not returned 5s after the child exited, with Grace 200ms; helper %s holds the reply pipe", strings.TrimSpace(out.String()))
	}
}

// A child's result costs the parent the result itself and no copy of it.
// Measured, a 60 MiB result grew the parent's heap by 120 MiB at its peak
// when the result crossed inside the frame's JSON, and by 60 MiB as the
// frame's payload.
func TestResultCostsTheParentOneCopy(t *testing.T) {
	leakcheck.Check(t)
	sb := newChild(t, params{Dir: writeScripts(t)}, proc.Options{})
	sbtest.Load(t, sb, "main.js")
	const size = 32 << 20
	var out json.RawMessage
	grew := peakHeapGrowth(t, func() {
		var err error
		if out, err = sb.Call(sbtest.Context(t), "big", sbtest.Args(t, size)...); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("a %d MiB result grew the parent's heap by %d MiB at its peak", len(out)>>20, grew>>20)
	if grew > size*3/2 {
		t.Errorf("the parent's heap grew by %d MiB for a %d MiB result", grew>>20, size>>20)
	}
}

// peakHeapGrowth returns how far the heap grew above its size before f, at
// its highest while f ran, sampled every 100 µs.
func peakHeapGrowth(t *testing.T, f func()) int64 {
	t.Helper()
	runtime.GC()
	before := heapBytes()
	peak := before
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			peak = max(peak, heapBytes())
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Microsecond):
			}
		}
	}()
	func() {
		defer func() {
			close(stop)
			<-sampled
		}()
		f()
	}()
	return int64(peak) - int64(before)
}

// A console line, or a log attribute such as an uncaught error's stack,
// reaches Options.Log cut to 64 KiB at a character boundary.
func TestLongLogTextIsCut(t *testing.T) {
	leakcheck.Check(t)
	var buf syncBuffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	dir := sbtest.WriteDir(t, map[string]string{"cut.js": `
		export function say(n) { console.warn("x" + "é".repeat(n)); }
		export function later(n) { setTimeout(() => { throw new Error("x" + "é".repeat(n)); }, 0); }
	`})
	sb := newChild(t, params{Dir: dir}, proc.Options{Log: log})
	sbtest.Load(t, sb, "cut.js")
	sbtest.Call(t, sb, "say", 100_000)
	sbtest.Call(t, sb, "later", 100_000)
	if err := sb.Run(sbtest.Context(t)); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for line := range strings.Lines(buf.String()) {
		var rec struct{ Msg, Error string }
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		texts = append(texts, rec.Msg, rec.Error)
	}
	if len(texts) != 4 {
		t.Fatalf("records:\n%s", &buf)
	}
	for _, text := range []string{texts[0], texts[3]} {
		if strings.ContainsRune(text, utf8.RuneError) || !strings.Contains(text, "éé") || !strings.HasSuffix(text, " bytes cut]") || len(text) > 64<<10+32 {
			t.Errorf("text of %d bytes, ending %q: want at most 64 KiB of it, cut between characters", len(text), text[max(0, len(text)-40):])
		}
	}
}

// A script that reaches os.Stderr cannot write the line that decides
// whether its child died of memory: it can neither make another death look
// like memory, nor hide a memory death behind an earlier fatal line.
func TestScriptCannotForgeTheMemoryClassification(t *testing.T) {
	dir := writeScripts(t)
	for _, tc := range []struct {
		fn     string
		args   []any
		memory bool
	}{
		{"forge", []any{"fatal error: runtime: out of memory", 3}, false},
		{"bury", []any{"fatal error: concurrent map writes"}, true},
	} {
		t.Run(tc.fn, func(t *testing.T) {
			leakcheck.Check(t)
			sb := newChild(t, params{Dir: dir}, proc.Options{MemoryLimit: 256 << 20})
			sbtest.Load(t, sb, "main.js")
			_, err := sb.Call(sbtest.Context(t), tc.fn, sbtest.Args(t, tc.args...)...)
			t.Logf("%v", err)
			if !errors.Is(err, proc.ErrExited) || errors.Is(err, proc.ErrMemoryLimit) != tc.memory {
				t.Errorf("err = %v; want ErrExited, and ErrMemoryLimit %v", err, tc.memory)
			}
		})
	}
}

// The child's "sandbox poisoned" record names the caller's cause, as an
// in-process sandbox's does: the cause a cancelled context carries, and
// sandbox.ErrDeadline for a context deadline.
func TestPoisonedRecordNamesTheCause(t *testing.T) {
	dir := writeScripts(t)
	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want string
	}{
		{"cancelled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancelCause(context.Background())
			timer := time.AfterFunc(50*time.Millisecond, func() { cancel(errors.New("the caller gave up")) })
			return ctx, func() { timer.Stop(); cancel(nil) }
		}, "the caller gave up"},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 50*time.Millisecond)
		}, "sandbox: deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leakcheck.Check(t)
			var buf syncBuffer
			sb := newChild(t, params{Dir: dir}, proc.Options{Log: slog.New(slog.NewJSONHandler(&buf, nil))})
			sbtest.Load(t, sb, "main.js")
			ctx, cancel := tc.ctx()
			defer cancel()
			if _, err := sb.Call(ctx, "sleepy", sbtest.Args(t, 3_600_000)...); !errors.Is(err, sandbox.ErrPoisoned) {
				t.Fatalf("err = %v, want ErrPoisoned", err)
			}
			sb.Close()
			var rec struct{ Msg, Cause string }
			for line := range strings.Lines(buf.String()) {
				if json.Unmarshal([]byte(line), &rec); rec.Msg == "sandbox poisoned" {
					break
				}
			}
			if rec.Cause != tc.want {
				t.Errorf("the poisoned record's cause = %q, want %q\n%s", rec.Cause, tc.want, &buf)
			}
		})
	}
}

// Params count against MemoryLimit: the child sets its limit before it
// reads them. The Builder ignores the padding.
func TestParamsCountAgainstTheMemoryLimit(t *testing.T) {
	leakcheck.Check(t)
	raw, err := json.Marshal(struct {
		Dir     string
		Padding string
	}{writeScripts(t), strings.Repeat("x", 60<<20)})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	sb, err := proc.New(sbtest.Context(t), proc.Options{Params: raw, MemoryLimit: 48 << 20})
	if err == nil {
		sb.Close()
	}
	t.Logf("after %v: %.200v", time.Since(start), err)
	if !errors.Is(err, proc.ErrMemoryLimit) {
		t.Errorf("New with 60 MiB of Params and a 48 MiB limit: err = %.200v, want ErrMemoryLimit", err)
	}
}

// hanger asks for a child whose Builder never returns, and waits to be
// killed.
func hanger() int {
	raw, _ := json.Marshal(params{Hang: os.Getenv("PROC_TEST_PIDFILE")})
	proc.New(context.Background(), proc.Options{Params: raw, Grace: 200 * time.Millisecond, Stderr: os.Stderr})
	return 1
}

// A child whose Builder hangs still ends when its parent dies.
func TestParentDeathEndsAHangingBuilder(t *testing.T) {
	leakcheck.Check(t)
	pidfile := filepath.Join(t.TempDir(), "child")
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), roleEnv+"=hanger", "PROC_TEST_PIDFILE="+pidfile)
	var stderr syncBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	var pid int
	for start := time.Now(); pid == 0; time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the Builder did not start\n%s", &stderr)
		}
		b, _ := os.ReadFile(pidfile)
		pid, _ = strconv.Atoi(string(b))
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	killed := time.Now()
	cmd.Process.Kill()
	cmd.Wait()
	waitGone(t, pid, 5*time.Second)
	t.Logf("child %d gone %v after its parent was killed", pid, time.Since(killed))
}

// A child refuses New, so a Builder that asks for a child of its own
// cannot start a chain of processes without end.
func TestChildRefusesNew(t *testing.T) {
	leakcheck.Check(t)
	_, err := proc.New(sbtest.Context(t), childOptions(t, params{Dir: writeScripts(t), Nest: true}, proc.Options{}))
	t.Logf("%v", err)
	if err == nil || !strings.Contains(err.Error(), "a child process that proc.Main serves") {
		t.Fatalf("err = %v, want New refused in the child", err)
	}
}

// TestStartTimeout starts a program that never calls Main. New ends after
// Options.StartTimeout when it is set, and after three seconds when it is
// zero, and a child that starts in time is unaffected by a short one.
func TestStartTimeout(t *testing.T) {
	prog := filepath.Join(t.TempDir(), "server")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		min, max time.Duration
		says     string
	}{
		{"custom", 300 * time.Millisecond, 300 * time.Millisecond, 2 * time.Second, "300ms"},
		{"default", 0, 3 * time.Second, 5 * time.Second, "3s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leakcheck.Check(t)
			start := time.Now()
			sb, err := proc.New(context.Background(), proc.Options{Path: prog, Grace: 200 * time.Millisecond, StartTimeout: tc.timeout})
			el := time.Since(start)
			if err == nil {
				sb.Close()
				t.Fatal("New succeeded for a program that never calls Main")
			}
			if el < tc.min || el > tc.max {
				t.Errorf("New returned after %v; want between %v and %v", el, tc.min, tc.max)
			}
			if !errors.Is(err, proc.ErrExited) || !strings.Contains(err.Error(), "killed "+tc.says+" after it started") {
				t.Errorf("New = %v; want ErrExited, naming %s", err, tc.says)
			}
		})
	}
	t.Run("in time", func(t *testing.T) {
		leakcheck.Check(t)
		sb := newChild(t, params{Dir: writeScripts(t)}, proc.Options{StartTimeout: 2 * time.Second})
		sbtest.Load(t, sb, "main.js")
	})
	t.Run("negative", func(t *testing.T) {
		if _, err := proc.New(context.Background(), proc.Options{StartTimeout: -time.Second}); err == nil {
			t.Error("New accepted a negative StartTimeout")
		}
	})
}

// TestPanickingLogHandler gives a child a log handler that panics on every
// record, once in the parent's Options.Log, which handles the child's
// console records, and once as the Builder's Config.Log in the child. The
// records are dropped, the program keeps running, the sandbox is not
// poisoned, and the panic is reported once.
func TestPanickingLogHandler(t *testing.T) {
	t.Run("parent", func(t *testing.T) {
		leakcheck.Check(t)
		report := captureStderr(t)
		sb := newChild(t, params{Dir: writeScripts(t)}, proc.Options{Log: slog.New(panickyHandler{})})
		sbtest.Load(t, sb, "main.js")
		for range 3 {
			if got := sbtest.Call(t, sb, "say", "hello"); got != `"hello"` {
				t.Fatalf("say = %s", got)
			}
		}
		if sb.Poisoned() {
			t.Error("a panicking log handler poisoned the sandbox")
		}
		sb.Close()
		if got := strings.Count(report(), "ajar: a log handler panicked"); got != 1 {
			t.Errorf("%d reports of the panic on the parent's standard error; want 1", got)
		}
	})
	t.Run("child", func(t *testing.T) {
		leakcheck.Check(t)
		var stderr syncBuffer
		sb := newChild(t, params{Dir: writeScripts(t), PanicLog: true}, proc.Options{Stderr: &stderr})
		sbtest.Load(t, sb, "main.js")
		for range 3 {
			if got := sbtest.Call(t, sb, "say", "hello"); got != `"hello"` {
				t.Fatalf("say = %s", got)
			}
		}
		if sb.Poisoned() {
			t.Error("a panicking log handler poisoned the child sandbox")
		}
		sb.Close()
		if got := strings.Count(stderr.String(), "ajar: a log handler panicked"); got != 1 {
			t.Errorf("%d reports of the panic in the child's output; want 1:\n%s", got, stderr.String())
		}
	})
}

// captureStderr points os.Stderr at a pipe until the test ends, and returns
// a function that restores it and returns what was written.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() { buf.ReadFrom(r); close(done) }()
	var once sync.Once
	restore := func() string {
		once.Do(func() {
			os.Stderr = saved
			w.Close()
			<-done
			r.Close()
		})
		return buf.String()
	}
	t.Cleanup(func() { restore() })
	return restore
}
