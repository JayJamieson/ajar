// SPDX-License-Identifier: MIT

// Command gcspanqueue reproduces a Go runtime crash for an upstream report,
// with plain Go allocation and no Ekuma. Each child caps its private
// writable memory with RLIMIT_DATA at its start-up VmData plus a limit, as
// proc does, and allocates pointer-rich data until it runs out. Most die
// with "fatal error: runtime: out of memory" or "cannot allocate memory".
// Under Go 1.27's default green tea GC some die with SIGSEGV at address 0
// in runtime.(*spanQueue).tryDrain instead: newSpanSPMC
// (runtime/mgcmark_greenteagc.go) does not check sysAlloc for nil, and
// tryDrain writes through the nil ring. Run it with
//
//	go run ./spike/gcspanqueue -runs 300 -limit 64
//
// and compare a build with GOEXPERIMENT=nogreenteagc.
package main

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "child" {
		mib, err := strconv.ParseInt(os.Args[2], 10, 64)
		if err != nil {
			panic(err)
		}
		child(mib << 20)
	}
	runs := flag.Int("runs", 300, "children to run")
	limit := flag.Int("limit", 64, "MiB each child may map beyond its start-up VmData")
	flag.Parse()
	counts := map[string]int{}
	var sample []byte
	for range *runs {
		var stderr bytes.Buffer
		cmd := exec.Command(os.Args[0], "child", strconv.Itoa(*limit))
		cmd.Stderr = &stderr
		cmd.Run()
		how := death(stderr.String())
		if strings.HasPrefix(how, "SIGSEGV") && sample == nil {
			sample = bytes.Clone(stderr.Bytes())
		}
		counts[how]++
	}
	hows := make([]string, 0, len(counts))
	for how := range counts {
		hows = append(hows, how)
	}
	sort.Strings(hows)
	for _, how := range hows {
		fmt.Printf("%4d  %s\n", counts[how], how)
	}
	if sample != nil {
		fmt.Printf("\nthe first SIGSEGV's output:\n%s", sample)
	}
}

// child sets the limit and allocates until it dies.
func child(limit int64) {
	base := vmData()
	lim := uint64(base + limit)
	if err := syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: lim, Max: lim}); err != nil {
		panic(err)
	}
	debug.SetMemoryLimit(limit)
	type node struct {
		next *node
		vals []*int
	}
	var head *node
	for {
		n := &node{next: head, vals: make([]*int, 1024)}
		for i := range n.vals {
			n.vals[i] = new(int)
		}
		head = n
	}
}

// death names how a child died: its first line of standard error, and for a
// signal, the function that took it.
func death(stderr string) string {
	lines := strings.Split(stderr, "\n")
	if !strings.HasPrefix(lines[0], "SIGSEGV") {
		return lines[0]
	}
	for _, l := range lines[1:] {
		if l == "" || strings.HasPrefix(l, "PC=") || strings.HasPrefix(l, "goroutine ") || strings.HasPrefix(l, "\t") || strings.HasPrefix(l, "signal ") {
			continue
		}
		if i := strings.LastIndexByte(l, '('); i > 0 {
			l = l[:i]
		}
		return lines[0] + " in " + l
	}
	return lines[0]
}

// vmData returns VmData from /proc/self/status, in bytes.
func vmData() int64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		panic(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "VmData:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")), 10, 64)
			if err != nil {
				panic(err)
			}
			return kb << 10
		}
	}
	panic("no VmData in /proc/self/status")
}
