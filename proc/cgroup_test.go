// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// The cgroup tests need a delegated cgroup v2 that holds no processes, named
// by AJAR_CGROUP_PARENT. scripts/cgroup-test.sh runs go test in one.
func cgroupParent(t testing.TB) string {
	t.Helper()
	p := os.Getenv("AJAR_CGROUP_PARENT")
	if p == "" {
		t.Skip("AJAR_CGROUP_PARENT is not set; run the cgroup tests with scripts/cgroup-test.sh")
	}
	return p
}

func init() {
	orig := natives
	natives = sandbox.InstallerFunc(func(h sandbox.Host) error {
		if err := orig(h); err != nil {
			return err
		}
		vm := h.VM()
		if err := vm.Global().Set(context.Background(), "runtimeInfo", vm.FuncOf("runtimeInfo", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			cg, err := os.ReadFile("/proc/self/cgroup")
			return fmt.Sprintf("%d %s", runtime.GOMAXPROCS(0), strings.TrimSpace(string(cg))), err
		})); err != nil {
			return err
		}
		// hog(mib) starts a copy of the test binary that writes mib MiB and
		// sleeps, and returns its pid once the memory is written.
		if err := vm.Global().Set(context.Background(), "hog", vm.FuncOf("hog", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), roleEnv+"=hog", "HOG_MIB="+strconv.Itoa(args[0].Int()))
			out, err := cmd.StdoutPipe()
			if err != nil {
				return nil, err
			}
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
				return nil, err
			}
			go cmd.Wait()
			return cmd.Process.Pid, nil
		})); err != nil {
			return err
		}
		// threads(n) blocks n goroutines in a system call for a second, so
		// the runtime must start a thread for each.
		return vm.Global().Set(context.Background(), "threads", vm.FuncOf("threads", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			for range args[0].Int() {
				go syscall.Nanosleep(&syscall.Timespec{Sec: 1}, nil)
			}
			time.Sleep(2 * time.Second)
			return nil, nil
		}))
	})
}

const cgroupJS = `
import { pid } from "app:test";
let n = 0;
export function count() { return ++n; }
export async function getPid() { return await pid(); }
export function info() { return runtimeInfo(); }
export function hungry() { const a = []; for (;;) a.push(new Array(1e6).fill(1)); }
export function written(n) { return new Uint8Array(n).fill(1).length; }
export function helper(sec) { return spawn(sec); }
export function bigHelper(mib) { return hog(mib); }
export function exitNow(code) { exit(code); }
export function manyThreads(n) { threads(n); }
`

func cgroupScripts(t testing.TB) string {
	return sbtest.WriteDir(t, map[string]string{"cg.js": cgroupJS})
}

// cgroupChild starts a loaded child in a cgroup with limits cg under the
// test parent.
func cgroupChild(t *testing.T, dir string, cg proc.Cgroup, opts proc.Options) sandbox.Sandbox {
	t.Helper()
	cg.Parent = cgroupParent(t)
	opts.Cgroup = &cg
	sb := newChild(t, params{Dir: dir}, opts)
	sbtest.Load(t, sb, "cg.js")
	return sb
}

// noCgroupLeaks fails t if it leaves goroutines, fds or cgroups behind.
func noCgroupLeaks(t *testing.T) {
	leakcheck.Check(t)
	before := openFDs(t)
	t.Cleanup(func() {
		if left := cgroupsLeft(t); len(left) > 0 {
			t.Errorf("cgroups left behind: %v", left)
		}
		if after := openFDs(t); after > before {
			t.Errorf("open fds: %d before, %d after", before, after)
		}
	})
}

func cgroupsLeft(t testing.TB) []string {
	left, _ := filepath.Glob(filepath.Join("/sys/fs/cgroup", cgroupParent(t), fmt.Sprintf("ajar-%d-*", os.Getpid())))
	return left
}

func openFDs(t testing.TB) int {
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(fds)
}

// The child starts inside its cgroup: the Go runtime reads cpu.max as it
// starts and sizes GOMAXPROCS from it.
func TestCgroupHoldsFromTheStart(t *testing.T) {
	noCgroupLeaks(t)
	sb := cgroupChild(t, cgroupScripts(t), proc.Cgroup{CPUs: 3, Memory: 256 << 20, Pids: 64}, proc.Options{})
	var got string
	json.Unmarshal([]byte(sbtest.Call(t, sb, "info")), &got)
	procs, cg, _ := strings.Cut(got, " ")
	if procs != "3" || !strings.Contains(cg, fmt.Sprintf("/ajar-%d-", os.Getpid())) {
		t.Errorf("child GOMAXPROCS and cgroup = %q, want 3 from cpu.max, in a cgroup of its own", got)
	}
}

