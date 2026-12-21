// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// closeOnly is a journal that blocks every Write and Read until it is
// closed, and has no deadline methods.
type closeOnly struct {
	closed chan struct{}
	once   sync.Once
}

func newCloseOnly() *closeOnly { return &closeOnly{closed: make(chan struct{})} }

func (c *closeOnly) Write(p []byte) (int, error) { <-c.closed; return 0, io.ErrClosedPipe }
func (c *closeOnly) Read(p []byte) (int, error)  { <-c.closed; return 0, io.ErrClosedPipe }
func (c *closeOnly) Close() error                { c.once.Do(func() { close(c.closed) }); return nil }

func (c *closeOnly) wasClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// bare is a journal with neither deadlines nor Close. It blocks until the
// test releases it.
type bare struct{ release chan struct{} }

func (b bare) Write(p []byte) (int, error) { <-b.release; return len(p), nil }
func (b bare) Read(p []byte) (int, error)  { <-b.release; return 0, io.EOF }

// closeWithin records a sandbox with journal w that stalls on its first
// Write, and returns Close's error, failing t if Close takes longer than
// the 500ms stall bound and the 500ms wait for an unblocked Write, with
// room for a slow machine.
func closeWithin(t *testing.T, w io.Writer) error {
	t.Helper()
	sb, err := sandbox.New(sandbox.Config{
		Source:  source.FS(fstest.MapFS{"main.js": {Data: []byte(`export function f(n) { return n + 1; }`)}}),
		Journal: w,
	})
	if err != nil {
		t.Fatal(err)
	}
	mustLoad(t, sb, "main.js")
	call(t, sb, "f", 1)
	start := time.Now()
	err = sb.Close()
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("Close took %v with a stalled journal", el)
	}
	if err == nil {
		t.Error("Close = nil; want the journal reported incomplete")
	}
	return err
}

// TestJournalGivesUpOnAConnWithADeadline uses a net.Pipe nobody reads.
// Close sets a write deadline in the past, the stalled Write returns, and
// no goroutine is left, though the other end is never read or closed until
// after the leak check.
func TestJournalGivesUpOnAConnWithADeadline(t *testing.T) {
	ours, theirs := net.Pipe()
	t.Cleanup(func() { ours.Close(); theirs.Close() }) // after the leak check
	leakcheck.Check(t)
	closeWithin(t, ours)
}

// TestJournalGivesUpOnACloser uses a journal whose Write returns only once
// it is closed. Close closes it, and no goroutine is left.
func TestJournalGivesUpOnACloser(t *testing.T) {
	w := newCloseOnly()
	t.Cleanup(func() { w.Close() }) // after the leak check
	leakcheck.Check(t)
	closeWithin(t, w)
	if !w.wasClosed() {
		t.Error("the stalled journal was not closed")
	}
}

// TestJournalKeepsABareWriterItCannotUnblock uses a bare io.Writer. Close
// still returns within its bound and reports the journal incomplete; the
// writer goroutine ends only when the test releases the Write.
func TestJournalKeepsABareWriterItCannotUnblock(t *testing.T) {
	leakcheck.Check(t)
	w := bare{release: make(chan struct{})}
	t.Cleanup(func() { close(w.release) }) // before the leak check
	if err := closeWithin(t, w); err != nil && !strings.Contains(err.Error(), "journal incomplete") {
		t.Errorf("Close = %v; want the journal reported incomplete", err)
	}
}

