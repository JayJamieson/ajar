// SPDX-License-Identifier: MIT

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// replEntry is the module ajar repl loads. It exports evaluate, which runs
// one entry and returns its result as text.
const replEntry = "ajar-repl.js"

// replPrefix starts every entry's source, on the entry's first line. It
// hands the continuation for the next entry back to the module.
const replPrefix = "__ajar_keep((__ajar_src) => eval(__ajar_src));"

// replCode runs each entry as a sloppy direct eval inside a continuation
// that the previous entry created. Every entry gets a new lexical scope
// nested in the last one, so let, const and class may be declared again,
// shadowing the old binding, while var and functions persist through the
// chain. The root comes from an indirect eval, because module code is strict
// and a strict eval would make the user's code strict too. An entry that
// does not parse never runs the prefix, so the chain stays where it was.
var replCode = `let k = (0, eval)("(__ajar_keep) => (__ajar_src) => eval(__ajar_src)")((next) => { k = next; });
const prefix = ` + strconv.Quote(replPrefix) + `;

const ident = /^[A-Za-z_$][\w$]*$/;
const inspect = (v, depth, seen) => {
  switch (typeof v) {
    case "string": return JSON.stringify(v);
    case "bigint": return v + "n";
    case "symbol": return v.toString();
    case "undefined": return "undefined";
    case "function": return "[Function: " + (v.name || "(anonymous)") + "]";
    case "number": return Object.is(v, -0) ? "-0" : String(v);
    case "boolean": return String(v);
  }
  if (v === null) return "null";
  if (seen.has(v)) return "[Circular]";
  if (v instanceof Error) return v.stack || String(v);
  if (v instanceof Date) return isNaN(v) ? "Invalid Date" : v.toISOString();
  const list = Array.isArray(v) || (ArrayBuffer.isView(v) && !(v instanceof DataView));
  if (depth > 2) return list ? "[Array]" : "[Object]";
  seen.add(v);
  try {
    const show = (x) => inspect(x, depth + 1, seen);
    const items = (xs, f = show) => {
      const out = xs.slice(0, 100).map(f);
      if (xs.length > 100) out.push("... " + (xs.length - 100) + " more items");
      return out.join(", ");
    };
    const braces = (s) => (s ? "{ " + s + " }" : "{}");
    if (Array.isArray(v)) return "[" + items(v) + "]";
    if (list) return v.constructor.name + "(" + v.length + ") [" + items(Array.from(v)) + "]";
    if (v instanceof Map) return "Map(" + v.size + ") " + braces(items([...v], ([key, x]) => show(key) + " => " + show(x)));
    if (v instanceof Set) return "Set(" + v.size + ") " + braces(items([...v]));
    const proto = Object.getPrototypeOf(v);
    const name = proto === null ? "[Object: null prototype] " : typeof proto.constructor === "function" && proto.constructor !== Object ? proto.constructor.name + " " : "";
    return name + braces(items(Object.keys(v), (key) => {
      const d = Object.getOwnPropertyDescriptor(v, key);
      return (ident.test(key) ? key : JSON.stringify(key)) + ": " + ("value" in d ? show(d.value) : "[Getter]");
    }));
  } finally {
    seen.delete(v);
  }
};

export async function evaluate(src) {
  let v = k(prefix + src);
  if (v instanceof Promise) v = await v;
  return inspect(v, 0, new Set());
}
`

// replSource adds the REPL's entry to a source.
type replSource struct{ source.Source }

func (s replSource) Open(ctx context.Context, name string) ([]byte, string, error) {
	if name != replEntry {
		return s.Source.Open(ctx, name)
	}
	return []byte(replCode), replCode, nil
}

// errInterrupted ends an evaluation the user interrupted.
var errInterrupted = errors.New("interrupted")

// repl is one ajar repl session. Its sandbox runs one entry at a time, and
// between entries a background Run fires timers and settles Go work.
type repl struct {
	*command
	sb  sandbox.Sandbox
	run *background
}

// background is a Run on its own goroutine.
type background struct {
	cancel context.CancelFunc
	done   chan error
	again  bool // an entry ran while Run was active, and may have gone idle first
}

