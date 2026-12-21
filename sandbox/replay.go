// SPDX-License-Identifier: MIT

package sandbox

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/JayJamieson/ajar/clock"
	"github.com/hajimehoshi/ekuma"
)

// Outcome is one request of a replayed run, as the replay served it.
type Outcome struct {
	Method string // "Load", "Call" or "Run"
	Name   string // Load's entry or Call's function
	Args   []json.RawMessage
	Result json.RawMessage // Call's result
	Err    error
}

// Divergence reports the first point at which a replay did not repeat its
// journal.
type Divergence struct {
	Line    int    // the journal line, from 1, that the replay did not repeat
	Request int    // the request being replayed, numbered from 1 in the order the owner took them; 0 between requests
	Want    string // that line, or "the end of the journal"
	Got     string // what the replay did instead
}

func (d *Divergence) Error() string {
	return fmt.Sprintf("sandbox: replay diverged at journal line %d (request %d): journal has %s; replay %s",
		d.Line, d.Request, d.Want, d.Got)
}

// errReplayStopped ends the requests of a replay that has diverged, failed to
// read its journal, or been cancelled.
var errReplayStopped = errors.New("sandbox: replay stopped")

// errPastDeadline ends a replayed request that runs well past the deadline
// it had when recorded.
var errPastDeadline = errors.New("sandbox: replay ran past the recorded deadline")

// backstop is how long a replay lets a request run that had dl left until its
// deadline when recorded. A replay runs no Go work, so it is rarely slower
// than its recording; the margin covers a slower machine or the race detector.
func backstop(dl time.Duration) time.Duration { return 2*dl + 250*time.Millisecond }

// Replay repeats a run recorded through Config.Journal and checks that it does
// the same: each clock and random read, Go result and event-loop decision
// falls at the same point, each effect repeats with the same data, and each
// request returns the same result, or an error with the same text.
//
// Only effects and results are compared. Other output, such as lines a
// host function logs through Host.Log, is not, and a replay may miss some:
// a request stopped inside JavaScript by its deadline or context stops in
// the replay as soon as Ekuma checks its context after the request's last
// recorded event, so a later host function that reports no effect may not
// run. Report output through Host.Effect to have it compared.
//
// The whole replay runs on a new sandbox's owner goroutine, and it never runs
// Go work: host functions are called, but the work they pass to Host.Go is
// not, and the recorded result settles its promise where it settled when
// recorded. A request that a deadline or cancellation stopped stops at the
// same point. cfg gives the Source, Globals, Log and Cache, and Globals must
// be the installers that were recorded, in the same order. Its Clock, Rand,
// Limits and Journal are not used: the journal supplies the readings and the
// limits. An empty Name means the recorded name. The VM takes the time zone
// and default locale that the recording's VM took from its host, so the
// replay must be able to load that zone: import time/tzdata where the system
// has no zone database.
//
// A request that had a deadline when recorded, its context's or
// Limits.Deadline, gets twice that time plus 250ms of real time in the
// replay. One that runs longer without reaching the end the journal records
// for it is a Divergence: the replay ran past the recorded deadline. A
// request recorded without a deadline has no such bound, so give Replay a
// ctx with a deadline to bound it.
//
// What a script sees of Go's garbage collector is not recorded: Ekuma backs
// WeakRef and FinalizationRegistry with Go weak pointers and cleanups. A run
// that depends on when the collector ran replays as a Divergence where the
// replay first differs, unless its collector happens to run at the same
// points.
//
// Replay returns an Outcome for each request the replay finished, in the
// order they returned. At the first difference it stops and returns a
// *Divergence, with the outcomes before it; a journal that ends
// before the run does is a Divergence whose Want is "the end of the
// journal". A journal that cannot be read is an error, and so is ctx ending
// first, which returns its cause.
//
// Replay reads the journal on a goroutine of its own, so a journal that
// blocks never holds the replay, and ctx still ends it. The caller owns the
// journal, and Replay never closes it or changes it, except when Replay
// returns with a Read of it still in progress 50ms later. Then, to end the
// goroutine in that Read, it sets a read deadline in the past if the
// journal has SetReadDeadline (a net.Conn, or an *os.File pipe) and that
// succeeds, and otherwise closes the journal if it is an io.Closer, and
// waits up to 500ms for the Read to return. Only a journal with neither
// method keeps its Read, and the goroutine in it, after Replay returns.
func Replay(ctx context.Context, cfg Config, journal io.Reader) ([]Outcome, error) {
	r := newJournalReader(ctx, journal)
	defer r.stop()
	p := &replayer{
		ctx:    ctx,
		dec:    json.NewDecoder(r),
		ops:    map[uint64]*ekuma.PromiseResolver{},
		active: map[int]*request{},
		local:  time.Local,
	}
	hdr, err := p.header()
	if err != nil {
		return nil, err
	}
	p.hdr = hdr
	if cfg.Name == "" {
		cfg.Name = hdr.Name
	}
	cfg.Limits = *hdr.Limits
	cfg.Clock, cfg.Rand, cfg.Journal = replayClock{p}, replayRand{p}, nil
	s, err := newSandbox(cfg, p)
	if err != nil {
		return nil, p.fail // err, unless the replay diverged first
	}
	<-s.exited
	s.Close()
	return p.outcomes, p.fail
}

