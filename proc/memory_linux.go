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
// RLIMIT_DATA leaves out address space the Go runtime has reserved but not
// used (VmSize is about 1.2 GiB at start-up, VmData about 72 MiB). When the
// heap cannot grow, the runtime throws a fatal error, which cannot be
// recovered, and the process exits. The hard limit is set too, so nothing
// in the child can raise it again. In a race build the race detector's
// shadow memory counts as well, so a script gets about a third of the heap.
//
// The GC's soft limit is set to the same number, so the collector works to
// stay under the hard limit and only live data, not garbage, reaches it. It
// is not a stop: alone it let a runaway script grow past 1 GiB.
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