// A child that runs out of memory is killed by the kernel without affecting
// another child or an in-process sandbox.
func TestHungryChildIsKilled(t *testing.T) {
	noCgroupLeaks(t)
	dir := cgroupScripts(t)
	ctx := sbtest.Context(t)
	limits := proc.Cgroup{Memory: 256 << 20}
	hungry := cgroupChild(t, dir, limits, proc.Options{})
	other := cgroupChild(t, dir, limits, proc.Options{})
	local := sbtest.New(t, params{Dir: dir}.config())
	sbtest.Load(t, local, "cg.js")

	var died atomic.Bool
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var servedAfter [2]atomic.Int64
	for i, sb := range []sandbox.Sandbox{other, local} {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				after := died.Load()
				if _, err := sb.Call(ctx, "count"); err != nil {
					t.Errorf("sandbox %d failed while the hungry child ran: %v", i, err)
					return
				}
				if after {
					servedAfter[i].Add(1)
				}
			}
		})
	}
	start := time.Now()
	_, err := hungry.Call(ctx, "hungry")
	died.Store(true)
	t.Logf("hungry: %v, after %v", err, time.Since(start))
	if !errors.Is(err, proc.ErrMemoryLimit) || !errors.Is(err, proc.ErrExited) || !errors.Is(err, sandbox.ErrPoisoned) || errors.Is(err, proc.ErrPidsLimit) {
		t.Fatalf("hungry call: %v, want ErrMemoryLimit, ErrExited and ErrPoisoned", err)
	}
	if want := "sandbox: poisoned: proc: memory limit exceeded: the kernel killed the child process (memory.max 256 MiB)"; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
	<-hungry.(*proc.Sandbox).Done()
	if ex := hungry.(*proc.Sandbox).Exit(); ex.Reason != proc.OutOfMemory || ex.State != "signal: killed" || ex.Err != err {
		t.Errorf("Exit = %+v, want OutOfMemory by SIGKILL with the call's error", *ex)
	}
	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
	if servedAfter[0].Load() == 0 || servedAfter[1].Load() == 0 {
		t.Error("the other sandboxes did not serve after the kill")
	}
}

// memory.max counts the pages a child has written, not the address space it
// has mapped. A child whose mappings are far larger than the limit serves
// calls, and one that writes more than the limit is killed.
//
// The test does not check that a large allocation the script never writes
// is free. The Go runtime zeroes a new large span in full when part of it
// reuses heap pages freed earlier, which depends on what the GC freed
// before. A 256 MiB Uint8Array the script never wrote was charged in full in
// 4 of 300 runs, and in 15 of 300 under -race.
func TestCgroupCountsWrittenPages(t *testing.T) {
	noCgroupLeaks(t)
	dir := cgroupScripts(t)
	const limit = 64 << 20
	sb := cgroupChild(t, dir, proc.Cgroup{Memory: limit}, proc.Options{})
	status, err := os.ReadFile("/proc/" + sbtest.Call(t, sb, "getPid") + "/status")
	if err != nil {
		t.Fatal(err)
	}
	var vmSize int64
	for line := range strings.Lines(string(status)) {
		if rest, ok := strings.CutPrefix(line, "VmSize:"); ok {
			fmt.Sscan(rest, &vmSize)
			vmSize <<= 10
		}
	}
	if vmSize < 4*limit {
		t.Errorf("VmSize %d MiB; want a child that maps far more than memory.max %d MiB", vmSize>>20, limit>>20)
	}
	for i := range 3 {
		if got := sbtest.Call(t, sb, "count"); got != strconv.Itoa(i+1) {
			t.Errorf("count() = %s, want %d", got, i+1)
		}
	}
	sb = cgroupChild(t, dir, proc.Cgroup{Memory: 128 << 20}, proc.Options{})
	if _, err := sb.Call(sbtest.Context(t), "written", sbtest.Args(t, 256<<20)...); !errors.Is(err, proc.ErrMemoryLimit) {
		t.Errorf("written(256 MiB) under 128 MiB: err = %v, want ErrMemoryLimit", err)
	}
}

