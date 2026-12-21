// SPDX-License-Identifier: MIT

// Package leakcheck fails a test that leaves goroutines running.
package leakcheck

import (
	"bytes"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Check records the running goroutines and registers a cleanup that fails t if
// goroutines started since are still running once the test's other cleanups
// have run. Call it first in a test, before registering cleanups that close
// what the test opened. Tests that use it must not run in parallel.
func Check(t testing.TB) {
	t.Helper()
	before := snapshot()
	t.Cleanup(func() {
		deadline := time.Now().Add(patience)
		for {
			leaked := leakedSince(before)
			if len(leaked) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("leakcheck: %d goroutine(s) leaked:\n\n%s", len(leaked), strings.Join(leaked, "\n\n"))
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// patience is how long Check waits for goroutines to exit.
var patience = 5 * time.Second

func leakedSince(before map[string]bool) []string {
	var leaked []string
	for id, stack := range goroutines() {
		if !before[id] {
			leaked = append(leaked, stack)
		}
	}
	return leaked
}

func snapshot() map[string]bool {
	ids := map[string]bool{}
	for id := range goroutines() {
		ids[id] = true
	}
	return ids
}

// goroutines returns the stacks of all goroutines but the caller's, by id.
func goroutines() map[string]string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	out := map[string]string{}
	for i, g := range bytes.Split(buf, []byte("\n\n")) {
		if i == 0 {
			continue // the calling goroutine is always first
		}
		header, _, _ := bytes.Cut(g, []byte("\n"))
		fields := strings.Fields(string(header)) // "goroutine 7 [chan receive]:"
		if len(fields) < 2 || fields[0] != "goroutine" {
			continue
		}
		out[fields[1]] = string(g)
	}
	return out
}
