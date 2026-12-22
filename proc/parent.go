// SPDX-License-Identifier: MIT

package proc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/JayJamieson/ajar/sandbox"
)

// Sandbox is a sandbox served by a child process. It implements
// sandbox.Sandbox. Done and Exit tell the program when, and why, the child
// process ended, so it can start another. Nothing restarts a child by
// itself.
//
// Callers hand request frames to the writer goroutine in the order they make
// them, and the reader goroutine matches the child's replies to the waiting
// requests by id.
type Sandbox struct {
	opts  Options
	cmd   *exec.Cmd
	tap   *stderrTap
	group *group   // the child's cgroup, or nil
	end   groupEnd // what the cgroup recorded, set by the reader before finish

	send     chan frame    // frames to the writer goroutine
	requests *os.File      // the request pipe, closed only by closeRequests
	stop     chan struct{} // closed by closeRequests, to end the writer and requests waiting to send
	stopOnce sync.Once

	hello atomic.Bool    // the child called Main
	ready chan fromChild // the ready frame, once

	closeOnce sync.Once
	closeKill *time.Timer
	replied   chan struct{} // closed when the reader has stopped reading replies
	exited    chan struct{} // closed when the process has been reaped
	dead      chan struct{} // closed once the process is reaped and every request has its answer

	poison atomic.Pointer[poisoned] // set once: a poisoned reply, or the child's death
	exit   atomic.Pointer[Exit]     // set once, by finish, before dead is closed

	mu         sync.Mutex
	nextID     uint64
	pending    map[uint64]*waiting // sent or about to be, and not answered, or nil once the child is gone
	closed     bool                // Close was called
	killReason error               // why the parent killed the child, if it did

	// Owned by the reader goroutine.
	deadline time.Duration // the child's Limits.Deadline, from its ready frame
	isReady  bool
}

// waiting is one request in flight.
type waiting struct {
	ctx    context.Context
	reply  chan answer   // buffered, sent once by whoever removes the request from pending
	timers []*time.Timer // kill the child if it misses a deadline by Grace
}

type answer struct {
	result json.RawMessage
	err    error
}

var _ sandbox.Sandbox = (*Sandbox)(nil)

// start starts the child, with argv0 as its os.Args[0], and waits for its
// ready frame.
func start(ctx context.Context, opts Options, argv0 string) (*Sandbox, error) {
	var g *group
	if opts.Cgroup != nil {
		var err error
		if g, err = newGroup(opts.Cgroup); err != nil {
			return nil, err
		}
	}
	sb, started, err := startIn(ctx, opts, argv0, g)
	if g != nil && !started {
		if rerr := g.remove(opts.Grace); rerr != nil {
			opts.Log.Warn("proc: removing the child's cgroup", "err", rerr)
		}
	}
	return sb, err
}

