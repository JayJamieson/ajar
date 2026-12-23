// SPDX-License-Identifier: MIT

package sandbox

// The journal format is private to this package and versioned by its first
// line. A journal is JSON Lines: one object per event, written by the owner
// goroutine when it consumes an input or makes a decision, in that order.
// Field k names the event:
//
//	hdr     v, name, tz, locale
//	                           first line: format version, the sandbox's name, and
//	                           the time zone and, with Intl, the default locale its
//	                           VM took from the host
//	ready   mods               setup finished, with the host modules it defined, sorted
//	mod     name, data         a source module was opened at version data
//	now     t, z, zo           a clock reading in Unix nanoseconds. When its location
//	                           is not time.Local, z is "UTC" or the zone's name and zo
//	                           its offset in seconds at that instant
//	rand    b, of, e           random bytes read (base64), the bytes asked for (of)
//	                           when fewer were read, and the read's error
//	req     n, via, m, name, args, dl, cause, e
//	                           request n was taken via top (between requests), ready
//	                           or wait (from a step while Run is active). m is Load,
//	                           Call or Run. dl is the nanoseconds left until its
//	                           deadline, its context's or CallTimeout, if it had
//	                           one. cause, with e for its text, is set if the owner
//	                           refused it unrun because the sandbox was closed or its
//	                           context had ended
//	op      op, via, r|e|panic|bad
//	                           Go operation op (numbered as started, from 1) settled
//	                           with value r, error text e or panic text. bad names a
//	                           value that JSON cannot carry exactly
//	idle                       nothing pending could make progress: Run returns, a
//	                           Call or Load stalls
//	wake                       a step woke because a timer was due
//	end     n, at, cause, e, poison
//	                           request n stopped because its context ended or the
//	                           sandbox closed. at is where the owner saw it: step
//	                           (the start of a step), op (on taking a Go result,
//	                           which a later step settles), wait (while waiting) or
//	                           js (JavaScript or Ekuma stopped). poison is set if
//	                           that poisoned the sandbox. A journal from v0.1.0 can
//	                           have op right after the op line of a result it dropped
//	keep    n, cause, e        unhandled rejections were kept unreported because
//	                           request n's context had ended
//	effect  name, data         Host.Effect
//	done    n, r|e             request n returned Call's result, or the error text
//	close                      the owner goroutine exited
//
// A cause is closed, deadline (ErrDeadline), ctxdeadline
// (context.DeadlineExceeded), canceled (context.Canceled), or other with its
// text in e.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/JayJamieson/ajar/clock"
	"github.com/hajimehoshi/ekuma"
)

const journalVersion = 1

type kind string

const (
	kHdr    kind = "hdr"
	kReady  kind = "ready"
	kMod    kind = "mod"
	kNow    kind = "now"
	kRand   kind = "rand"
	kReq    kind = "req"
	kOp     kind = "op"
	kIdle   kind = "idle"
	kWake   kind = "wake"
	kEnd    kind = "end"
	kKeep   kind = "keep"
	kEffect kind = "effect"
	kDone   kind = "done"
	kClose  kind = "close"
)

// via says how the owner goroutine took a request or a Go result.
type via string

const (
	viaTop   via = "top"   // between requests
	viaReady via = "ready" // during a step, without waiting
	viaWait  via = "wait"  // during a step, after waiting
)

// endSite is where the owner goroutine saw a request's context end.
type endSite string

const (
	atStep endSite = "step"
	atOp   endSite = "op"
	atWait endSite = "wait"
	atJS   endSite = "js"
)

// event is one journal line, in the format above.
type event struct {
	K      kind            `json:"k"`
	V      int             `json:"v,omitempty"`
	Name   string          `json:"name,omitempty"`
	Budget *oldBudget      `json:"limits,omitempty"`
	TZ     string          `json:"tz,omitempty"`
	Locale string          `json:"locale,omitempty"`
	Mods   []string        `json:"mods,omitempty"`
	Data   string          `json:"data,omitempty"`
	T      int64           `json:"t,omitempty"`
	Zone   string          `json:"z,omitempty"`
	Offset int             `json:"zo,omitempty"`
	B      []byte          `json:"b,omitempty"`
	Of     int             `json:"of,omitempty"`
	N      int             `json:"n,omitempty"`
	Via    via             `json:"via,omitempty"`
	M      method          `json:"m,omitempty"`
	Args   []string        `json:"args,omitempty"`
	Dl     time.Duration   `json:"dl,omitempty"`
	Op     uint64          `json:"op,omitempty"`
	At     endSite         `json:"at,omitempty"`
	Cause  string          `json:"cause,omitempty"`
	Poison bool            `json:"poison,omitempty"`
	R      json.RawMessage `json:"r,omitempty"`
	E      *string         `json:"e,omitempty"`
	Panic  *string         `json:"panic,omitempty"`
	Bad    string          `json:"bad,omitempty"`
}