// replayer feeds a journal to a sandbox's owner goroutine, which alone uses
// it.
type replayer struct {
	s        *sandbox
	ctx      context.Context
	dec      *json.Decoder
	ahead    []line // read and not yet consumed
	read     int    // lines read
	lastReq  int    // the last request number read
	fail     error  // a *Divergence, a journal error or ctx's cause; the replay stops
	ops      map[uint64]*ekuma.PromiseResolver
	active   map[int]*request
	armed    bool // the next event ends a request that stopped in JavaScript, whose context is already ended
	last     time.Time
	outcomes []Outcome
	hdr      event
	local    *time.Location // the recording's time.Local
}

type line struct {
	e   event
	raw string
	n   int
}

func (p *replayer) header() (event, error) {
	l := p.peekAt(0)
	if p.fail != nil {
		return event{}, p.fail
	}
	if l == nil || l.e.K != kHdr {
		return event{}, errors.New("sandbox: not a journal: it does not start with a header")
	}
	if l.e.V != journalVersion {
		return event{}, fmt.Errorf("sandbox: journal version %d is not supported", l.e.V)
	}
	p.ahead = p.ahead[1:]
	return l.e, nil
}

// peekAt returns the event i places ahead, reading as far as it, or nil at
// the end of the journal or after a read error, which stops the replay.
func (p *replayer) peekAt(i int) *line {
	for len(p.ahead) <= i && p.fail == nil {
		var raw json.RawMessage
		err := p.dec.Decode(&raw)
		if err == io.EOF {
			return nil
		}
		n := p.read + 1
		var e event
		if err == nil {
			err = json.Unmarshal(raw, &e)
		}
		if err == nil {
			err = p.check(&e, n)
		}
		if err != nil {
			p.stop(fmt.Errorf("sandbox: journal line %d: %w", n, err))
			return nil
		}
		p.read = n
		p.ahead = append(p.ahead, line{e, string(raw), n})
	}
	if len(p.ahead) <= i {
		return nil
	}
	return &p.ahead[i]
}

func (p *replayer) peek() *event {
	if l := p.peekAt(0); l != nil {
		return &l.e
	}
	return nil
}

