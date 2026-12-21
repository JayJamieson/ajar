// SPDX-License-Identifier: MIT

//go:build linux

package proc

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
)

const memoryLimitSupported = true

// applyMemoryLimit caps the child's private writable mappings, where the Go
// heap, goroutine stacks and the VM live, at what is mapped now plus limit.
// Unlike RLIMIT_AS, RLIMIT_DATA leaves out the address space the Go runtime
// reserves but does not use. When the heap cannot grow, the runtime throws an
// unrecoverable fatal error and the process exits. The hard limit is set
// too, so nothing in the child can raise it. Under -race the detector's
// shadow memory counts as well, so a script gets about a third of the heap.
//
// The GC's soft limit is set to the same number, so garbage does not reach
// the hard limit. The soft limit alone does not stop a runaway script.
func applyMemoryLimit(limit int64) error {
	if limit <= 0 {
		return nil
	}
	base, err := vmData()
	if err != nil {
		return err
	}
	lim := uint64(base + limit)
	if err := syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: lim, Max: lim}); err != nil {
		return fmt.Errorf("proc: setting RLIMIT_DATA: %w", err)
	}
	debug.SetMemoryLimit(limit)
	return nil
}

// vmData returns the process's VmData from /proc/self/status, in bytes.
func vmData() (int64, error) {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "VmData:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			return kb << 10, err
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("proc: no VmData in /proc/self/status")
}