// oldBudget is the limits a v0.2.0 header carried. Only the budgets matter:
// a journal recorded with one may hold a refusal that a replay cannot repeat.
type oldBudget struct {
	MaxHostCalls   int
	MaxBridgeBytes int
}

// maxBacklog bounds the journal bytes waiting for a slow writer. chunk is
// the most the writer passes to one Write, and how many bytes waiting wake
// it before a request ends.
const (
	maxBacklog = 64 << 20
	chunk      = 64 << 10
)

// journalStall is how long Close waits for a Write of the journal to return.
const journalStall = 500 * time.Millisecond

var (
	errJournalBacklog = errors.New("sandbox: journal incomplete: its writer fell 64 MiB behind")
	errJournalStalled = errors.New("sandbox: journal incomplete: its writer made no progress for 500ms at Close")
)

// recorder writes a journal. The owner goroutine encodes events into a
// backlog and a writer goroutine writes it, so that a slow or stalled
// Config.Journal never blocks the owner. The mutex also keeps the stream
// whole if Go work breaks the rule and reads Host.Clock or Host.Rand, so
// that Replay reports a divergence rather than a corrupt line.
type recorder struct {
	w         io.Writer
	wake      chan struct{} // the backlog has events to write
	progress  chan struct{} // a write returned
	exited    chan struct{} // the writer goroutine has returned
	abandoned atomic.Bool   // Close gave up on the writer, which must not write again
	finished  sync.Once

	mu      sync.Mutex
	enc     *json.Encoder // appends to backlog
	backlog []byte
	err     error // the first error: writing, the backlog's bound, or a writer stalled at Close
	closed  bool  // the owner has written its last event
	muted   bool  // set while stalled calls GoWait blocked functions, which a replay never calls
}

// newRecorder starts a journal with its header.
func newRecorder(w io.Writer, name string) (*recorder, error) {
	host, err := fromHost()
	if err != nil {
		return nil, fmt.Errorf("sandbox: reading the host's time zone and locale: %w", err)
	}
	r := &recorder{w: w, wake: make(chan struct{}, 1), progress: make(chan struct{}, 1), exited: make(chan struct{})}
	r.enc = json.NewEncoder(appender{r})
	r.enc.SetEscapeHTML(false)
	r.emit(event{K: kHdr, V: journalVersion, Name: name, TZ: host.tz, Locale: host.locale})
	go r.write()
	return r, nil
}

// hostDefaults are the time zone and, with Intl, the default locale that a
// fresh VM takes from the host. Ekuma reads the zone from time.Local and the
// locale once per process.
type hostDefaults struct {
	local      *time.Location
	tz, locale string
}

var lastHost atomic.Pointer[hostDefaults]

// fromHost reads the host defaults in a probe VM and caches them until
// time.Local changes, because reading the zone sets up Temporal, which costs
// about 270µs per VM.
func fromHost() (*hostDefaults, error) {
	local := time.Local
	if h := lastHost.Load(); h != nil && h.local == local {
		return h, nil
	}
	ctx := context.Background()
	probe, err := new(ekuma.VM).ParseScript(ctx, "ajar:journal/host",
		`Temporal.Now.timeZoneId() + " " + (typeof Intl === "object" ? new Intl.DateTimeFormat().resolvedOptions().locale : "")`)
	if err != nil {
		return nil, err
	}
	v, err := probe.Evaluate(ctx)
	if err != nil {
		return nil, err
	}
	h := &hostDefaults{local: local}
	h.tz, h.locale, _ = strings.Cut(v.String(), " ")
	lastHost.Store(h)
	return h, nil
}

// appender appends to the backlog for the encoder, under the mutex.
type appender struct{ r *recorder }

func (a appender) Write(p []byte) (int, error) {
	a.r.backlog = append(a.r.backlog, p...)
	return len(p), nil
}