// startIn starts the child, inside g if it is not nil. Once the process has
// started, the reader goroutine owns g and removes it.
func startIn(ctx context.Context, opts Options, argv0 string, g *group) (_ *Sandbox, started bool, _ error) {
	init, err := marshalFrame(toChild{
		Op:       opInit,
		Name:     opts.Name,
		Grace:    opts.Grace,
		LogLevel: minLevel(opts.Log),
	}, opts.Params)
	if err != nil {
		return nil, false, err
	}
	reqR, reqW, err := os.Pipe()
	if err != nil {
		return nil, false, err
	}
	repR, repW, err := os.Pipe()
	if err != nil {
		reqR.Close()
		reqW.Close()
		return nil, false, err
	}
	c := &Sandbox{
		opts:     opts,
		group:    g,
		tap:      newStderrTap(opts.Stderr),
		requests: reqW,
		send:     make(chan frame),
		stop:     make(chan struct{}),
		ready:    make(chan fromChild, 1),
		replied:  make(chan struct{}),
		exited:   make(chan struct{}),
		dead:     make(chan struct{}),
		pending:  map[uint64]*waiting{},
	}
	c.cmd = exec.Command(opts.Path)
	c.cmd.Args[0] = argv0
	c.cmd.Env = append(os.Environ(), childEnv+"=1")
	c.cmd.ExtraFiles = []*os.File{reqR, repW} // fds 3 and 4
	c.cmd.Stderr = c.tap
	if opts.Stderr != nil {
		c.cmd.Stdout = c.tap.stdout()
	}
	c.cmd.WaitDelay = opts.Grace
	var dir *os.File
	if g != nil {
		if dir, err = g.start(c.cmd); err != nil {
			reqR.Close()
			repW.Close()
			reqW.Close()
			repR.Close()
			return nil, false, fmt.Errorf("proc: opening the child's cgroup: %w", err)
		}
	}
	err = c.cmd.Start()
	reqR.Close()
	repW.Close()
	if dir != nil {
		dir.Close()
	}
	if err != nil {
		c.closeRequests()
		repR.Close()
		return nil, false, fmt.Errorf("proc: starting %s: %w", opts.Path, err)
	}
	go c.write()
	go c.read(repR)
	go c.wait(repR)
	// A program that never calls Main must not hold New or outlive the
	// parent.
	noMain := time.AfterFunc(opts.StartTimeout, func() {
		if !c.hello.Load() {
			c.kill(0, fmt.Errorf("proc: the child process was killed %v after it started, before it called Main", opts.StartTimeout))
		}
	})
	defer noMain.Stop()

	select {
	case c.send <- init:
	case <-c.dead:
	case <-ctx.Done():
	}
	select {
	case f := <-c.ready:
		sb, err := c.started(f)
		return sb, true, err
	case <-c.dead:
		select {
		case f := <-c.ready:
			sb, err := c.started(f)
			return sb, true, err
		default:
		}
		ex := c.poison.Load().cause
		if !c.hello.Load() {
			return nil, true, fmt.Errorf("%w, before it called proc.Main; the program must call proc.Main first in main (or TestMain)", ex)
		}
		return nil, true, fmt.Errorf("%w, while it was building its sandbox", ex)
	case <-ctx.Done():
		c.cmd.Process.Kill()
		<-c.dead
		if !c.hello.Load() {
			return nil, true, fmt.Errorf("proc: ctx ended before the child called proc.Main: %w", context.Cause(ctx))
		}
		return nil, true, fmt.Errorf("proc: ctx ended while the child was building its sandbox: %w", context.Cause(ctx))
	}
}

// defaultStartTimeout is Options.StartTimeout when it is zero. It is 12 times
// the slowest start seen, 250 ms for each of 16 children starting at once
// under -race, Builder and sandbox included.
const defaultStartTimeout = 3 * time.Second

// started finishes start once the ready frame has come.
func (c *Sandbox) started(f fromChild) (*Sandbox, error) {
	if f.Err == nil {
		return c, nil
	}
	<-c.dead // the child exits after a failed ready
	return nil, fmt.Errorf("proc: building the child's sandbox: %w", decodeError(f.Err, func(uint64) error { return &parentContext{} }))
}

// minLevel is the lowest of the standard levels log is enabled for, so the
// child does not send records the parent would drop.
func minLevel(log *slog.Logger) slog.Level {
	for _, l := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		if log.Enabled(context.Background(), l) {
			return l
		}
	}
	return slog.LevelError + 4
}

func (c *Sandbox) Load(ctx context.Context, entry string) error {
	_, err := c.do(ctx, toChild{Op: opLoad, Entry: entry})
	return err
}

// Call sends each argument's JSON text verbatim, so an argument that is not
// JSON fails in the child's JSON.parse as it does in-process.
func (c *Sandbox) Call(ctx context.Context, fn string, args ...json.RawMessage) (json.RawMessage, error) {
	sizes := make([]int, len(args))
	payload := make([][]byte, len(args))
	for i, a := range args {
		sizes[i], payload[i] = len(a), a
	}
	return c.do(ctx, toChild{Op: opCall, Fn: fn, Args: sizes}, payload...)
}

func (c *Sandbox) Run(ctx context.Context) error {
	_, err := c.do(ctx, toChild{Op: opRun})
	return err
}

func (c *Sandbox) Poisoned() bool { return c.poison.Load() != nil }

// state returns the error for a request made now, or nil.
func (c *Sandbox) state() error {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return sandbox.ErrClosed
	}
	if p := c.poison.Load(); p != nil {
		return p
	}
	return nil
}