// check parses what the replay relies on, so that a damaged journal is an
// error at its line rather than a confused replay.
func (p *replayer) check(e *event, n int) error {
	switch e.K {
	case kHdr:
		if n != 1 {
			return errors.New("a header after the first line")
		}
		if e.Limits == nil {
			return errors.New("a header without limits")
		}
	case kReq:
		if e.N != p.lastReq+1 {
			return fmt.Errorf("request %d after request %d", e.N, p.lastReq)
		}
		p.lastReq = e.N
		if !slices.Contains([]method{methodLoad, methodCall, methodRun}, e.M) {
			return fmt.Errorf("unknown method %q", e.M)
		}
		if !slices.Contains([]via{viaTop, viaReady, viaWait}, e.Via) {
			return fmt.Errorf("unknown via %q", e.Via)
		}
		if e.Cause != "" {
			return checkCause(e)
		}
	case kOp:
		if e.Via != viaReady && e.Via != viaWait {
			return fmt.Errorf("unknown via %q", e.Via)
		}
		set := 0
		for _, ok := range []bool{e.R != nil, e.E != nil, e.Panic != nil, e.Bad != ""} {
			if ok {
				set++
			}
		}
		if set != 1 {
			return errors.New("an operation needs exactly one of r, e, panic and bad")
		}
	case kEnd:
		if !slices.Contains([]endSite{atStep, atOp, atWait, atJS}, e.At) {
			return fmt.Errorf("unknown site %q", e.At)
		}
		return checkCause(e)
	case kKeep:
		return checkCause(e)
	case kReady, kMod, kNow, kRand, kIdle, kWake, kEffect, kDone, kClose:
	default:
		return fmt.Errorf("unknown event %q", e.K)
	}
	return nil
}

func checkCause(e *event) error {
	switch e.Cause {
	case "closed", "deadline", "ctxdeadline", "canceled":
		return nil
	case "other":
		if e.E != nil {
			return nil
		}
	}
	return fmt.Errorf("unknown cause %q", e.Cause)
}

// causeErr is the error that causeOf classified.
func causeErr(e *event) error {
	switch e.Cause {
	case "closed":
		return ErrClosed
	case "deadline":
		return ErrDeadline
	case "ctxdeadline":
		return context.DeadlineExceeded
	case "canceled":
		return context.Canceled
	}
	return errors.New(*e.E)
}

// consume moves past the next event. If the event after it ends a request
// that stopped in JavaScript, it ends that request's context now. Ekuma
// checks contexts as each host function returns, so the replay stops no
// later than the recording did, which left no event in between; the stopped
// VM is never used again. If the journal ends before its close, the replay
// stops now rather than run JavaScript that may never read another event.
func (p *replayer) consume() {
	k := p.ahead[0].e.K
	p.ahead = p.ahead[1:]
	switch e := p.peek(); {
	case e == nil && k != kClose:
		p.diverge("kept running")
	case e != nil && !p.armed && e.K == kEnd && e.At == atJS:
		p.armed = true
		p.endContext(e)
	}
}

// failed reports that the replay has stopped, first stopping it if ctx has
// ended.
func (p *replayer) failed() bool {
	if p.fail == nil && p.ctx.Err() != nil {
		p.stop(context.Cause(p.ctx))
	}
	return p.fail != nil
}

// stop records why the replay stops and ends every request it is serving.
func (p *replayer) stop(err error) {
	if p.fail != nil {
		return
	}
	p.fail = err
	for _, r := range p.active {
		r.cancel(errReplayStopped)
	}
}

func (p *replayer) diverge(got string) {
	if p.fail != nil {
		return
	}
	d := &Divergence{Line: p.read + 1, Want: "the end of the journal", Got: got}
	if l := p.peekAt(0); l != nil {
		d.Line, d.Want = l.n, l.raw
	}
	if p.s.cur != nil {
		d.Request = p.s.cur.n
	}
	p.stop(d)
}

// next reports whether the next event is of kind k and taken via v.
func (p *replayer) next(k kind, v via) bool {
	e := p.peek()
	return !p.failed() && e != nil && e.K == k && e.Via == v
}

// expect consumes the next event if it is of kind k and match accepts it, and
// diverges otherwise. It returns false without consuming anything once the
// replay has stopped, and while a stopped request has yet to notice: the
// recording made no such read.
func (p *replayer) expect(k kind, match func(*event) bool, got func() string) (event, bool) {
	if p.failed() || p.armed {
		return event{}, false
	}
	e := p.peek()
	if e == nil || e.K != k || (match != nil && !match(e)) {
		p.diverge(got())
		return event{}, false
	}
	ev := *e
	p.consume()
	return ev, true
}