func (c *command) repl(args []string) int {
	if len(args) != 0 {
		return c.usageError("repl takes no arguments")
	}
	in := c.opts.stdin
	if in == nil {
		in = os.Stdin
	}
	var lr lineReader
	var mu sync.Mutex
	if f := terminalOf(in, c.stdout); f != nil {
		tr := newTTYReader(f, c.stdout)
		defer tr.close()
		lr, c.stdout = tr, tr
		if isTerminal(c.stderr) {
			c.stderr = tr
		} else {
			c.stderr = &syncWriter{mu: &mu, w: c.stderr}
		}
		fmt.Fprintln(c.stdout, "ajar repl. Ctrl-C stops an evaluation or clears the line, Ctrl-D exits.")
	} else {
		lr = plainReader{bufio.NewReader(in)}
		c.stdout, c.stderr = &syncWriter{mu: &mu, w: c.stdout}, &syncWriter{mu: &mu, w: c.stderr}
	}
	r := &repl{command: c}
	if err := r.open(); err != nil {
		return c.scriptError(err)
	}
	defer func() {
		r.stopRun()
		r.sb.Close()
	}()
	reqs, lines := readLines(lr)
	defer close(reqs)
	pending, reading := "", false
	for {
		if !reading {
			prompt := "> "
			if pending != "" {
				prompt = "... "
			}
			reqs <- prompt
			reading = true
		}
		select {
		case l := <-lines:
			reading = false
			switch {
			case errors.Is(l.err, io.EOF):
				return 0
			case errors.Is(l.err, errInterrupted):
				pending = r.cleared()
				continue
			case l.err != nil:
				return c.fail(l.err)
			}
			src := pending + l.line
			switch {
			case strings.TrimSpace(src) == "":
				pending = ""
			case incomplete(c.ctx, src):
				pending = src + "\n"
			default:
				pending = ""
				if err := r.eval(src); err != nil {
					return c.fail(err)
				}
			}
		case <-c.opts.interrupts:
			pending = r.cleared()
		case err := <-r.runDone():
			if err := r.runEnded(err); err != nil {
				return c.fail(err)
			}
		case <-c.ctx.Done():
			return c.fail(context.Cause(c.ctx))
		}
	}
}

// cleared tells the user how to leave after an interrupt at the prompt, and
// returns the emptied input.
func (r *repl) cleared() string {
	fmt.Fprintln(r.stderr, "(To exit, press Ctrl-D)")
	return ""
}

// open builds the sandbox and loads the REPL's entry.
func (r *repl) open() error {
	sb, err := r.newSandbox(func(cfg *sandbox.Config) { cfg.Source = replSource{cfg.Source} })
	if err != nil {
		return err
	}
	if err := sb.Load(r.ctx, replEntry); err != nil {
		sb.Close()
		return err
	}
	r.sb = sb
	return nil
}

// replace closes a poisoned sandbox and opens a new one, telling the user
// why.
func (r *repl) replace(why string) error {
	r.stopRun()
	r.sb.Close()
	if err := r.open(); err != nil {
		return err
	}
	fmt.Fprintf(r.stderr, "ajar: %s. Started a new sandbox, so earlier definitions are gone.\n", why)
	return nil
}

// eval runs one entry and prints its result or error. An interrupt stops it.
// It returns an error only when the sandbox cannot be replaced.
func (r *repl) eval(src string) error {
	arg, err := json.Marshal(src)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(r.ctx)
	defer cancel(nil)
	var out json.RawMessage
	done := make(chan struct{})
	sb := r.sb
	go func() {
		defer close(done)
		out, err = sb.Call(ctx, "evaluate", arg)
	}()
	select {
	case <-done:
	case <-r.opts.interrupts:
		cancel(errInterrupted)
		r.stopRun()
		<-done
	}
	switch {
	case err == nil:
		var text string
		json.Unmarshal(out, &text)
		fmt.Fprintln(r.stdout, text)
	case sb.Poisoned():
		return r.replace(stopReason(err))
	default:
		r.printError(src, err)
	}
	r.startRun()
	return nil
}

// stopReason says why a sandbox was poisoned.
func stopReason(err error) string {
	switch {
	case errors.Is(err, errInterrupted):
		return "interrupted"
	case errors.Is(err, sandbox.ErrDeadline):
		return "deadline exceeded (limits.deadlineMs)"
	}
	return err.Error()
}

