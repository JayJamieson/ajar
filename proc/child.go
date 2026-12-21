// SPDX-License-Identifier: MIT

package proc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/JayJamieson/ajar/sandbox"
)

// server is the child's side. Its reader takes the parent's frames, its
// dispatcher serves Load and Call one at a time in arrival order and starts
// each Run on its own goroutine, and replies go out under one write lock.
type server struct {
	sb       sandbox.Sandbox
	deadline time.Duration // Limits.Deadline: when set, the dispatcher sends a start frame before each Load and Call

	wmu sync.Mutex
	out io.Writer

	mu      sync.Mutex
	jobs    map[uint64]*job // received and not answered
	queue   []*job          // not yet taken by the dispatcher, in arrival order
	closing bool
	wake    chan struct{}
	runs    sync.WaitGroup
	running atomic.Int32 // Runs in flight
}

// job is one request in the child.
type job struct {
	f       toChild
	args    []json.RawMessage // a call's arguments
	ctx     context.Context   // ended with *parentContext when the parent's context ends
	cancel  context.CancelCauseFunc
	release func()
	queued  bool
}

// serveChild is Main in a child: it returns the exit code.
func serveChild(build Builder) int {
	// A terminal's Ctrl-C, or a signal to the parent's process group, must
	// leave the parent to shut down its sandboxes as it chooses. The child
	// ends when its request pipe does, or on SIGKILL. Catching the signals,
	// rather than ignoring them, leaves the defaults to processes the
	// child starts.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	// Processes the child starts must not inherit the pipes: one that holds
	// the reply pipe hides the child's death from the parent.
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	in, out := os.NewFile(3, "proc requests"), os.NewFile(4, "proc replies")
	var ini toChild
	params, err := readFrame(in, &ini)
	if err != nil || ini.Op != opInit {
		fmt.Fprintf(os.Stderr, "proc: %s is set, but no init frame came on fd 3 (%v); only proc.New should start this program with it\n", childEnv, err)
		return 2
	}
	s := &server{out: out, jobs: map[uint64]*job{}, wake: make(chan struct{}, 1)}
	s.send(fromChild{Op: opHello})
	grace := ini.Grace
	if grace <= 0 {
		grace = time.Second
	}
	if err := applyMemoryLimit(ini.MemoryLimit); err != nil {
		s.send(fromChild{Op: opReady, Err: encodeError(err)})
		return 1
	}
	cfg, err := callBuilder(build, params)
	if err == nil {
		if cfg.Name == "" {
			cfg.Name = ini.Name
		}
		if cfg.Name == "" {
			cfg.Name = fmt.Sprintf("proc-%d", os.Getpid())
		}
		if cfg.Log == nil {
			cfg.Log = slog.New(cutText{slog.NewJSONHandler(logFrames{s}, &slog.HandlerOptions{Level: ini.LogLevel})})
		}
		s.sb, err = sandbox.New(cfg)
	}
	if err != nil {
		s.send(fromChild{Op: opReady, Err: encodeError(err)})
		return 1
	}
	s.deadline = cfg.Limits.Deadline
	s.send(fromChild{Op: opReady, Deadline: s.deadline})

	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		s.dispatch()
	}()
	s.read(in)

	// End of file: the parent closed the sandbox, or died. Nothing must keep
	// this process alive past Grace, even a VM stuck in Go code.
	time.AfterFunc(grace, func() { os.Exit(1) })
	s.mu.Lock()
	s.closing = true
	queued := s.queue
	s.queue = nil
	for _, j := range queued {
		j.queued = false
	}
	s.mu.Unlock()
	s.signal()
	for _, j := range queued {
		s.answer(j, nil, sandbox.ErrClosed)
	}
	s.sb.Close()
	<-dispatched
	s.runs.Wait()
	return 0
}

// callBuilder calls the consumer's Builder, turning a panic into an error
// the parent can report.
func callBuilder(build Builder, params json.RawMessage) (cfg sandbox.Config, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("proc: the Builder panicked: %v", p)
		}
	}()
	return build(params)
}

// read takes the parent's frames until end of file.
func (s *server) read(in io.Reader) {
	for {
		var f toChild
		payload, err := readFrame(in, &f)
		if err != nil {
			return
		}
		switch f.Op {
		case opLoad, opRun:
			s.enqueue(f, nil)
		case opCall:
			args := make([]json.RawMessage, len(f.Args))
			for i, n := range f.Args {
				if n < 0 || n > len(payload) {
					return
				}
				args[i], payload = json.RawMessage(payload[:n:n]), payload[n:]
			}
			s.enqueue(f, args)
		case opCancel:
			s.mu.Lock()
			j := s.jobs[f.ID]
			s.mu.Unlock()
			if j != nil {
				j.cancel(&parentContext{id: f.ID})
			}
		}
	}
}

