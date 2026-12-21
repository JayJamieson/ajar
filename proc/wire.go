// SPDX-License-Identifier: MIT

package proc

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
)

// The wire protocol. The parent writes frames to the child's fd 3 and reads
// the child's frames from its fd 4, so stdout and stderr stay free for the
// program's own output. A frame is two 4-byte big-endian lengths, then that
// many bytes of JSON and that many bytes of payload. The payload is the
// consumer's or the script's own bytes, passed through unchanged: the init
// frame's Params, a call's arguments one after another, a done frame's
// result, or a log frame's record. The reader checks the lengths before it
// allocates, and allocates a frame once, so a child cannot make the parent
// allocate more than maxFrame for one frame: a longer frame is a protocol
// error, and the parent kills the child.
//
//	parent -> child                          child -> parent
//	{"op":"init","name":…,                   {"op":"hello"}                 Main has started
//	 "memoryLimit":268435456,"grace":…}      {"op":"ready","deadline":5000000000}
//	 + Params                                {"op":"ready","err":{…}}       then exits 1
//	{"op":"load","id":1,"entry":"main.js",   {"op":"start","id":1}          when it has a deadline
//	 "within":1500000000}                    {"op":"done","id":1}
//	{"op":"call","id":2,"fn":"tick",         {"op":"done","id":2} + {"n":1}
//	 "args":[8]} + {"dt":16}                 {"op":"done","id":2,"err":{…}}
//	{"op":"run","id":3}                      {"op":"log"} + {"time":…,"level":"INFO",
//	{"op":"cancel","id":2,"cause":"…"}        "msg":"hi","sandbox":"acme"}
//	end of file: Close
//
// The child serves load and call frames one at a time in the order they
// arrive, and each run on its own goroutine, so a call sent while a run is
// active is served between the run's events, as in-process. A cancel frame,
// or the end of within, ends that request's context; a request still queued
// is answered at once without running.
const maxFrame = 64 << 20

// Frame operations.
const (
	opInit   = "init"
	opLoad   = "load"
	opCall   = "call"
	opRun    = "run"
	opCancel = "cancel"

	opHello = "hello"
	opReady = "ready"
	opStart = "start"
	opDone  = "done"
	opLog   = "log"
)

// toChild is a frame from the parent.
type toChild struct {
	Op string `json:"op"`
	ID uint64 `json:"id,omitempty"`

	// init; the payload is Options.Params
	Name        string        `json:"name,omitempty"`
	MemoryLimit int64         `json:"memoryLimit,omitempty"`
	Grace       time.Duration `json:"grace,omitempty"`
	LogLevel    slog.Level    `json:"logLevel,omitempty"`

	// load, call; a call's payload is its arguments' JSON text, verbatim,
	// so that text which is not JSON fails in the child as it does
	// in-process
	Entry string `json:"entry,omitempty"`
	Fn    string `json:"fn,omitempty"`
	Args  []int  `json:"args,omitempty"` // the length of each argument in the payload

	// cancel: the text of the caller's cause
	Cause string `json:"cause,omitempty"`

	// load, call, run: the time left before the caller's context deadline,
	// when it has one. The child ends the request then with its own timer, so
	// a deadline costs no round trip.
	Within time.Duration `json:"within,omitempty"`
}

// fromChild is a frame from the child. A done frame's payload is its
// result, and a log frame's is one slog.JSONHandler record.
type fromChild struct {
	Op       string        `json:"op"`
	ID       uint64        `json:"id,omitempty"`
	Err      *wireError    `json:"err,omitempty"`
	Deadline time.Duration `json:"deadline,omitempty"` // ready: the child's Limits.Deadline
}

// Error kinds on the wire.
const (
	kindScript   = "script"
	kindStalled  = "stalled"
	kindClosed   = "closed"
	kindDeadline = "deadline"
	kindContext  = "context"
	kindPoisoned = "poisoned"
	kindLimit    = "limit"
	kindOther    = "other"
)