func (r *recorder) emit(e event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil || r.closed || r.muted {
		return
	}
	n := len(r.backlog)
	if err := r.enc.Encode(e); err != nil {
		r.backlog, r.err = r.backlog[:n], err
		return
	}
	if n > 0 && len(r.backlog) > maxBacklog {
		r.backlog, r.err = r.backlog[:n], errJournalBacklog
		return
	}
	if len(r.backlog) >= chunk {
		r.flush()
	}
}

func (r *recorder) mute(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.muted = on
}

// flush wakes the writer to write the backlog.
func (r *recorder) flush() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// write is the writer goroutine. It exits once it has written the backlog
// after the owner's last event, after a write fails, or when Close has
// given up on it.
func (r *recorder) write() {
	defer close(r.exited)
	var batch []byte
	for range r.wake {
		r.mu.Lock()
		batch, r.backlog = r.backlog, batch[:0]
		last := r.closed
		r.mu.Unlock()
		for b := batch; len(b) > 0; {
			if r.abandoned.Load() {
				return
			}
			n := min(len(b), chunk)
			if _, err := r.w.Write(b[:n]); err != nil {
				r.fail(err)
				return
			}
			b = b[n:]
			select {
			case r.progress <- struct{}{}:
			default:
			}
		}
		if last {
			return
		}
	}
}

// finish ends the journal once the owner goroutine has written its last
// event, and waits for the writer to write the backlog. It gives up on a
// Write that has not returned after journalStall. It returns the journal's
// first error.
func (r *recorder) finish() error {
	r.finished.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		r.flush()
		stall := time.NewTimer(journalStall)
		defer stall.Stop()
		for {
			select {
			case <-r.exited:
				return
			case <-r.progress:
				stall.Reset(journalStall)
			case <-stall.C:
				r.abandoned.Store(true)
				r.fail(errJournalStalled)
				// Unblock the stalled Write if the journal allows it, so
				// that the writer goroutine ends before Close returns.
				if giveUp(r.w, true) {
					wait := time.NewTimer(journalStall)
					defer wait.Stop()
					select {
					case <-r.exited:
					case <-wait.C:
					}
				}
				return
			}
		}
	})
	return r.error()
}

// giveUp unblocks a Write (or Read) of a journal that the sandbox, or
// Replay, has given up on, and reports whether it could try. A journal with
// a SetWriteDeadline (SetReadDeadline) method, such as a net.Conn or an
// *os.File pipe, gets a deadline in the past. Failing that, an io.Closer is
// closed. A bare io.Writer (io.Reader) cannot be unblocked.
func giveUp(journal any, write bool) bool {
	past := time.Unix(1, 0)
	if write {
		if d, ok := journal.(interface{ SetWriteDeadline(time.Time) error }); ok && d.SetWriteDeadline(past) == nil {
			return true
		}
	} else if d, ok := journal.(interface{ SetReadDeadline(time.Time) error }); ok && d.SetReadDeadline(past) == nil {
		return true
	}
	if c, ok := journal.(io.Closer); ok {
		c.Close()
		return true
	}
	return false
}

func (r *recorder) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.err = err
	}
}

func (r *recorder) error() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *recorder) request(q *request, v via, limit time.Duration, refusal error) {
	e := event{K: kReq, N: q.n, Via: v, M: q.m, Name: q.name}
	if t, ok := q.ctx.Deadline(); ok {
		e.Dl = max(time.Until(t), 1)
	}
	if limit > 0 && q.m != methodRun && (e.Dl == 0 || limit < e.Dl) {
		e.Dl = limit
	}
	for _, a := range q.args {
		e.Args = append(e.Args, string(a))
	}
	if refusal != nil {
		e.Cause, e.E = causeOf(refusal)
	}
	r.emit(e)
}

func (r *recorder) done(q *request) {
	e := event{K: kDone, N: q.n, R: q.out}
	if q.err != nil {
		e.R, e.E = nil, text(q.err.Error())
	}
	r.emit(e)
}

func (r *recorder) end(q *request, at endSite, cause error, poison bool) {
	e := event{K: kEnd, At: at, Poison: poison}
	if q != nil {
		e.N = q.n
	}
	e.Cause, e.E = causeOf(cause)
	r.emit(e)
}

func (r *recorder) keep(q *request, cause error) {
	e := event{K: kKeep}
	if q != nil {
		e.N = q.n
	}
	e.Cause, e.E = causeOf(cause)
	r.emit(e)
}