// enqueue queues a request for the dispatcher. Its context ends when the
// parent sends cancel or Within passes. If that happens while it is still
// queued, it is answered at once and never run, as a request whose context
// ends while it waits for the owner goroutine is in-process.
func (s *server) enqueue(f toChild, args []json.RawMessage) {
	j := &job{f: f, args: args, queued: true}
	ctx, cancel := context.WithCancelCause(context.Background())
	stopDeadline := context.CancelFunc(func() {})
	if f.Within > 0 {
		ctx, stopDeadline = context.WithDeadlineCause(ctx, time.Now().Add(f.Within), &parentContext{id: f.ID})
	}
	j.ctx, j.cancel = ctx, cancel
	stopWatch := context.AfterFunc(ctx, func() { s.dropQueued(j) })
	j.release = func() {
		stopWatch()
		stopDeadline()
		cancel(nil)
	}
	s.mu.Lock()
	s.jobs[f.ID] = j
	s.queue = append(s.queue, j)
	s.mu.Unlock()
	s.signal()
}

func (s *server) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// dropQueued answers a job whose context ended before the dispatcher took it.
func (s *server) dropQueued(j *job) {
	s.mu.Lock()
	if !j.queued {
		s.mu.Unlock()
		return
	}
	j.queued = false
	s.queue = slices.DeleteFunc(s.queue, func(q *job) bool { return q == j })
	s.mu.Unlock()
	s.answer(j, nil, context.Cause(j.ctx))
}

// next takes the next queued job, or returns nil once the child is closing.
func (s *server) next() *job {
	for {
		s.mu.Lock()
		if s.closing {
			s.mu.Unlock()
			return nil
		}
		if len(s.queue) > 0 {
			j := s.queue[0]
			s.queue = s.queue[1:]
			j.queued = false
			s.mu.Unlock()
			return j
		}
		s.mu.Unlock()
		<-s.wake
	}
}

// dispatch is the dispatcher goroutine.
func (s *server) dispatch() {
	for j := s.next(); j != nil; j = s.next() {
		switch j.f.Op {
		case opRun:
			s.running.Add(1)
			s.runs.Go(func() {
				err := s.sb.Run(j.ctx)
				s.running.Add(-1)
				s.answer(j, nil, err)
			})
		case opLoad:
			s.started(j)
			s.answer(j, nil, s.sb.Load(j.ctx, j.f.Entry))
		case opCall:
			s.started(j)
			res, err := s.sb.Call(j.ctx, j.f.Fn, j.args...)
			s.answer(j, res, err)
		}
	}
}

// started tells the parent that a Load or Call has left the queue, when the
// sandbox has a Limits.Deadline, so the parent can kill a child that misses
// it by Grace. While a Run is in flight it does not: the request now waits
// in the sandbox for Run's current event, and its deadline starts only when
// that ends.
func (s *server) started(j *job) {
	if s.deadline > 0 && s.running.Load() == 0 {
		s.send(fromChild{Op: opStart, ID: j.f.ID})
	}
}

// answer sends a job's done frame. A result too big for a frame is answered
// with an error instead, and the sandbox stays usable.
func (s *server) answer(j *job, res json.RawMessage, err error) {
	s.mu.Lock()
	delete(s.jobs, j.f.ID)
	s.mu.Unlock()
	j.release()
	serr := s.send(fromChild{Op: opDone, ID: j.f.ID, Err: encodeError(err)}, res)
	if _, ok := errors.AsType[*frameSizeError](serr); ok {
		s.send(fromChild{Op: opDone, ID: j.f.ID, Err: encodeError(fmt.Errorf("proc: the result is too big to return: %w", serr))})
	}
}

// send writes one frame to the parent. A write error means the parent has
// gone, which the reader finds out as end of file.
func (s *server) send(f fromChild, payload ...[]byte) error {
	b, err := marshalFrame(f, payload...)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	b.writeTo(s.out)
	return nil
}

// logFrames sends each slog.JSONHandler record as a log frame. A record too
// big for a frame is dropped.
type logFrames struct{ s *server }

func (l logFrames) Write(p []byte) (int, error) {
	l.s.send(fromChild{Op: opLog}, p)
	return len(p), nil
}

// maxText is how much of a log message or attribute crosses from the child.
// A script decides how long they are, and each costs the parent several
// copies of itself as it is decoded and handled.
const maxText = 64 << 10

// cut returns s, cut to maxText bytes at a UTF-8 boundary with a note of how
// much was cut.
func cut(s string) string {
	if len(s) <= maxText {
		return s
	}
	i := maxText
	for !utf8.RuneStart(s[i]) {
		i--
	}
	return fmt.Sprintf("%s… [%d bytes cut]", s[:i], len(s)-i)
}

// cutText cuts a record's message, and the text of its string and error
// attributes, to maxText.
type cutText struct{ slog.Handler }

func (h cutText) Handle(ctx context.Context, r slog.Record) error {
	c := slog.NewRecord(r.Time, r.Level, cut(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		c.AddAttrs(cutAttr(a))
		return true
	})
	return h.Handler.Handle(ctx, c)
}

func (h cutText) WithAttrs(attrs []slog.Attr) slog.Handler {
	return cutText{h.Handler.WithAttrs(cutAttrs(attrs))}
}

func (h cutText) WithGroup(name string) slog.Handler {
	return cutText{h.Handler.WithGroup(name)}
}

func cutAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		v = slog.StringValue(cut(v.String()))
	case slog.KindGroup:
		v = slog.GroupValue(cutAttrs(v.Group())...)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			if text := err.Error(); len(text) > maxText {
				v = slog.StringValue(cut(text))
			}
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}

func cutAttrs(attrs []slog.Attr) []slog.Attr {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = cutAttr(a)
	}
	return out
}
