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

	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
)

// The wire protocol. The parent writes frames to the child's fd 3 and reads
// the child's frames from its fd 4, so stdout and stderr stay free for the
// program's own output. A frame is a 4-byte big-endian length and that many
// bytes of JSON. The reader checks the length before it allocates, so a
// child cannot make the parent allocate more than maxFrame for one frame: a
// longer frame is a protocol error, and the parent kills the child.
//
//	parent -> child                          child -> parent
//	{"op":"init","params":…,"name":…,        {"op":"hello"}                 Main has started
//	 "memoryLimit":268435456,"grace":…}      {"op":"ready","deadline":5000000000}
//	                                         {"op":"ready","err":{…}}       then exits 1
//	{"op":"load","id":1,"entry":"main.js",   {"op":"start","id":1}          when it has a deadline
//	 "within":1500000000}                    {"op":"done","id":1}
//	{"op":"call","id":2,"fn":"tick",         {"op":"done","id":2,"result":{"n":1}}
//	 "args":["{\"dt\":16}"]}                 {"op":"done","id":2,"err":{…}}
//	{"op":"run","id":3}                      {"op":"log","record":{"time":…,"level":"INFO",
//	{"op":"cancel","id":2}                    "msg":"hi","sandbox":"acme"}}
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

	// init
	Params      json.RawMessage `json:"params,omitempty"`
	Name        string          `json:"name,omitempty"`
	MemoryLimit int64           `json:"memoryLimit,omitempty"`
	Grace       time.Duration   `json:"grace,omitempty"`
	LogLevel    slog.Level      `json:"logLevel,omitempty"`

	// load, call
	Entry string   `json:"entry,omitempty"`
	Fn    string   `json:"fn,omitempty"`
	Args  []string `json:"args,omitempty"` // each argument's JSON text, verbatim, so that text which is not JSON fails in the child as it does in-process

	// load, call, run: the time left before the caller's context deadline,
	// when it has one. The child ends the request then with its own timer, so
	// a deadline costs no round trip.
	Within time.Duration `json:"within,omitempty"`
}

// fromChild is a frame from the child.
type fromChild struct {
	Op       string          `json:"op"`
	ID       uint64          `json:"id,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Err      *wireError      `json:"err,omitempty"`
	Deadline time.Duration   `json:"deadline,omitempty"` // ready: the child's Limits.Deadline
	Record   json.RawMessage `json:"record,omitempty"`   // log: one slog.JSONHandler record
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
// was wrapped, keeps the child's text and unwraps to the rebuilt one.
type wireError struct {
	Kind     string               `json:"kind"`
	Text     string               `json:"text,omitempty"`
	ID       uint64               `json:"id,omitempty"` // context: the request whose context ended
	Script   *sandbox.ScriptError `json:"script,omitempty"`
	Limit    *limits.Error        `json:"limit,omitempty"`
	Cause    *wireError           `json:"cause,omitempty"`
	NotExist bool                 `json:"notExist,omitempty"`
}

// parentContext is the cause the child gives a request's context when the
// parent's context for it ended: by the Within timer or a cancel frame. Only
// the parent knows the real cause, so encodeError sends the request's id.
type parentContext struct{ id uint64 }

func (e *parentContext) Error() string { return "proc: the caller's context ended" }

// encodeError classifies an error from the child's sandbox.
func encodeError(err error) *wireError {
	if err == nil {
		return nil
	}
	w := &wireError{Text: err.Error()}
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
			w.Kind, w.Script = kindScript, se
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
	if base.Error() != w.Text {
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

// writeFrame writes v as one frame, with a single Write.
func writeFrame(w io.Writer, v any) error {
	b, err := marshalFrame(v)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// marshalFrame returns v as a frame, or an error if it is over maxFrame.
func marshalFrame(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(b) > maxFrame {
		return nil, &frameSizeError{size: len(b)}
	}
	return append(binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(b)), uint32(len(b))), b...), nil
}

// readFrame reads one frame into v, refusing one over maxFrame before it
// allocates it.
func readFrame(r io.Reader, v any) error {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(h[:])
	if n > maxFrame {
		return fmt.Errorf("%w: %d bytes is over the limit of %d", errBadFrame, n, maxFrame)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%w: %v", errBadFrame, err)
	}
	return nil
}

// errBadFrame matches the errors of a frame that breaks the protocol: one
// over maxFrame, or one that is not a JSON frame.
var errBadFrame = errors.New("proc: bad frame")

// frameSizeError reports a frame too big to send.
type frameSizeError struct{ size int }

func (e *frameSizeError) Error() string {
	return fmt.Sprintf("proc: %d bytes of JSON is over the frame limit of %d", e.size, maxFrame)
}