func (r *recorder) op(c completion, v via) {
	e := event{K: kOp, Op: c.op, Via: v}
	switch {
	case c.panic != nil:
		e.Panic = text(fmt.Sprint(c.panic))
	case c.err != nil:
		if msg, ok := errorText(c.err); ok {
			e.E = &msg
		} else {
			e.Bad = fmt.Sprintf("error %T", c.err)
		}
	default:
		if data, ok := resultJSON(c.v); ok {
			e.R = data
		} else {
			e.Bad = fmt.Sprintf("%T", c.v)
		}
	}
	r.emit(e)
}

func moduleNames(m map[string]*ekuma.Module) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func text(s string) *string { return &s }

// size is how many bytes a rand event's read asked for.
func (e *event) size() int {
	if e.Of > 0 {
		return e.Of
	}
	return len(e.B)
}

// errorText returns err's text as a replay can reject with it: an error
// Ekuma turns into a plain Error with that message. A *ScriptError carries a
// JavaScript value instead, and a nil pointer or a panicking Error method
// cannot be described.
func errorText(err error) (msg string, ok bool) {
	if v := reflect.ValueOf(err); v.Kind() == reflect.Pointer && v.IsNil() {
		return "", false
	}
	if _, isScript := errors.AsType[*ekuma.ScriptError](err); isScript {
		return "", false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return err.Error(), true
}

// resultJSON encodes a Go result that a replay can decode into a value that
// Ekuma converts exactly as it converted the original: JSON's null, booleans,
// numbers, valid UTF-8 strings, []any and map[string]any. Anything else, such
// as a *big.Int, an ekuma.Value, a NaN or a typed slice, is not recordable.
func resultJSON(v any) (json.RawMessage, bool) {
	norm, ok := jsonValue(v, 0)
	if !ok {
		return nil, false
	}
	data, err := json.Marshal(norm)
	if err != nil {
		return nil, false
	}
	return data, true
}

// maxResultDepth bounds the nesting jsonValue follows, which also stops it on
// a slice or map that contains itself.
const maxResultDepth = 1000

func jsonValue(v any, depth int) (any, bool) {
	if depth > maxResultDepth {
		return nil, false
	}
	switch v := v.(type) {
	case nil, bool, float64, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr:
		return v, true
	case float32:
		// Ekuma widens it. JSON would print its shortest float32 form, which
		// parses back to a different float64.
		return float64(v), true
	case string:
		return v, utf8.ValidString(v)
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			var ok bool
			if out[i], ok = jsonValue(x, depth+1); !ok {
				return nil, false
			}
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			if !utf8.ValidString(k) {
				return nil, false
			}
			var ok bool
			if out[k], ok = jsonValue(x, depth+1); !ok {
				return nil, false
			}
		}
		return out, true
	}
	return nil, false
}

// causeOf classifies why a request's context ended, or why the owner refused
// a request, for the journal.
func causeOf(err error) (string, *string) {
	switch err {
	case ErrClosed:
		return "closed", nil
	case ErrDeadline:
		return "deadline", nil
	case context.DeadlineExceeded:
		return "ctxdeadline", nil
	case context.Canceled:
		return "canceled", nil
	}
	return "other", text(err.Error())
}

// recClock journals every reading. Readings drop their monotonic part, so
// that the recorded run computes with exactly the values a replay will.
type recClock struct {
	c clock.Clock
	r *recorder
}

func (c recClock) Now() time.Time {
	t := c.c.Now().Round(0)
	e := event{K: kNow, T: t.UnixNano()}
	switch t.Location() {
	case time.Local:
	case time.UTC:
		e.Zone = "UTC"
	default:
		e.Zone, e.Offset = t.Zone()
	}
	c.r.emit(e)
	return t
}

func (c recClock) NewTimer(d time.Duration) clock.Timer { return c.c.NewTimer(d) }

// recRand journals every read: Math.random's Uint64 and Host.Rand's Read.
type recRand struct {
	r   io.Reader
	src mrand.Source
	rec *recorder
}

func (x recRand) Read(p []byte) (int, error) {
	n, err := x.r.Read(p)
	e := event{K: kRand, B: slices.Clone(p[:n])}
	if n < len(p) {
		e.Of = len(p)
	}
	if err != nil {
		e.E = text(err.Error())
	}
	x.rec.emit(e)
	return n, err
}

func (x recRand) Uint64() uint64 {
	v := x.src.Uint64()
	x.rec.emit(event{K: kRand, B: binary.LittleEndian.AppendUint64(nil, v)})
	return v
}
