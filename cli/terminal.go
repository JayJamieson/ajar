// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"

	"golang.org/x/term"
)

// ttyReader reads lines from a terminal through golang.org/x/term, which
// draws the prompt and gives line editing and history. The terminal is raw
// only while a line is read. During an evaluation it is back in its normal
// mode, so Ctrl-C raises SIGINT and reaches the REPL as an interrupt.
type ttyReader struct {
	fd    int
	out   io.Writer
	keys  *ctrlCCounter
	t     atomic.Pointer[term.Terminal]
	mu    sync.Mutex
	saved *term.State // the mode to restore while a line is read
	done  bool
}

// terminalOf returns in as a file when both in and out are terminals.
func terminalOf(in io.Reader, out io.Writer) *os.File {
	f, ok := in.(*os.File)
	if !ok || !isTerminal(f) || !isTerminal(out) {
		return nil
	}
	return f
}

func isTerminal(w any) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func newTTYReader(in *os.File, out io.Writer) *ttyReader {
	r := &ttyReader{fd: int(in.Fd()), out: out, keys: &ctrlCCounter{r: in}}
	r.t.Store(r.newTerminal())
	return r
}

func (r *ttyReader) newTerminal() *term.Terminal {
	return term.NewTerminal(struct {
		io.Reader
		io.Writer
	}{r.keys, r.out}, "> ")
}

// readLine reads one line in raw mode. x/term ends ReadLine with io.EOF for
// both Ctrl-C and Ctrl-D, so the Ctrl-C bytes counted on the way in tell
// them apart.
func (r *ttyReader) readLine(prompt string) (string, error) {
	t := r.t.Load()
	t.SetPrompt(prompt)
	if w, h, err := term.GetSize(r.fd); err == nil && w > 0 {
		t.SetSize(w, h)
	}
	if err := r.raw(); err != nil {
		return "", err
	}
	l, err := t.ReadLine()
	r.restore()
	if !errors.Is(err, io.EOF) {
		return l, err
	}
	if r.keys.n > 0 {
		r.keys.n--
		io.WriteString(r.out, "^C\n")
		// A new Terminal drops the half-typed line that x/term keeps after
		// Ctrl-C, and takes over the history.
		next := r.newTerminal()
		next.History = t.History
		r.t.Store(next)
		return "", errInterrupted
	}
	io.WriteString(r.out, "\n")
	return "", io.EOF
}

func (r *ttyReader) raw() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return io.EOF
	}
	saved, err := term.MakeRaw(r.fd)
	r.saved = saved
	return err
}

func (r *ttyReader) restore() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.restoreLocked()
}

func (r *ttyReader) restoreLocked() {
	if r.saved != nil {
		term.Restore(r.fd, r.saved)
		r.saved = nil
	}
}

// close restores the terminal, even while a read is still blocked, and keeps
// any later read from making it raw again.
func (r *ttyReader) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.restoreLocked()
	r.done = true
}

// Write writes REPL and console output through the Terminal, which moves the
// prompt and the line being edited out of the way.
func (r *ttyReader) Write(p []byte) (int, error) {
	return r.t.Load().Write(p)
}

// ctrlCCounter counts the Ctrl-C bytes read from the terminal. Only the
// goroutine that reads lines uses it.
type ctrlCCounter struct {
	r io.Reader
	n int
}

func (c *ctrlCCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += bytes.Count(p[:n], []byte{3})
	return n, err
}