// observe ends the current request's context if the journal says the
// recording saw it end at this site.
func (p *replayer) observe(at endSite) {
	e := p.peek()
	if !p.failed() && e != nil && e.K == kEnd && e.At == at && p.s.cur != nil && e.N == p.s.cur.n {
		p.endContext(e)
	}
}

// keep consumes a keep event for the current request, ending its context as
// the recording's had ended.
func (p *replayer) keep() {
	e := p.peek()
	if !p.failed() && e != nil && e.K == kKeep && p.s.cur != nil && e.N == p.s.cur.n {
		p.endContext(e)
		p.consume()
	}
}

func (p *replayer) endContext(e *event) {
	r := p.active[e.N]
	if r == nil {
		p.diverge(fmt.Sprintf("is not serving request %d", e.N))
		return
	}
	if e.Cause == "closed" {
		p.s.shut()
	}
	r.cancel(causeErr(e))
}

// end consumes the end of the current request and returns what that end
// returned when recorded: the recording decided whether it poisoned.
func (p *replayer) end() error {
	if p.failed() {
		return errReplayStopped
	}
	e := p.peek()
	if e == nil || e.K != kEnd || p.s.cur == nil || e.N != p.s.cur.n {
		got := "stopped the request"
		if p.s.cur != nil && context.Cause(p.s.cur.ctx) == errPastDeadline {
			got = "ran past the recorded deadline"
		}
		p.diverge(got)
		return errReplayStopped
	}
	ev := *e
	p.armed = false
	p.consume()
	switch {
	case ev.Cause == "closed":
		p.s.shut()
		return ErrClosed
	case ev.Poison:
		return p.s.poison(causeErr(&ev))
	}
	return causeErr(&ev)
}

// request builds the request that the next event describes and consumes it.
func (p *replayer) request() *request {
	e := p.peek()
	ctx, cancel := context.WithCancelCause(p.ctx)
	if e.Dl > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeoutCause(ctx, backstop(e.Dl), errPastDeadline)
		end := cancel
		cancel = func(cause error) { end(cause); stop() }
	}
	args := make([]json.RawMessage, len(e.Args))
	for i, a := range e.Args {
		args[i] = json.RawMessage(a)
	}
	r := newRequest(ctx, e.M, e.Name, args)
	r.cancel = cancel
	p.active[e.N] = r
	switch e.Cause {
	case "":
	case "closed":
		p.s.shut()
	default:
		cancel(causeErr(e))
	}
	p.consume()
	return r
}

// hostDefaults gives vm the time zone and default locale that the recorded
// VM took from its host.
func (p *replayer) hostDefaults(vm *ekuma.VM) error {
	if p.hdr.TZ != "" {
		loc, err := time.LoadLocation(p.hdr.TZ)
		if err != nil {
			return fmt.Errorf("sandbox: the journal's time zone: %w", err)
		}
		vm.SetTimeZone(loc)
		p.local = loc
	}
	if p.hdr.Locale != "" {
		if err := vm.SetLocale(p.hdr.Locale); err != nil {
			return fmt.Errorf("sandbox: the journal's locale: %w", err)
		}
	}
	return nil
}

// done checks what r returned against the journal.
func (p *replayer) done(r *request) {
	delete(p.active, r.n)
	defer r.cancel(nil)
	if p.failed() {
		return
	}
	if e := p.peek(); p.armed && e != nil && e.N == r.n {
		// The replayed request returned before Ekuma saw its context end.
		// The recording stopped it in this stretch, with nothing that the
		// journal could see after the last event, so it ends as recorded.
		r.err, r.out = p.end(), nil
		if p.fail != nil {
			return
		}
	}
	got := "returned " + string(r.out)
	if r.err != nil {
		got = "failed with " + r.err.Error()
	}
	if _, ok := p.expect(kDone, func(e *event) bool {
		if e.N != r.n || (e.E == nil) != (r.err == nil) {
			return false
		}
		if r.err != nil {
			return *e.E == journalString(r.err.Error())
		}
		return bytes.Equal(e.R, r.out)
	}, func() string { return fmt.Sprintf("request %d %s", r.n, got) }); !ok {
		return
	}
	p.outcomes = append(p.outcomes, Outcome{Method: string(r.m), Name: r.name, Args: r.args, Result: r.out, Err: r.err})
}