// wireError is a sandbox error in transit. encodeError and decodeError are
// the only code that classifies sandbox errors.
//
//	kind      in the child                          rebuilt in the parent
//	script    *sandbox.ScriptError, maybe wrapped   the same
//	stalled   sandbox.ErrStalled                    sandbox.ErrStalled
//	closed    sandbox.ErrClosed                     sandbox.ErrClosed
//	deadline  sandbox.ErrDeadline                   sandbox.ErrDeadline
//	context   request ID's context, ended by the    context.Cause of that request's own ctx
//	          parent (*parentContext)
//	poisoned  matches sandbox.ErrPoisoned           poisoned{decode(Cause)}; a context cause that is
//	                                                context.DeadlineExceeded becomes ErrDeadline, as
//	                                                sandbox does
//	limit     *limits.Error                         the same
//	other     anything else                         an error with the same text, matching
//	                                                fs.ErrNotExist when the child's did
//
// A rebuilt error whose text differs from the child's, because the child's
// was wrapped, keeps the child's text and unwraps to the rebuilt one. Texts
// longer than maxText, and a script error's message and stack, arrive cut.
type wireError struct {
	Kind     string               `json:"kind"`
	Text     string               `json:"text,omitempty"`
	ID       uint64               `json:"id,omitempty"` // context: the request whose context ended
	Script   *sandbox.ScriptError `json:"script,omitempty"`
	Limit    *limits.Error        `json:"limit,omitempty"`
	Cause    *wireError           `json:"cause,omitempty"`
	NotExist bool                 `json:"notExist,omitempty"`
}

// maxText is how much of a log message or attribute, or of an error's text,
// message or stack, crosses from the child. A script decides how long they
// are, and each costs the parent several copies of itself as it is decoded
// and handled.
const maxText = 64 << 10

// cut returns s, cut to maxText bytes at a UTF-8 boundary with a note of how
// much was cut. Text that is not UTF-8, as a Go error's may be, is cut at
// most utf8.UTFMax bytes short.
func cut(s string) string {
	if len(s) <= maxText {
		return s
	}
	i := maxText
	for i > maxText-utf8.UTFMax && !utf8.RuneStart(s[i]) {
		i--
	}
	return fmt.Sprintf("%s… [%d bytes cut]", s[:i], len(s)-i)
}

// parentContext is the cause the child gives a request's context when the
// parent's context for it ended: by the Within timer or a cancel frame. Only
// the parent holds the real cause, so encodeError sends the request's id;
// the child has only its text.
type parentContext struct {
	id   uint64
	text string // the caller's cause, as the parent named it, for the child's own records
}

func (e *parentContext) Error() string {
	if e.text != "" {
		return e.text
	}
	return "proc: the caller's context ended"
}

// encodeError classifies an error from the child's sandbox. Its texts are
// cut to maxText, and a *sandbox.ScriptError's text is not sent apart from
// its fields, so an exception of any size keeps its type.
func encodeError(err error) *wireError {
	if err == nil {
		return nil
	}
	w := &wireError{Text: cut(err.Error())}
	pc, isContext := errors.AsType[*parentContext](err)
	switch {
	case errors.Is(err, sandbox.ErrPoisoned):
		w.Kind = kindPoisoned
		// The sandbox returns its poisoned error unwrapped, and it unwraps
		// to its cause.
		w.Cause = encodeError(errors.Unwrap(err))
	case isContext:
		w.Kind, w.ID = kindContext, pc.id
	case errors.Is(err, sandbox.ErrStalled):
		w.Kind = kindStalled
	case errors.Is(err, sandbox.ErrClosed):
		w.Kind = kindClosed
	case errors.Is(err, sandbox.ErrDeadline):
		w.Kind = kindDeadline
	default:
		if se, ok := errors.AsType[*sandbox.ScriptError](err); ok {
			w.Kind, w.Script = kindScript, &sandbox.ScriptError{Name: se.Name, Message: cut(se.Message), Stack: cut(se.Stack)}
			if err == error(se) {
				w.Text = ""
			}
		} else if le, ok := errors.AsType[*limits.Error](err); ok {
			w.Kind, w.Limit = kindLimit, le
		} else {
			w.Kind, w.NotExist = kindOther, errors.Is(err, fs.ErrNotExist)
		}
	}
	return w
}

