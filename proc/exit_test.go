// SPDX-License-Identifier: MIT

package proc

import (
	"strings"
	"testing"
)

// TestStderrTapKeepsTheFirstFatalLine feeds the tap a fatal error split
// across writes, after other output, and checks it forwards every byte.
func TestStderrTapKeepsTheFirstFatalLine(t *testing.T) {
	var out strings.Builder
	tap := newStderrTap(&out)
	in := "starting\nfatal err" + "or: runtime: out of memory\n\nruntime stack:\nfatal error: later\n"
	for _, chunk := range []string{in[:5], in[5:20], in[20:40], in[40:]} {
		tap.Write([]byte(chunk))
	}
	if got := tap.fatalLine(); got != "fatal error: runtime: out of memory" {
		t.Errorf("fatal line = %q", got)
	}
	if out.String() != in {
		t.Errorf("forwarded %q, want %q", out.String(), in)
	}
	unterminated := newStderrTap(nil)
	const tsan = "==7==ERROR: ThreadSanitizer failed to allocate 0x10 (16) bytes (errno: 12)"
	unterminated.Write([]byte(tsan))
	if unterminated.fatalLine() != tsan {
		t.Errorf("a fatal line cut off by the child's death was missed: %q", unterminated.fatalLine())
	}
	late := newStderrTap(nil)
	for range 2048 {
		late.Write([]byte(strings.Repeat("WARNING: DATA RACE ", 50) + "\n"))
	}
	late.Write([]byte("fatal error: runtime: out of memory\n"))
	if got := late.fatalLine(); got != "fatal error: runtime: out of memory" {
		t.Errorf("a fatal line after 2 MiB of other output: got %q", got)
	}
	long := newStderrTap(nil)
	long.Write([]byte(strings.Repeat("x", 5000) + "fatal error: runtime: out of memory\n"))
	if got := long.fatalLine(); got != "" {
		t.Errorf("a fatal line that does not start its line was taken: %q", got)
	}
}
