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
	"sync"
	"sync/atomic"
	"time"

	"github.com/JayJamieson/ajar/sandbox"
)

// child is the parent's handle on one child process. It implements
// sandbox.Sandbox. Callers hand request frames to the writer goroutine in
// the order they make them, and the reader goroutine matches the child's
// replies to the waiting requests by id.
type child struct {
	opts Options
	cmd  *exec.Cmd
	tap  *stderrTap

	send     chan frame    // frames to the writer goroutine, which owns the request pipe
	stop     chan struct{} // closed to end the writer, which closes the request pipe so the child exits
	stopOnce sync.Once

	hello atomic.Bool    // the child called Main
	ready chan fromChild // the ready frame, once

	closing   chan struct{} // closed by Close
	closeOnce sync.Once
	closeKill *time.Timer
	replied   chan struct{} // closed when the reader has stopped reading replies
	exited    chan struct{} // closed when the process has been reaped
	dead      chan struct{} // closed once the process is reaped and every request has its answer

	poison atomic.Pointer[poisoned] // set once: a poisoned reply, or the child's death

	mu         sync.Mutex
	nextID     uint64
	pending    map[uint64]*waiting // sent, or about to be, and not answered; nil once the child is gone
	closed     bool                // Close was called
	killReason error               // why the parent killed the child, if it did

	// Owned by the reader goroutine.
	deadline time.Duration // the child's Limits.Deadline, from its ready frame
	isReady  bool
}

// waiting is one request in flight.
type waiting struct {
	ctx    context.Context
	reply  chan answer   // buffered; whoever removes the request from pending sends once
	timers []*time.Timer // kill the child if it misses a deadline by Grace
}

type answer struct {
	result json.RawMessage
	err    error
}

var _ sandbox.Sandbox = (*child)(nil)