// printError prints an evaluation's error. A script error's stack stops
// above the REPL's own frames: its entry and the continuation that called
// eval. Columns on an entry's first line leave out replPrefix.
func (r *repl) printError(src string, err error) {
	se, ok := errors.AsType[*sandbox.ScriptError](err)
	if !ok {
		fmt.Fprintln(r.stderr, "ajar:", err)
		return
	}
	lines := strings.Split(se.Error(), "\n")
	for i, l := range lines {
		if strings.Contains(l, "("+replEntry+":") {
			if i > 1 && strings.HasPrefix(strings.TrimSpace(lines[i-1]), "at <eval>:") {
				i--
			}
			lines = lines[:i]
			break
		}
	}
	text := firstLineColumn.ReplaceAllStringFunc(strings.Join(lines, "\n"), func(m string) string {
		col, _ := strconv.Atoi(m[len("<eval>:1:"):])
		return "<eval>:1:" + strconv.Itoa(max(col-len(replPrefix), 1))
	})
	fmt.Fprintln(r.stderr, text)
	if se.Name == "SyntaxError" && awaitWord.MatchString(src) {
		fmt.Fprintln(r.stderr, "(ajar repl has no top-level await. Use .then(), or await inside an async function.)")
	}
}

var (
	firstLineColumn = regexp.MustCompile(`<eval>:1:\d+`)
	awaitWord       = regexp.MustCompile(`\bawait\b`)
)

// startRun starts a background Run, or marks the active one to start again
// when it ends.
func (r *repl) startRun() {
	if r.run != nil {
		r.run.again = true
		return
	}
	if r.sb.Poisoned() {
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	b := &background{cancel: cancel, done: make(chan error, 1)}
	sb := r.sb
	go func() { b.done <- sb.Run(ctx) }()
	r.run = b
}

// stopRun ends the background Run and waits for it. Its error does not
// matter: an uncaught error was logged, and the caller checks for poison.
func (r *repl) stopRun() {
	if r.run == nil {
		return
	}
	r.run.cancel()
	<-r.run.done
	r.run = nil
}

// runDone returns the channel the background Run's error arrives on, or nil
// when none is active.
func (r *repl) runDone() <-chan error {
	if r.run == nil {
		return nil
	}
	return r.run.done
}

// runEnded handles the end of the background Run. The sandbox has already
// logged an uncaught error, and Run starts again so that other timers keep
// firing.
func (r *repl) runEnded(err error) error {
	r.run.cancel()
	again := r.run.again
	r.run = nil
	_, uncaught := errors.AsType[*sandbox.ScriptError](err)
	switch {
	case r.sb.Poisoned():
		return r.replace(stopReason(err))
	case uncaught || err == nil && again:
		r.startRun()
	case err != nil:
		fmt.Fprintln(r.stderr, "ajar:", err)
	}
	return nil
}

// incomplete reports whether src stops part way through a statement, so the
// REPL should read another line. It relies on Ekuma's wording of the syntax
// errors for input that ends early.
func incomplete(ctx context.Context, src string) bool {
	_, err := ekuma.ParseUnboundScript(ctx, "repl", src)
	se, ok := errors.AsType[*ekuma.SyntaxError](err)
	return ok && (se.Message == "unexpected end of input" ||
		strings.HasPrefix(se.Message, "unterminated template") ||
		strings.HasPrefix(se.Message, "unterminated comment"))
}

// lineReader reads the REPL's input one line at a time, without the line
// ending. It returns errInterrupted when the user interrupts at the prompt,
// and io.EOF at the end of the input.
type lineReader interface {
	readLine(prompt string) (string, error)
}

// line is one line of input, or the error that ended it.
type line struct {
	line string
	err  error
}

// readLines reads a line from lr each time the REPL sends a prompt on reqs,
// on a goroutine of its own, so that the REPL can wait for input, interrupts
// and the background Run at once. Closing reqs ends the goroutine once its
// read returns. A read from os.Stdin may never return, and then the
// goroutine lives until the process exits. That is the one goroutine the
// command leaves behind.
func readLines(lr lineReader) (chan<- string, <-chan line) {
	reqs := make(chan string)
	lines := make(chan line, 1)
	go func() {
		for prompt := range reqs {
			l, err := lr.readLine(prompt)
			lines <- line{l, err}
		}
	}()
	return reqs, lines
}

// plainReader reads lines from input that is not a terminal. It shows no
// prompt, so the output holds only results and console output.
type plainReader struct{ r *bufio.Reader }

func (p plainReader) readLine(string) (string, error) {
	l, err := p.r.ReadString('\n')
	if err != nil && l == "" {
		return "", err
	}
	return strings.TrimSuffix(strings.TrimSuffix(l, "\n"), "\r"), nil
}

// syncWriter serializes writes from the REPL and from the sandbox's console,
// which runs on the sandbox's goroutine.
type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}