// do sends one request and waits for its answer. A request whose context
// ends before it is sent returns the context's cause and poisons nothing, as
// in-process. Once it is sent, the context's end is sent after it, and a
// Load or Call that is not answered Grace later is killed. The writer is
// done with the payload by the time do returns.
func (c *Sandbox) do(ctx context.Context, f toChild, payload ...[]byte) (json.RawMessage, error) {
	if err := c.state(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	w := &waiting{ctx: ctx, reply: make(chan answer, 1)}
	c.mu.Lock()
	if c.pending == nil {
		c.mu.Unlock()
		return nil, c.state()
	}
	c.nextID++
	f.ID = c.nextID
	c.pending[f.ID] = w
	c.mu.Unlock()

	if dl, ok := ctx.Deadline(); ok {
		if f.Within = time.Until(dl); f.Within <= 0 {
			c.forget(f.ID)
			<-ctx.Done()
			return nil, context.Cause(ctx)
		}
	}
	b, err := marshalFrame(f, payload...)
	if err != nil {
		c.forget(f.ID)
		return nil, err
	}
	select {
	case c.send <- b:
	case <-ctx.Done():
		c.forget(f.ID)
		return nil, context.Cause(ctx)
	case <-c.stop:
		c.forget(f.ID)
		return nil, c.state()
	}
	stop := context.AfterFunc(ctx, func() { c.cancel(f.ID, f.Op, ctx) })
	defer stop()
	a := <-w.reply
	return a.result, a.err
}

// forget removes a request that was never sent.
func (c *Sandbox) forget(id uint64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// cancel tells the child that request id's context has ended. For a Load or
// Call it also arms a kill, Grace from now, in case the child cannot stop.
func (c *Sandbox) cancel(id uint64, op string, ctx context.Context) {
	cause := context.Cause(ctx)
	if errors.Is(cause, context.DeadlineExceeded) {
		cause = sandbox.ErrDeadline
	}
	if op != opRun {
		c.armKill(id, c.opts.Grace, &killed{cause: cause, grace: c.opts.Grace})
	}
	b, _ := marshalFrame(toChild{Op: opCancel, ID: id, Cause: cut(cause.Error())})
	select {
	case c.send <- b:
	case <-c.stop:
	}
}

// armKill kills the child after d unless request id has been answered.
func (c *Sandbox) armKill(id uint64, d time.Duration, reason error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w := c.pending[id]; w != nil {
		w.timers = append(w.timers, time.AfterFunc(d, func() { c.kill(id, reason) }))
	}
}

// kill SIGKILLs the child, unless id is not zero and that request has been
// answered. The first reason becomes the cause of the poisoned error. The
// reader answers the pending requests once the process is reaped.
func (c *Sandbox) kill(id uint64, reason error) {
	c.mu.Lock()
	if id != 0 && c.pending[id] == nil {
		c.mu.Unlock()
		return
	}
	if c.killReason == nil {
		c.killReason = reason
	}
	c.mu.Unlock()
	c.cmd.Process.Kill()
}

// Close closes the request pipe, which makes the child close its sandbox
// and exit, kills the child if it has not exited Grace later, and waits for
// the process and the goroutines. Requests in flight return ErrClosed. It is
// idempotent.
func (c *Sandbox) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		c.closeRequests()
		c.closeKill = time.AfterFunc(c.opts.Grace, func() { c.cmd.Process.Kill() })
	})
	<-c.dead
	c.closeKill.Stop()
	return nil
}

// closeRequests ends the writer and closes the request pipe, which makes the
// child exit. Closing the pipe also ends a write that is blocked because a
// process the child started holds the pipe and never reads it.
func (c *Sandbox) closeRequests() {
	c.stopOnce.Do(func() {
		close(c.stop)
		c.requests.Close()
	})
}

// write is the writer goroutine. A write error means the child is gone,
// which the reader finds out.
func (c *Sandbox) write() {
	for {
		select {
		case f := <-c.send:
			f.writeTo(c.requests)
		case <-c.stop:
			return
		}
	}
}

