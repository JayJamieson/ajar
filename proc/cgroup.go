// SPDX-License-Identifier: MIT

package proc

import (
	"errors"
	"fmt"
	"math"
)

// Cgroup puts a child in a cgroup v2 of its own, made under Parent, with
// these limits. A zero limit means none.
//
// proc starts the child inside the cgroup through clone3's
// CLONE_INTO_CGROUP, so the limits hold from the child's first instruction.
// Once the child is reaped, proc reads the cgroup's event counters to tell
// why it died, kills whatever the child left in the cgroup, waits for each
// of those processes to exit, and removes the cgroup, all before Close
// returns. After Close, nothing the child started is running, though a
// zombie may remain until its new parent reaps it. proc also removes empty
// cgroups that a program which has since died left under Parent.
//
// Parent must be on the cgroup v2 hierarchy, writable by this program and
// empty of processes, because cgroup v2 gives a cgroup's children
// controllers only while the cgroup itself holds none. Under systemd, run
// the program in a unit with Delegate=yes, move the program into a leaf
// cgroup of its own, such as <unit>/main, and use <unit>/sandboxes as
// Parent. As root, making a child cgroup also enables the memory, cpu and
// pids controllers in every ancestor of Parent up to /sys/fs/cgroup,
// including cgroups that systemd manages.
type Cgroup struct {
	// Parent is the cgroup v2 path the child's cgroup is made under, as
	// the third field of /proc/self/cgroup gives it, such as
	// "/system.slice/app.service/sandboxes". proc makes it if it is
	// missing.
	Parent string
	// Memory is memory.max in bytes. The kernel counts the pages the child
	// writes, page cache included, not the address space it maps. A large
	// allocation that is never written may still count, because the Go
	// runtime zeroes it when it reuses freed heap pages. A child that goes over it is killed,
	// with every process it started, and fails with ErrMemoryLimit.
	// memory.swap.max is 0, so the child cannot swap instead.
	Memory int64
	// CPUs is cpu.max as a number of CPUs: 0.5 is half of one CPU's time.
	// The child's Go runtime sizes GOMAXPROCS from it, but never below 2.
	CPUs float64
	// Pids is pids.max, the processes and threads the child may have. A
	// Go program needs about 10 to start. A child that cannot start a
	// thread under it dies and fails with ErrPidsLimit.
	Pids int64
}

func (cg *Cgroup) check() error {
	switch {
	case cg.Parent == "":
		return errors.New("proc: Cgroup.Parent is empty")
	case cg.Memory < 0:
		return fmt.Errorf("proc: Cgroup.Memory is negative (%d)", cg.Memory)
	case cg.CPUs < 0 || math.IsNaN(cg.CPUs) || math.IsInf(cg.CPUs, 0):
		return fmt.Errorf("proc: Cgroup.CPUs is %v", cg.CPUs)
	case cg.Pids < 0:
		return fmt.Errorf("proc: Cgroup.Pids is negative (%d)", cg.Pids)
	}
	return nil
}

// groupEnd is what a child's cgroup recorded about its death.
type groupEnd struct {
	oomKill bool // the kernel killed it for memory.max
	pidsMax bool // a fork or thread hit pids.max
}
