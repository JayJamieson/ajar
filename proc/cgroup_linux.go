// SPDX-License-Identifier: MIT

//go:build linux

package proc

import (
	"bufio"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/containerd/cgroups/v3"
	"github.com/containerd/cgroups/v3/cgroup2"
)

const cgroupRoot = "/sys/fs/cgroup"

// group is one child's cgroup.
type group struct {
	m    *cgroup2.Manager
	path string // the directory, cgroupRoot included
	cg   *Cgroup
}

var groupSeq atomic.Uint64

// groupPrefix names this process's cgroups, so that sweep can tell which
// ones a dead program left.
func groupPrefix(pid int) string { return "ajar-" + strconv.Itoa(pid) + "-" }

// newGroup makes an empty cgroup for one child under cg.Parent.
func newGroup(cg *Cgroup) (*group, error) {
	if cgroups.Mode() != cgroups.Unified {
		return nil, fmt.Errorf("proc: Options.Cgroup needs the cgroup v2 unified hierarchy at %s: %w", cgroupRoot, errors.ErrUnsupported)
	}
	if err := cgroup2.VerifyGroupPath(cg.Parent); err != nil {
		return nil, fmt.Errorf("proc: Cgroup.Parent %q: %w", cg.Parent, err)
	}
	sweep(cg.Parent)
	parent, err := cgroup2.Load(cg.Parent)
	if err != nil {
		return nil, err
	}
	name := groupPrefix(os.Getpid()) + strconv.FormatUint(groupSeq.Add(1), 10)
	m, err := parent.NewChild(name, resources(cg))
	if err != nil {
		return nil, fmt.Errorf("proc: making a cgroup under %s, which must be a delegated cgroup v2 that holds no processes: %w", cg.Parent, err)
	}
	return &group{m: m, path: filepath.Join(cgroupRoot, cg.Parent, name), cg: cg}, nil
}

func resources(cg *Cgroup) *cgroup2.Resources {
	r := &cgroup2.Resources{}
	if cg.Memory > 0 {
		r.Memory = &cgroup2.Memory{Max: ptr(cg.Memory), Swap: ptr(int64(0)), OOMGroup: ptr(true)}
	}
	if cg.CPUs > 0 {
		const period = 100_000
		r.CPU = &cgroup2.CPU{Max: cgroup2.NewCPUMax(ptr(max(int64(cg.CPUs*period), 1000)), ptr(uint64(period)))}
	}
	if cg.Pids > 0 {
		r.Pids = &cgroup2.Pids{Max: cg.Pids}
	}
	return r
}

func ptr[T any](v T) *T { return &v }

// start makes cmd start inside the cgroup. The caller closes the returned
// directory once cmd has started.
func (g *group) start(cmd *exec.Cmd) (*os.File, error) {
	dir, err := os.Open(g.path)
	if err != nil {
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	return dir, nil
}

// ended reads the cgroup's event counters once the child is reaped.
func (g *group) ended(state *os.ProcessState) groupEnd {
	var end groupEnd
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL {
		if st, err := g.m.StatFiltered(cgroup2.StatMemoryEvents); err == nil && st.MemoryEvents != nil {
			end.oomKill = st.MemoryEvents.OomKill > 0 || st.MemoryEvents.OomGroupKill > 0
		}
	}
	// The library reads pids.current and pids.max but not pids.events.
	end.pidsMax = eventCount(filepath.Join(g.path, "pids.events"), "max") > 0
	return end
}

// eventCount returns a counter from a cgroup's flat-keyed events file, or 0.
func eventCount(file, key string) uint64 {
	f, err := os.Open(file)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), " "); ok && k == key {
			n, _ := strconv.ParseUint(v, 10, 64)
			return n
		}
	}
	return 0
}

// remove kills whatever is left in the cgroup, waits up to wait for every
// process in it to exit, and removes it.
//
// A process leaves cgroup.procs when its last thread starts to exit, before
// it frees its memory and files and long before it becomes a zombie. So
// remove also waits for each process it saw to become a zombie or be
// reaped. Without that, Close could return while a process the child
// started still held memory (TestCgroupCloseWaitsForExit).
func (g *group) remove(wait time.Duration) error {
	deadline := time.Now().Add(wait)
	seen := map[uint64]bool{}
	procs := func() []uint64 {
		ps, _ := g.m.Procs(true)
		for _, p := range ps {
			seen[p] = true
		}
		return ps
	}
	procs() // before the kill, so a process that dies at once is still waited for
	if err := g.m.Kill(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// cgroup.kill only sends SIGKILL.
	for ; ; time.Sleep(time.Millisecond) {
		left := procs()
		for p := range seen {
			if g.exited(p) {
				delete(seen, p)
			}
		}
		if len(left) == 0 && len(seen) == 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("proc: cgroup %s still holds processes %v %v after cgroup.kill", g.path, slices.Sorted(maps.Keys(seen)), wait)
		}
	}
	return g.m.Delete()
}

// exited reports that pid is a zombie or gone. A pid that is alive but no
// longer in this cgroup was reused by another process after the one remove
// saw was reaped.
func (g *group) exited(pid uint64) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	_, rest, _ := strings.Cut(string(stat), ") ")
	if rest == "" || rest[0] == 'Z' || rest[0] == 'X' {
		return true
	}
	cg, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return true
	}
	own := strings.TrimPrefix(g.path, cgroupRoot)
	for line := range strings.Lines(string(cg)) {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok && (p == own || strings.HasPrefix(p, own+"/")) {
			return false
		}
	}
	return true
}

// sweep removes the empty cgroups under parent that programs which have
// since died left behind.
func sweep(parent string) {
	entries, _ := os.ReadDir(filepath.Join(cgroupRoot, parent))
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), "ajar-")
		if !ok || !e.IsDir() {
			continue
		}
		pidText, _, _ := strings.Cut(rest, "-")
		pid, err := strconv.Atoi(pidText)
		if err != nil || pid == os.Getpid() || syscall.Kill(pid, 0) != syscall.ESRCH {
			continue
		}
		if m, err := cgroup2.Load(filepath.Join(parent, e.Name())); err == nil {
			m.Delete()
		}
	}
}