// read is the reader goroutine. It serves the child's frames until the
// reply pipe ends, kills a child that breaks the protocol, waits for the
// process to be reaped, and answers whatever is still pending.
func (c *Sandbox) read(r *os.File) {
	defer close(c.dead)
	if err := c.serveReplies(r); err != nil {
		c.kill(0, &protocolError{err: err})
	}
	close(c.replied)
	// The child has closed its replies. Kill it if it has not exited within
	// Grace.
	t := time.AfterFunc(c.opts.Grace, func() { c.cmd.Process.Kill() })
	<-c.exited
	t.Stop()
	c.releaseGroup()
	r.Close()
	c.finish()
}

// wait reaps the process. End of file on the reply pipe does not mean the
// child is gone, because a process it started may hold the pipe open. Once
// the child exits, the reader has Grace to read what it wrote, as
// exec.Cmd.WaitDelay gives stdout and stderr, and then the reply pipe is
// closed under it.
func (c *Sandbox) wait(r *os.File) {
	c.cmd.Wait()
	close(c.exited)
	t := time.NewTimer(c.opts.Grace)
	defer t.Stop()
	select {
	case <-c.replied:
	case <-t.C:
		r.Close()
	}
}

// serveReplies reads frames until end of file, which it returns as nil, or a
// protocol error.
func (c *Sandbox) serveReplies(r io.Reader) error {
	for {
		var f fromChild
		payload, err := readFrame(r, &f)
		if err != nil {
			if errors.Is(err, errBadFrame) {
				return err
			}
			return nil // end of file, or the child died while writing
		}
		switch {
		case f.Op == opHello:
			c.hello.Store(true)
		case f.Op == opReady && !c.isReady:
			c.isReady, c.deadline = true, f.Deadline
			c.ready <- f
		case f.Op == opStart && c.deadline > 0:
			c.armKill(f.ID, saturatingAdd(c.deadline, c.opts.Grace), &killed{cause: sandbox.ErrDeadline, grace: c.opts.Grace})
		case f.Op == opDone:
			if err := c.answer(f, payload); err != nil {
				return err
			}
		case f.Op == opLog:
			c.emit(payload)
		default:
			return fmt.Errorf("%w: unexpected %q frame", errBadFrame, f.Op)
		}
	}
}

// answer hands a done frame and its result to its request. A closed error
// means the parent closed the request pipe and the child is shutting down.
// finish answers that request once the child has exited.
func (c *Sandbox) answer(f fromChild, result json.RawMessage) error {
	if f.Err != nil && f.Err.Kind == kindClosed {
		return nil
	}
	c.mu.Lock()
	w := c.pending[f.ID]
	if w == nil {
		c.mu.Unlock()
		return fmt.Errorf("%w: an answer to request %d, which is not waiting", errBadFrame, f.ID)
	}
	ctxs := map[uint64]context.Context{}
	for e := f.Err; e != nil; e = e.Cause {
		if e.Kind == kindContext {
			if p := c.pending[e.ID]; p != nil {
				ctxs[e.ID] = p.ctx
			}
		}
	}
	delete(c.pending, f.ID)
	stopTimers(w)
	closed := c.closed
	c.mu.Unlock()

	err := decodeError(f.Err, func(id uint64) error { return callerCause(ctxs[id]) })
	if p, ok := err.(*poisoned); ok {
		if closed {
			err = sandbox.ErrClosed
		} else {
			err = c.setPoison(p)
		}
	}
	w.reply <- answer{result: result, err: err}
	return nil
}