// decodeError rebuilds an error in the parent. callerCause returns the cause
// of the context of the request with the given id, which stands in for the
// child's *parentContext.
func decodeError(w *wireError, callerCause func(id uint64) error) error {
	if w == nil {
		return nil
	}
	var base error
	switch w.Kind {
	case kindContext:
		return callerCause(w.ID)
	case kindPoisoned:
		cause := decodeError(w.Cause, callerCause)
		if cause == nil {
			cause = errors.New(w.Text)
		}
		if w.Cause != nil && w.Cause.Kind == kindContext && errors.Is(cause, context.DeadlineExceeded) {
			cause = sandbox.ErrDeadline
		}
		return &poisoned{cause: cause}
	case kindScript:
		if w.Script == nil {
			return errors.New(w.Text)
		}
		base = w.Script
	case kindLimit:
		if w.Limit == nil {
			return errors.New(w.Text)
		}
		base = w.Limit
	case kindStalled:
		base = sandbox.ErrStalled
	case kindClosed:
		base = sandbox.ErrClosed
	case kindDeadline:
		base = sandbox.ErrDeadline
	default:
		if !w.NotExist {
			return errors.New(w.Text)
		}
		base = fs.ErrNotExist
	}
	if w.Text != "" && base.Error() != w.Text {
		return &textError{text: w.Text, err: base}
	}
	return base
}

// poisoned is the parent's copy of sandbox's poisoned error: the same text,
// matching sandbox.ErrPoisoned and unwrapping to its cause.
type poisoned struct{ cause error }

func (e *poisoned) Error() string        { return "sandbox: poisoned: " + e.cause.Error() }
func (e *poisoned) Is(target error) bool { return target == sandbox.ErrPoisoned }
func (e *poisoned) Unwrap() error        { return e.cause }

// textError keeps the child's text for an error that the child had wrapped.
type textError struct {
	text string
	err  error
}

func (e *textError) Error() string { return e.text }
func (e *textError) Unwrap() error { return e.err }

// frame is one frame's bytes, written in order: its lengths and JSON, then
// the pieces of its payload, which are not copied.
type frame [][]byte

// marshalFrame returns v and its payload as a frame, or an error if the
// frame is over maxFrame.
func marshalFrame(v any, payload ...[]byte) (frame, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	size := 0
	for _, p := range payload {
		size += len(p)
	}
	if len(b)+size > maxFrame {
		return nil, &frameSizeError{size: len(b) + size}
	}
	head := make([]byte, 8, 8+len(b))
	binary.BigEndian.PutUint32(head, uint32(len(b)))
	binary.BigEndian.PutUint32(head[4:], uint32(size))
	return append(frame{append(head, b...)}, payload...), nil
}

// writeTo writes the frame. A frame must not be written from two goroutines
// at once.
func (f frame) writeTo(w io.Writer) error {
	for _, b := range f {
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	return nil
}

// readFrame reads one frame into v and returns its payload, or nil if it has
// none. It refuses a frame over maxFrame before it allocates any of it, and
// allocates the payload once.
func readFrame(r io.Reader, v any) ([]byte, error) {
	m, err := readHead(r, v)
	if err != nil {
		return nil, err
	}
	return readPayload(r, m)
}

// readHead reads a frame's lengths and JSON into v, and returns the length
// of the payload that follows.
func readHead(r io.Reader, v any) (int, error) {
	var h [8]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, err
	}
	n, m := uint64(binary.BigEndian.Uint32(h[:4])), uint64(binary.BigEndian.Uint32(h[4:]))
	if n > maxFrame {
		return 0, fmt.Errorf("%w: %d bytes is over the limit of %d", errBadFrame, n, maxFrame)
	}
	if n+m > maxFrame {
		return 0, fmt.Errorf("%w: %d bytes is over the limit of %d", errBadFrame, n+m, maxFrame)
	}
	b := make([]byte, n)
	if err := readFull(r, b); err != nil {
		return 0, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return 0, fmt.Errorf("%w: %v", errBadFrame, err)
	}
	return int(m), nil
}

// readPayload reads the m bytes of payload that follow a frame's JSON.
func readPayload(r io.Reader, m int) ([]byte, error) {
	if m == 0 {
		return nil, nil
	}
	b := make([]byte, m)
	if err := readFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}

// readFull reads the rest of a frame, whose end is never a clean end of
// file.
func readFull(r io.Reader, b []byte) error {
	_, err := io.ReadFull(r, b)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// errBadFrame matches the errors of a frame that breaks the protocol: one
// over maxFrame, or one that is not a JSON frame.
var errBadFrame = errors.New("proc: bad frame")

// frameSizeError reports a frame too big to send.
type frameSizeError struct{ size int }

func (e *frameSizeError) Error() string {
	return fmt.Sprintf("proc: %d bytes is over the frame limit of %d", e.size, maxFrame)
}