// A child that cannot start a thread under pids.max fails with ErrPidsLimit,
// never ErrMemoryLimit, though the runtime reports it as a failed
// pthread_create.
func TestPidsLimitIsNotMemory(t *testing.T) {
	noCgroupLeaks(t)
	dir := cgroupScripts(t)
	for _, pids := range []int64{2, 6} {
		opts := childOptions(t, params{Dir: dir}, proc.Options{Cgroup: &proc.Cgroup{Parent: cgroupParent(t), Pids: pids, Memory: 256 << 20}})
		sb, err := proc.New(sbtest.Context(t), opts)
		if err == nil {
			err = sb.Load(sbtest.Context(t), "cg.js")
			if err == nil {
				_, err = sb.Call(sbtest.Context(t), "written", sbtest.Args(t, 64<<20)...)
			}
			sb.Close()
		}
		t.Logf("pids.max %d: %v", pids, err)
		if !errors.Is(err, proc.ErrPidsLimit) || !errors.Is(err, proc.ErrExited) || errors.Is(err, proc.ErrMemoryLimit) {
			t.Errorf("pids.max %d: err = %v, want ErrPidsLimit", pids, err)
		}
	}
}

// A child that runs out of threads under pids.max while it serves ends with
// Reason PidsLimit.
func TestPidsLimitWhileServing(t *testing.T) {
	noCgroupLeaks(t)
	sb := cgroupChild(t, cgroupScripts(t), proc.Cgroup{Pids: 24}, proc.Options{})
	_, err := sb.Call(sbtest.Context(t), "manyThreads", sbtest.Args(t, 64)...)
	t.Logf("%v", err)
	<-sb.(*proc.Sandbox).Done()
	if ex := sb.(*proc.Sandbox).Exit(); ex.Reason != proc.PidsLimit || !errors.Is(err, proc.ErrPidsLimit) {
		t.Errorf("Exit = %+v, err = %v; want PidsLimit", *ex, err)
	}
}

// A process the child started dies with the child's cgroup, which without
// one it can outlive.
func TestCgroupKillsWhatTheChildStarted(t *testing.T) {
	noCgroupLeaks(t)
	sb := cgroupChild(t, cgroupScripts(t), proc.Cgroup{Pids: 64}, proc.Options{})
	pid, _ := strconv.Atoi(sbtest.Call(t, sb, "helper", 300))
	sb.Close()
	if !gone(pid) {
		t.Errorf("helper %d outlived Close", pid)
	}
}

// Close returns only once a process the child started has exited, not just
// left cgroup.procs. A process leaves cgroup.procs when its last thread
// starts to exit, before it frees its memory, so a helper with a large
// address space shows the gap.
func TestCgroupCloseWaitsForExit(t *testing.T) {
	noCgroupLeaks(t)
	sb := cgroupChild(t, cgroupScripts(t), proc.Cgroup{Pids: 64}, proc.Options{})
	pid, _ := strconv.Atoi(sbtest.Call(t, sb, "bigHelper", 1024))
	sb.Close()
	if !gone(pid) {
		t.Errorf("helper %d, with 1 GiB written, outlived Close", pid)
	}
}

// hog writes $HOG_MIB MiB, says so on stdout, and sleeps.
func hog() int {
	mib, _ := strconv.Atoi(os.Getenv("HOG_MIB"))
	b := make([]byte, mib<<20)
	for i := 0; i < len(b); i += 4096 {
		b[i] = 1
	}
	fmt.Println("ready")
	time.Sleep(time.Hour)
	runtime.KeepAlive(b)
	return 0
}

// Close racing the child's own exit leaves nothing behind.
func TestCgroupCloseRacesExit(t *testing.T) {
	noCgroupLeaks(t)
	dir := cgroupScripts(t)
	for i := range 40 {
		sb := cgroupChild(t, dir, proc.Cgroup{Memory: 256 << 20, Pids: 64}, proc.Options{})
		done := make(chan struct{})
		go func() {
			sb.Call(sbtest.Context(t), "exitNow", sbtest.Args(t, 3)...)
			close(done)
		}()
		time.Sleep(time.Duration(i%8) * 200 * time.Microsecond)
		sb.Close()
		<-done
	}
}

// Many children killed for memory at once all match ErrMemoryLimit.
func TestManyMemoryDeaths(t *testing.T) {
	noCgroupLeaks(t)
	dir := cgroupScripts(t)
	var wg sync.WaitGroup
	var missed atomic.Int64
	for range 16 {
		sb := cgroupChild(t, dir, proc.Cgroup{Memory: 64 << 20}, proc.Options{})
		wg.Go(func() {
			if _, err := sb.Call(sbtest.Context(t), "hungry"); !errors.Is(err, proc.ErrMemoryLimit) {
				missed.Add(1)
				t.Logf("%v", err)
			}
			sb.Close()
		})
	}
	wg.Wait()
	if n := missed.Load(); n > 0 {
		t.Errorf("%d of 16 memory deaths did not match ErrMemoryLimit", n)
	}
}

