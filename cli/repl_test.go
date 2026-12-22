// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
)

// replWith runs ajar repl in dir on input and returns its exit status,
// stdout and stderr.
func replWith(t *testing.T, dir, input string) (int, string, string) {
	t.Helper()
	cmd := start(t, dir, []Option{withStdin(strings.NewReader(input))}, "repl")
	code := cmd.wait(t)
	return code, cmd.stdout.String(), cmd.stderr.String()
}

// pipedRepl is ajar repl reading a pipe the test writes to.
type pipedRepl struct {
	*started
	in         *io.PipeWriter
	interrupts chan os.Signal
	reads      chan struct{}
}

func startPiped(t *testing.T, dir string) *pipedRepl {
	t.Helper()
	r, w := io.Pipe()
	p := &pipedRepl{in: w, interrupts: make(chan os.Signal, 1), reads: make(chan struct{}, 100)}
	t.Cleanup(func() { w.Close() })
	p.started = start(t, dir, []Option{withStdin(readSignal{r, p.reads}), withInterrupts(p.interrupts)}, "repl")
	return p
}

func (p *pipedRepl) send(t *testing.T, s string) {
	t.Helper()
	if _, err := io.WriteString(p.in, s); err != nil {
		t.Fatal(err)
	}
}

// readSignal reports each Read on reads before it reads.
type readSignal struct {
	r     io.Reader
	reads chan struct{}
}

func (r readSignal) Read(b []byte) (int, error) {
	r.reads <- struct{}{}
	return r.r.Read(b)
}

func TestReplPrintsResults(t *testing.T) {
	leakcheck.Check(t)
	input := `1 + 1
"a" + "b"

({ a: 1, b: [1, "two"], c: { d: null } })
Promise.resolve(41).then((v) => v + 1)
throw new TypeError("bad input")
let x = 1
x
let x = 2
x
function twice(a) {
  return a * 2
}
twice(21)
const point = {
  lat: 1,
  lon: 2,
}
point.lat + point.lon
`
	code, out, errOut := replWith(t, t.TempDir(), input)
	want := `2
"ab"
{ a: 1, b: [1, "two"], c: { d: null } }
42
undefined
1
undefined
2
undefined
42
undefined
3
`
	if code != 0 || out != want {
		t.Fatalf("exit %d\nstdout:\n%s\nwant:\n%s\nstderr:\n%s", code, out, want, errOut)
	}
	if !strings.HasPrefix(errOut, "TypeError: bad input\n") || strings.Contains(errOut, replEntry) {
		t.Errorf("stderr %q; want the error without the REPL's own frames", errOut)
	}
}

// Error positions are those of the entry as typed, and a top-level await
// says why it fails.
func TestReplErrorPositions(t *testing.T) {
	leakcheck.Check(t)
	_, _, errOut := replWith(t, t.TempDir(), "throw new Error(\"boom\")\nconst g = await 1\n")
	for _, want := range []string{"at eval (<eval>:1:7)", "SyntaxError: unexpected number (<eval>:1:17)", "no top-level await"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr %q; want it to contain %q", errOut, want)
		}
	}
}

// A statement still open at the end of the input is dropped.
func TestReplDropsIncompleteInputAtEOF(t *testing.T) {
	leakcheck.Check(t)
	if code, out, errOut := replWith(t, t.TempDir(), "function f() {\n  return 1\n"); code != 0 || out != "" || errOut != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

// A deadline poisons the sandbox, and the REPL goes on in a new one.
func TestReplReplacesPoisonedSandbox(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{"ajar.json": `{"limits": {"deadlineMs": 50}}`})
	code, out, errOut := replWith(t, dir, "var kept = 1\nwhile (true) {}\ntypeof kept\n1 + 1\n")
	if code != 0 || out != "undefined\n\"undefined\"\n2\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if !strings.Contains(errOut, "ajar: deadline exceeded (limits.deadlineMs). Started a new sandbox, so earlier definitions are gone.") {
		t.Errorf("stderr %q does not report the replacement", errOut)
	}
}

// Timers fire while the REPL waits for input.
func TestReplFiresTimersBetweenEntries(t *testing.T) {
	leakcheck.Check(t)
	p := startPiped(t, t.TempDir())
	p.send(t, `setTimeout(() => console.log("tick"), 20); "set"`+"\n")
	waitFor(t, &p.stdout, "tick\n")
	p.send(t, "1 + 1\n")
	waitFor(t, &p.stdout, "2\n")
	p.in.Close()
	if code := p.wait(t); code != 0 || p.stdout.String() != "\"set\"\ntick\n2\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, p.stdout.String(), p.stderr.String())
	}
}

// A timer that throws is reported, and the other timers keep firing.
func TestReplKeepsRunningAfterUncaughtError(t *testing.T) {
	leakcheck.Check(t)
	p := startPiped(t, t.TempDir())
	p.send(t, `setTimeout(() => { throw new Error("late") }, 5); setTimeout(() => console.log("still ticking"), 40); 0`+"\n")
	waitFor(t, &p.stdout, "still ticking\n")
	p.in.Close()
	if code := p.wait(t); code != 0 || strings.Count(p.stderr.String(), "Error: late") != 1 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, p.stdout.String(), p.stderr.String())
	}
}

// An interrupt stops a busy evaluation, and the REPL goes on in a new
// sandbox.
func TestReplInterruptStopsEvaluation(t *testing.T) {
	leakcheck.Check(t)
	p := startPiped(t, t.TempDir())
	p.send(t, `console.log("spinning"); while (true) {}`+"\n")
	waitFor(t, &p.stdout, "spinning\n")
	p.interrupts <- os.Interrupt
	waitFor(t, &p.stderr, "ajar: interrupted. Started a new sandbox")
	p.send(t, "1 + 1\n")
	waitFor(t, &p.stdout, "2\n")
	p.in.Close()
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, p.stderr.String())
	}
}

// An interrupt at the prompt drops a half-entered statement.
func TestReplInterruptClearsInput(t *testing.T) {
	leakcheck.Check(t)
	p := startPiped(t, t.TempDir())
	<-p.reads
	p.send(t, "const a = {\n")
	<-p.reads // the REPL has taken the line and waits for more
	p.interrupts <- os.Interrupt
	waitFor(t, &p.stderr, "(To exit, press Ctrl-D)")
	p.send(t, "1 + 1\n")
	waitFor(t, &p.stdout, "2\n")
	p.in.Close()
	if code := p.wait(t); code != 0 || p.stdout.String() != "2\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, p.stdout.String(), p.stderr.String())
	}
}

// incomplete depends on Ekuma's wording for input that ends early. A pin
// bump that changes it fails here.
func TestIncompleteInput(t *testing.T) {
	for src, want := range map[string]bool{
		"1 +":               true,
		"function f() {":    true,
		"foo(":              true,
		"x = {a: 1,":        true,
		"`abc":              true,
		"/* note":           true,
		"'abc":              false,
		"1 + 1":             false,
		"}":                 false,
		"let x = 1; let x;": false,
	} {
		if got := incomplete(context.Background(), src); got != want {
			t.Errorf("incomplete(%q) = %v, want %v", src, got, want)
		}
	}
}