// step is the rest of sandbox.step in a replay, after the timer pass: it
// takes what the journal says the recorded step took.
func (p *replayer) step(ctx context.Context, serve, progressed bool) (bool, error) {
	s := p.s
	if p.next(kOp, viaReady) {
		if err := p.complete(ctx, serve, viaReady); err != nil {
			return false, err
		}
		progressed = true
	}
	if serve && p.next(kReq, viaReady) {
		s.handle(p.request(), viaReady)
		progressed = true
	}
	if progressed {
		return false, nil
	}
	if p.next(kIdle, "") {
		p.consume()
		return true, nil
	}
	if len(s.timers) > 0 {
		s.cfg.Clock.Now() // the recorded step read the clock to set its timer
	}
	p.observe(atWait)
	switch {
	case ctx.Err() != nil:
		return false, s.ended(ctx, serve, atWait)
	case p.next(kWake, ""):
		p.consume()
		return false, nil
	case p.next(kOp, viaWait):
		return false, p.complete(ctx, serve, viaWait)
	case serve && p.next(kReq, viaWait):
		s.handle(p.request(), viaWait)
		return false, nil
	}
	p.diverge("waited for something to happen")
	return false, errReplayStopped
}

// complete settles the Go operation that the next event, an op, settled.
func (p *replayer) complete(ctx context.Context, serve bool, v via) error {
	e := p.peek()
	res, ok := p.ops[e.Op]
	if !ok {
		p.diverge(fmt.Sprintf("has no Go operation %d pending", e.Op))
		return errReplayStopped
	}
	if e.Bad != "" && !p.dropped() {
		p.diverge(fmt.Sprintf("cannot settle Go operation %d: a %s does not survive JSON", e.Op, e.Bad))
		return errReplayStopped
	}
	delete(p.ops, e.Op)
	c := completion{op: e.Op, res: res}
	switch {
	case e.Panic != nil:
		c.panic = *e.Panic
	case e.E != nil:
		c.err = errors.New(*e.E)
	case e.Bad == "":
		if err := json.Unmarshal(e.R, &c.v); err != nil {
			p.diverge("cannot decode a Go result: " + err.Error())
			return errReplayStopped
		}
	}
	p.consume()
	return p.s.complete(ctx, c, serve, v)
}

// dropped reports that the op about to be consumed was dropped unsettled,
// because its request's context had ended.
func (p *replayer) dropped() bool {
	l := p.peekAt(1)
	return l != nil && l.e.K == kEnd && l.e.At == atOp
}

// drive serves the journal's top-level requests. What follows them is the
// sandbox's release: its cleanups' events, then close.
func (p *replayer) drive() {
	for !p.failed() {
		e := p.peek()
		if e == nil || e.K != kReq || e.Via != viaTop {
			return
		}
		p.s.handle(p.request(), viaTop)
	}
}

// close consumes the journal's close, which must be its last line.
func (p *replayer) close() {
	if _, ok := p.expect(kClose, nil, func() string { return "closed" }); ok && p.peek() != nil {
		p.diverge("closed")
	}
}

func (p *replayer) module(name, version string) {
	p.expect(kMod, func(e *event) bool { return e.Name == journalString(name) && e.Data == journalString(version) },
		func() string { return fmt.Sprintf("opened module %s at version %s", name, version) })
}

func (p *replayer) ready(mods []string) {
	p.expect(kReady, func(e *event) bool { return slices.Equal(e.Mods, mods) },
		func() string { return fmt.Sprintf("defined host modules %q", mods) })
}

func (p *replayer) effect(name, data string) {
	p.expect(kEffect, func(e *event) bool { return e.Name == journalString(name) && e.Data == journalString(data) },
		func() string { return fmt.Sprintf("reported effect %s %q", name, data) })
}