// A parent cgroup that holds processes, or one this program may not write,
// fails New with an error that says what Parent must be, and leaves nothing.
func TestCgroupParentRefused(t *testing.T) {
	cgroupParent(t)
	leakcheck.Check(t)
	self, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	own := strings.TrimSpace(strings.TrimPrefix(string(self), "0::"))
	parents := []string{own, "relative/path"}
	if os.Getuid() != 0 {
		parents = append(parents, "/ajar-proc-test-not-delegated")
	}
	for _, parent := range parents {
		opts := childOptions(t, params{Dir: cgroupScripts(t)}, proc.Options{Cgroup: &proc.Cgroup{Parent: parent, Memory: 64 << 20}})
		sb, err := proc.New(sbtest.Context(t), opts)
		if err == nil {
			sb.Close()
			t.Errorf("New with Parent %q succeeded", parent)
			continue
		}
		t.Logf("%s: %v", parent, err)
	}
	if _, err := os.Stat("/sys/fs/cgroup/ajar-proc-test-not-delegated"); err == nil {
		t.Error("New left /sys/fs/cgroup/ajar-proc-test-not-delegated behind")
	}
}

func TestCgroupOptionsRefused(t *testing.T) {
	leakcheck.Check(t)
	for _, cg := range []proc.Cgroup{{}, {Parent: "/x", Memory: -1}, {Parent: "/x", CPUs: -1}, {Parent: "/x", Pids: -1}} {
		if sb, err := proc.New(sbtest.Context(t), proc.Options{Cgroup: &cg}); err == nil {
			sb.Close()
			t.Errorf("New with Cgroup %+v succeeded", cg)
		}
	}
}

// A program that dies leaves its children's cgroups behind, and the next
// program to use the same parent removes them.
func TestCgroupsOfADeadProgramAreSwept(t *testing.T) {
	parent := cgroupParent(t)
	leakcheck.Check(t)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), roleEnv+"=cgcrash", "CGCRASH_DIR="+cgroupScripts(t))
	out, err := cmd.CombinedOutput()
	pid := cmd.Process.Pid
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("the crashing program ended with %v: %s", err, out)
	}
	left, _ := filepath.Glob(filepath.Join("/sys/fs/cgroup", parent, fmt.Sprintf("ajar-%d-*", pid)))
	if len(left) == 0 {
		t.Fatal("the crashing program left no cgroup")
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, l := range left {
		for populated(l) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	sb := cgroupChild(t, cgroupScripts(t), proc.Cgroup{Pids: 64}, proc.Options{})
	sb.Close()
	for _, l := range left {
		if _, err := os.Stat(l); err == nil {
			t.Errorf("%s survived the sweep", l)
		}
	}
}

func populated(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
	return err == nil && strings.Contains(string(b), "populated 1")
}

// cgCrash starts a child in a cgroup and SIGKILLs this process, so nothing
// removes the cgroup.
func cgCrash() int {
	raw, _ := json.Marshal(params{Dir: os.Getenv("CGCRASH_DIR")})
	sb, err := proc.New(context.Background(), proc.Options{Params: raw, Cgroup: &proc.Cgroup{Parent: os.Getenv("AJAR_CGROUP_PARENT"), Pids: 64}})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_ = sb
	syscall.Kill(os.Getpid(), syscall.SIGKILL)
	return 1
}

// BenchmarkCgroup measures New, Load and Close of a child in a cgroup with
// each limit, against BenchmarkStart.
func BenchmarkCgroup(b *testing.B) {
	p := params{Dir: cgroupScripts(b)}
	for _, bc := range []struct {
		name string
		cg   proc.Cgroup
	}{
		{"pids", proc.Cgroup{Pids: 64}},
		{"memory", proc.Cgroup{Memory: 256 << 20}},
		{"cpus=1", proc.Cgroup{CPUs: 1}},
		{"cpus=2", proc.Cgroup{CPUs: 2}},
		{"all", proc.Cgroup{Memory: 256 << 20, CPUs: 2, Pids: 64}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			bc.cg.Parent = cgroupParent(b)
			opts := childOptions(b, p, proc.Options{Cgroup: &bc.cg})
			for b.Loop() {
				sb, err := proc.New(context.Background(), opts)
				if err != nil {
					b.Fatal(err)
				}
				if err := sb.Load(context.Background(), "cg.js"); err != nil {
					b.Fatal(err)
				}
				sb.Close()
			}
		})
	}
}