// callerCause returns the cause of a caller's context that the child says
// has ended.
func callerCause(ctx context.Context) error {
	if ctx == nil {
		return &parentContext{}
	}
	if dl, ok := ctx.Deadline(); ok && ctx.Err() == nil && !time.Now().Before(dl) {
		<-ctx.Done() // the deadline has passed but the context's timer has not fired yet
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return &parentContext{}
}

// setPoison keeps the first poisoned error and closes the request pipe, so
// the child exits and a poisoned sandbox that is never closed holds no
// process. It returns the kept error.
func (c *Sandbox) setPoison(p *poisoned) error {
	if c.poison.CompareAndSwap(nil, p) {
		c.closeRequests()
	}
	return c.poison.Load()
}

// finish runs once the child is reaped. A child that is gone without Close
// poisons the sandbox, and every pending request gets that error, or
// ErrClosed.
func (c *Sandbox) finish() {
	c.mu.Lock()
	ex := &exited{
		reason: c.killReason,
		state:  c.cmd.ProcessState.String(),
		fatal:  c.tap.fatalLine(),
		limit:  c.limitText(),
	}
	ex.why = c.why(ex.fatal)
	if c.poison.Load() == nil && !c.closed {
		c.poison.Store(&poisoned{cause: ex})
	}
	var final error = sandbox.ErrClosed
	if p := c.poison.Load(); p != nil {
		final = p
	}
	c.exit.Store(&Exit{Reason: ex.why, Err: final, State: ex.state, Fatal: ex.fatal})
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()
	c.closeRequests()
	for _, w := range pending {
		stopTimers(w)
		w.reply <- answer{err: final}
	}
}

// why classifies the child's end, from what the parent did and what the
// child's cgroup and fd 2 report.
func (c *Sandbox) why(fatal string) Reason {
	switch {
	case c.killReason != nil:
		return Killed
	case c.end.oomKill:
		return OutOfMemory
	case c.end.pidsMax && fatal != "":
		return PidsLimit
	case c.closed:
		return Closed
	case c.poison.Load() != nil:
		return Poisoned
	case fatal != "":
		return Crashed
	}
	return Exited
}

// Done is closed once the child process has ended and been reaped, its
// cgroup is removed, and every request has its answer. Close closes it too.
func (c *Sandbox) Done() <-chan struct{} { return c.dead }

// Exit reports how the child process ended, or nil until Done is closed.
func (c *Sandbox) Exit() *Exit { return c.exit.Load() }

// releaseGroup runs on the reader goroutine once the child is reaped. It
// reads why the cgroup says the child died, then removes the cgroup, so
// none outlives Close.
func (c *Sandbox) releaseGroup() {
	if c.group == nil {
		return
	}
	c.end = c.group.ended(c.cmd.ProcessState)
	if err := c.group.remove(c.opts.Grace); err != nil {
		c.opts.Log.Warn("proc: removing the child's cgroup", "err", err)
	}
}

// limitText names the limit a memory or pids death hit.
func (c *Sandbox) limitText() string {
	switch cg := c.opts.Cgroup; {
	case cg == nil:
		return ""
	case c.end.oomKill:
		return "memory.max " + formatBytes(cg.Memory)
	default:
		return "pids.max " + strconv.FormatInt(cg.Pids, 10)
	}
}

// formatBytes writes n in the largest binary unit that divides it.
func formatBytes(n int64) string {
	for _, u := range []struct {
		shift uint
		name  string
	}{{30, "GiB"}, {20, "MiB"}, {10, "KiB"}} {
		if n >= 1<<u.shift && n%(1<<u.shift) == 0 {
			return strconv.FormatInt(n>>u.shift, 10) + " " + u.name
		}
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

// saturatingAdd adds two positive durations, so that a Limits.Deadline such
// as math.MaxInt64 means a kill that never comes, not one that is due now.
func saturatingAdd(a, b time.Duration) time.Duration {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func stopTimers(w *waiting) {
	for _, t := range w.timers {
		t.Stop()
	}
}

// emit re-emits one of the child's slog.JSONHandler records on Options.Log,
// with the child's time, level, message and attributes in their order.
func (c *Sandbox) emit(raw []byte) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return
	}
	var (
		when  time.Time
		level slog.Level
		msg   string
		attrs []slog.Attr
	)
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return
		}
		key, _ := t.(string)
		var v any
		if err := dec.Decode(&v); err != nil {
			return
		}
		s, _ := v.(string)
		switch key {
		case slog.TimeKey:
			when, _ = time.Parse(time.RFC3339Nano, s)
		case slog.LevelKey:
			level.UnmarshalText([]byte(s))
		case slog.MessageKey:
			msg = s
		default:
			attrs = append(attrs, slog.Any(key, v))
		}
	}
	h := c.opts.Log.Handler()
	if !h.Enabled(context.Background(), level) {
		return
	}
	r := slog.NewRecord(when, level, msg, 0)
	r.AddAttrs(attrs...)
	h.Handle(context.Background(), r)
}