// journalString is s as a journal holds it: encoding/json replaces each
// byte that is not valid UTF-8 with U+FFFD.
func journalString(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// replayClock reads the journal's clock readings.
type replayClock struct{ p *replayer }

func (c replayClock) Now() time.Time {
	p := c.p
	if e, ok := p.expect(kNow, nil, func() string { return "read the clock" }); ok {
		p.last = time.Unix(0, e.T).In(zone(e.Zone, e.Offset, p.local))
	}
	return p.last
}

// zone is a location that formats the recorded instant as the recorded
// reading did. local is the recording's time.Local.
func zone(name string, offset int, local *time.Location) *time.Location {
	switch {
	case name == "":
		return local
	case name == "UTC" && offset == 0:
		return time.UTC
	}
	return time.FixedZone(name, offset)
}

// NewTimer returns a timer that never fires. The sandbox's own timer waits
// are journal events, and Go work, which might wait on the clock, never runs.
func (replayClock) NewTimer(time.Duration) clock.Timer { return idleTimer{} }

type idleTimer struct{}

func (idleTimer) C() <-chan time.Time { return nil }
func (idleTimer) Stop() bool          { return true }

// replayRand reads the journal's random bytes.
type replayRand struct{ p *replayer }

func (r replayRand) Read(b []byte) (int, error) {
	e, ok := r.p.expect(kRand, func(e *event) bool { return e.size() == len(b) },
		func() string { return fmt.Sprintf("read %d random bytes", len(b)) })
	if !ok {
		clear(b)
		return len(b), nil
	}
	n := copy(b, e.B)
	if e.E != nil {
		return n, errors.New(*e.E)
	}
	return n, nil
}

func (r replayRand) Uint64() uint64 {
	var b [8]byte
	r.Read(b[:])
	return binary.LittleEndian.Uint64(b[:])
}

// journalReader reads a journal on a goroutine of its own, so that a reader
// that blocks, such as a pipe, never blocks the owner goroutine and ctx ends
// the replay. When Replay returns with a Read still in progress, stop gives
// it readGrace and then unblocks it if the reader allows (see giveUp). A
// bare io.Reader whose Read never returns keeps that goroutine.
type journalReader struct {
	ctx     context.Context
	src     io.Reader
	chunks  chan readResult
	done    chan struct{} // closed by stop
	exited  chan struct{} // closed when the reading goroutine returns
	reading atomic.Bool   // the goroutine is inside src.Read
	pending []byte
	err     error
}

// readGrace is how long Replay, once it is done, lets a Read in progress
// finish before it unblocks it.
const readGrace = 50 * time.Millisecond

type readResult struct {
	b   []byte
	err error
}

func newJournalReader(ctx context.Context, r io.Reader) *journalReader {
	j := &journalReader{ctx: ctx, src: r, chunks: make(chan readResult), done: make(chan struct{}), exited: make(chan struct{})}
	go func() {
		defer close(j.exited)
		for {
			b := make([]byte, 64<<10)
			j.reading.Store(true)
			n, err := r.Read(b)
			j.reading.Store(false)
			select {
			case j.chunks <- readResult{b[:n], err}:
			case <-j.done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return j
}

func (j *journalReader) Read(p []byte) (int, error) {
	for len(j.pending) == 0 {
		if j.err != nil {
			return 0, j.err
		}
		select {
		case c := <-j.chunks:
			j.pending, j.err = c.b, c.err
		case <-j.ctx.Done():
			return 0, context.Cause(j.ctx)
		}
	}
	n := copy(p, j.pending)
	j.pending = j.pending[n:]
	return n, nil
}

// stop ends the reading goroutine. A goroutine waiting to hand over a chunk
// returns at once. One still inside Read after readGrace is unblocked if the
// reader allows, and given up to journalStall to return.
func (j *journalReader) stop() {
	close(j.done)
	grace := time.NewTimer(readGrace)
	defer grace.Stop()
	select {
	case <-j.exited:
		return
	case <-grace.C:
	}
	if !j.reading.Load() || !giveUp(j.src, false) {
		return
	}
	wait := time.NewTimer(journalStall)
	defer wait.Stop()
	select {
	case <-j.exited:
	case <-wait.C:
	}
}