// start starts the child, with argv0 as its os.Args[0], and waits for its
// ready frame.
func start(ctx context.Context, opts Options, argv0 string) (sandbox.Sandbox, error) {
	init, err := marshalFrame(toChild{
		Op:          opInit,
		Name:        opts.Name,
		MemoryLimit: opts.MemoryLimit,
		Grace:       opts.Grace,
		LogLevel:    minLevel(opts.Log),
	}, opts.Params)
	if err != nil {
		return nil, err
	}
	reqR, reqW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	repR, repW, err := os.Pipe()
	if err != nil {
		reqR.Close()
		reqW.Close()
		return nil, err
	}
	c := &child{
		opts:    opts,
		tap:     newStderrTap(opts.Stderr),
		send:    make(chan frame),
		stop:    make(chan struct{}),
		ready:   make(chan fromChild, 1),
		closing: make(chan struct{}),
		replied: make(chan struct{}),
		exited:  make(chan struct{}),
		dead:    make(chan struct{}),
		pending: map[uint64]*waiting{},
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
	err = c.cmd.Start()
	reqR.Close()
	repW.Close()
	if err != nil {
		reqW.Close()
		repR.Close()
		return nil, fmt.Errorf("proc: starting %s: %w", opts.Path, err)
	}
	go c.write(reqW)
	go c.read(reqW, repR)
	go c.wait(repR)
	// A program that does not call Main, such as one whose main starts
	// serving first, must not hold New, or outlive the parent, for good.
	noMain := time.AfterFunc(helloWithin, func() {
		if !c.hello.Load() {
			c.kill(0, errNoHello)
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
		return c.started(f)
	case <-c.dead:
		select {
		case f := <-c.ready:
			return c.started(f)
		default:
		}
		ex := c.poison.Load().cause
		if !c.hello.Load() {
			return nil, fmt.Errorf("%w, before it called proc.Main; the program must call proc.Main first in main (or TestMain)", ex)
		}
		return nil, fmt.Errorf("%w, while it was building its sandbox", ex)
	case <-ctx.Done():
		c.cmd.Process.Kill()
		<-c.dead
		if !c.hello.Load() {
			return nil, fmt.Errorf("proc: ctx ended before the child called proc.Main: %w", context.Cause(ctx))
		}
		return nil, fmt.Errorf("proc: ctx ended while the child was building its sandbox: %w", context.Cause(ctx))
	}
}

// helloWithin bounds the time from starting a child to its Main's first
// frame, whatever New's context allows. It is 12 times the slowest whole
// start measured: 250 ms for each of 16 children started at once under
// -race, Builder and sandbox included.
const helloWithin = 3 * time.Second

var errNoHello = fmt.Errorf("proc: the child process was killed %v after it started", helloWithin)

// started finishes start once the ready frame has come.
func (c *child) started(f fromChild) (sandbox.Sandbox, error) {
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

func (c *child) Load(ctx context.Context, entry string) error {
	_, err := c.do(ctx, toChild{Op: opLoad, Entry: entry})
	return err
}

// Call sends each argument's JSON text verbatim, so an argument that is not
// JSON fails in the child's JSON.parse as it does in-process.
func (c *child) Call(ctx context.Context, fn string, args ...json.RawMessage) (json.RawMessage, error) {
	sizes := make([]int, len(args))
	payload := make([][]byte, len(args))
	for i, a := range args {
		sizes[i], payload[i] = len(a), a
	}
	return c.do(ctx, toChild{Op: opCall, Fn: fn, Args: sizes}, payload...)
}

func (c *child) Run(ctx context.Context) error {
	_, err := c.do(ctx, toChild{Op: opRun})
	return err
}

func (c *child) Poisoned() bool { return c.poison.Load() != nil }

// state returns the error for a request made now, or nil.
func (c *child) state() error {
	select {
	case <-c.closing:
		return sandbox.ErrClosed
	default:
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
func (c *child) do(ctx context.Context, f toChild, payload ...[]byte) (json.RawMessage, error) {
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
func (c *child) forget(id uint64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// cancel tells the child that request id's context has ended. For a Load or
// Call it also arms a kill, Grace from now, in case the child cannot stop.
func (c *child) cancel(id uint64, op string, ctx context.Context) {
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
func (c *child) armKill(id uint64, d time.Duration, reason error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w := c.pending[id]; w != nil {
		w.timers = append(w.timers, time.AfterFunc(d, func() { c.kill(id, reason) }))
	}
}

// kill SIGKILLs the child, unless id is not zero and that request has been
// answered. The first reason becomes the cause of the poisoned error. The
// reader answers the pending requests once the process is reaped.
func (c *child) kill(id uint64, reason error) {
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
func (c *child) Close() error {
	c.closeOnce.Do(func() {
		// closed and closing change together, so a request that finds the
		// child gone without a poison, because Close was called, sees
		// ErrClosed.
		c.mu.Lock()
		c.closed = true
		close(c.closing)
		c.mu.Unlock()
		c.stopWriting()
		c.closeKill = time.AfterFunc(c.opts.Grace, func() { c.cmd.Process.Kill() })
	})
	<-c.dead
	c.closeKill.Stop()
	return nil
}

func (c *child) stopWriting() { c.stopOnce.Do(func() { close(c.stop) }) }

// write is the writer goroutine. A write error means the child is gone,
// which the reader finds out.
func (c *child) write(w *os.File) {
	defer w.Close()
	for {
		select {
		case f := <-c.send:
			f.writeTo(w)
		case <-c.stop:
			return
		}
	}
}

// read is the reader goroutine. It serves the child's frames until the
// reply pipe ends, kills a child that breaks the protocol, waits for the
// process to be reaped, and answers whatever is still pending.
func (c *child) read(w, r *os.File) {
	defer close(c.dead)
	if err := c.serveReplies(r); err != nil {
		c.kill(0, &protocolError{err: err})
	}
	close(c.replied)
	// The child has closed its replies: it is exiting, or about to be
	// killed. Give it Grace to finish.
	t := time.AfterFunc(c.opts.Grace, func() { c.cmd.Process.Kill() })
	<-c.exited
	t.Stop()
	r.Close()
	// A process the child started may hold the request pipe and never read
	// it, so a write to it can block for good.
	w.Close()
	c.finish()
}

// wait reaps the process. End of file on the reply pipe is not enough to
// tell that the child is gone, because a process the child started may
// hold the pipe open. Once the child has exited, the frames it wrote have
// Grace to be read, as exec.Cmd.WaitDelay gives stdout and stderr, and then
// the reply pipe is closed under the reader.
func (c *child) wait(r *os.File) {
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
func (c *child) serveReplies(r io.Reader) error {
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
// means the child is shutting down, because the parent closed the request
// pipe; finish answers that request once the child has exited.
func (c *child) answer(f fromChild, result json.RawMessage) error {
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
		<-ctx.Done() // its deadline has passed; the context's timer is about to fire
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return &parentContext{}
}

// setPoison keeps the first poisoned error and closes the request pipe, so
// the child exits and a poisoned sandbox that is never closed holds no
// process. It returns the kept error.
func (c *child) setPoison(p *poisoned) error {
	if c.poison.CompareAndSwap(nil, p) {
		c.stopWriting()
	}
	return c.poison.Load()
}

// finish runs once the child is reaped. A child that is gone without Close
// poisons the sandbox, and every pending request gets that error, or
// ErrClosed.
func (c *child) finish() {
	c.mu.Lock()
	if c.poison.Load() == nil && !c.closed {
		fatal := c.tap.fatalLine()
		c.poison.Store(&poisoned{cause: &exited{
			reason: c.killReason,
			state:  c.cmd.ProcessState.String(),
			fatal:  fatal,
			memory: c.killReason == nil && c.opts.MemoryLimit > 0 && outOfMemory(fatal),
		}})
	}
	var final error = sandbox.ErrClosed
	if p := c.poison.Load(); p != nil {
		final = p
	}
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()
	c.stopWriting()
	for _, w := range pending {
		stopTimers(w)
		w.reply <- answer{err: final}
	}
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
func (c *child) emit(raw []byte) {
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
