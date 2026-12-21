// SPDX-License-Identifier: MIT

package proc

import (
	"strings"
	"testing"
)

// TestOutOfMemoryLines pins the classifier to the fatal lines measured under
// RLIMIT_DATA, in normal and race builds, and to lines that are not memory.
func TestOutOfMemoryLines(t *testing.T) {
	for line, want := range map[string]bool{
		"fatal error: runtime: out of memory":                           true,
		"fatal error: out of memory":                                    true,
		"fatal error: runtime: cannot allocate memory":                  true,
		"fatal error: out of memory allocating heap arena metadata":     true,
		"fatal error: too many address space collisions for -race mode": true,
		"==1972569==ERROR: ThreadSanitizer failed to allocate 0x3ff000 (4190208) bytes at address 21800bea9000 (errno: 12)":              true,
		"runtime/cgo: pthread_create failed: Resource temporarily unavailable":                                                           true,
		"runtime/cgo: out of memory in thread_start":                                                                                     true,
		"fatal error: ==2159020==ERROR: ThreadSanitizer failed to allocate 0x7a0000 (7995392) bytes at address 218001211000 (errno: 12)": true,
		"fatal error: ==1==ERROR: ThreadSanitizer: SEGV on unknown address":                                                              false,
		"fatal error: concurrent map writes":                                                                                             false,
		"fatal error: all goroutines are asleep - deadlock!":                                                                             false,
		"panic: out of memory":                                 false,
		"==1==ERROR: ThreadSanitizer: SEGV on unknown address": false,
		"runtime/cgo: bad stack bounds: lo=0x1 hi=0x2":         false,
		`time=2026-12-21T19:44:15.807+13:00 level=INFO msg="ERROR: ThreadSanitizer failed to allocate 0x1000 bytes (errno: 12)"`: false,
		"\tfatal error: runtime: out of memory":                            false,
		"SIGSEGV: segmentation violation in runtime.(*spanQueue).tryDrain": true,
		// What the runtime throws instead once CL 867802 (go.dev/issue/82667) is in.
		"fatal error: out of memory allocating GC span queue": true,
		"SIGSEGV: segmentation violation in main.main":        false,
		"SIGSEGV: segmentation violation":                     false,
	} {
		if got := outOfMemory(line); got != want {
			t.Errorf("outOfMemory(%q) = %v, want %v", line, got, want)
		}
	}
}

// TestStderrTapNamesTheFunctionThatTookASignal feeds the tap the start of a
// memory death that Go 1.27's GC reports as a SIGSEGV (captured from a child
// at a 64 MiB limit), and a SIGSEGV elsewhere.
func TestStderrTapNamesTheFunctionThatTookASignal(t *testing.T) {
	for in, want := range map[string]string{
		"SIGSEGV: segmentation violation\nPC=0x43559c m=8 sigcode=1 addr=0x0\n\n" +
			"goroutine 0 gp=0x1d684a46da40 m=8 mp=0x1d684a3ec808 [idle]:\n" +
			"runtime.(*spanQueue).tryDrain(0x755f00000400?, 0x1d684a16def8?, 0x435ea6?)\n" +
			"\t/go/src/runtime/mgcmark_greenteagc.go:520 +0x5c\n" +
			"runtime.(*spanQueue).drain(0x1d6849fbd278, 0x7)\n": "SIGSEGV: segmentation violation in runtime.(*spanQueue).tryDrain",
		"SIGSEGV: segmentation violation\nPC=0x1 m=0 sigcode=1 addr=0x0\n\n" +
			"goroutine 1 gp=0x1 m=0 mp=0x1 [running]:\nmain.crash(...)\n": "SIGSEGV: segmentation violation in main.crash",
	} {
		tap := newStderrTap(nil)
		for i := 0; i < len(in); i += 7 {
			tap.Write([]byte(in[i:min(i+7, len(in))]))
		}
		if got := tap.fatalLine(); got != want {
			t.Errorf("fatal line = %q, want %q", got, want)
		}
	}
	if !outOfMemory("SIGSEGV: segmentation violation in runtime.(*spanQueue).tryDrain") {
		t.Error("the GC's nil span queue is not a memory death")
	}
}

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
	unterminated.Write([]byte("==7==ERROR: ThreadSanitizer failed to allocate 0x10 (16) bytes (errno: 12)"))
	if !outOfMemory(unterminated.fatalLine()) {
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
