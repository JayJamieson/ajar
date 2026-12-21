// SPDX-License-Identifier: MIT

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/JayJamieson/ajar/limits"
	"github.com/hajimehoshi/ekuma"
)

// request is one Sandbox method call queued for the owner goroutine.
type request struct {
	ctx  context.Context
	run  func(ctx context.Context) error
	err  error
	done chan struct{}
}

// do queues run for the owner goroutine and waits for it.
func (s *sandbox) do(ctx context.Context, run func(ctx context.Context) error) error {
	if err := s.state(); err != nil {
		return err
	}
	r := &request{ctx: ctx, run: run, done: make(chan struct{})}
	select {
	case s.reqs <- r:
	case <-s.closing:
		return ErrClosed
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	// The owner always finishes a request it has received, because Close
	// cancels the request's context before waiting for the owner to exit.
	<-r.done
	return r.err
}

// own is the owner goroutine.
func (s *sandbox) own(ready chan<- error) {
	defer close(s.exited)
	defer s.release()
	if err := s.setup(); err != nil {
		ready <- err
		return
	}
	ready <- nil
	for {
		select {
		case r := <-s.reqs:
			s.handle(r)
		case <-s.closing:
			return
		}
	}
}

// handle runs r on the owner goroutine. A panic, from a host function or from
// Ekuma, poisons the sandbox.
func (s *sandbox) handle(r *request) {
	defer close(r.done)
	if err := s.state(); err != nil {
		r.err = err
		return
	}
	if r.ctx.Err() != nil {
		r.err = context.Cause(r.ctx)
		return
	}
	defer func() {
		if p := recover(); p != nil {
			r.err = s.poison(fmt.Errorf("panic: %v", p))
		}
	}()
	r.err = r.run(r.ctx)
}

// release drops everything the VM holds once the owner goroutine is done.
func (s *sandbox) release() {
	s.runCleanups()
	s.vm = nil
	s.jsonParse, s.jsonStr, s.entry = ekuma.Value{}, ekuma.Value{}, ekuma.Value{}
	clear(s.modules)
	clear(s.hostModules)
	s.timers = nil
	clear(s.timerByID)
	s.awaiting, s.rejections = nil, nil
	clear(s.waits)
}

// state returns the error for a request made now, or nil.
func (s *sandbox) state() error {
	select {
	case <-s.closing:
		return ErrClosed
	default:
	}
	if pe := s.poisonErr.Load(); pe != nil {
		return pe
	}
	return nil
}

func (s *sandbox) closed() bool {
	select {
	case <-s.closing:
		return true
	default:
		return false
	}
}

// poison marks the sandbox unusable, cancels its pending Go work and returns
// the poisoned error. Only the first cause is kept.
func (s *sandbox) poison(cause error) error {
	if s.poisonErr.CompareAndSwap(nil, &poisonedError{cause: cause}) {
		pe := s.poisonErr.Load()
		s.endLife(pe)
		s.log.Warn("sandbox poisoned", "cause", cause)
		// Timers and module records belong to the dead VM; drop them now so a
		// poisoned sandbox that is never closed holds nothing.
		s.timers = nil
		clear(s.timerByID)
		s.runCleanups()
	}
	return s.poisonErr.Load()
}

// runCleanups runs the Host.Cleanup functions, newest first, once.
func (s *sandbox) runCleanups() {
	fs := s.cleanups
	s.cleanups = nil
	for i := len(fs) - 1; i >= 0; i-- {
		func() {
			defer func() {
				if p := recover(); p != nil {
					s.log.Error("panic in a sandbox cleanup", "panic", fmt.Sprint(p))
				}
			}()
			fs[i]()
		}()
	}
}

// callContext derives the context of a Load or Call: ctx, ended by Close or
// poisoning, with limits.Call.Deadline starting now and a fresh limits.Budget.
func (s *sandbox) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := s.runContext(limits.NewContext(ctx, limits.NewBudget(s.cfg.Limits)))
	if d := s.cfg.Limits.Deadline; d > 0 {
		var cancelT context.CancelFunc
		ctx, cancelT = context.WithDeadlineCause(ctx, time.Now().Add(d), ErrDeadline)
		return ctx, func() { cancelT(); cancel() }
	}
	return ctx, cancel
}

// runContext derives the context of Run: ctx, ended by Close or poisoning.
func (s *sandbox) runContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(s.life, func() { cancel(context.Cause(s.life)) })
	return ctx, func() { stop(); cancel(nil) }
}

// stopped returns the error for an operation that ended because ctx did.
// Stopping a Load or Call poisons the sandbox even if no JavaScript was
// running, because its promise is left half-finished in the VM.
func (s *sandbox) stopped(ctx context.Context) error {
	if s.closed() {
		return ErrClosed
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, context.DeadlineExceeded) {
		cause = ErrDeadline
	}
	return s.poison(cause)
}

// jsErr classifies an error from an Ekuma operation. A JavaScript exception
// becomes a *ScriptError and leaves the VM usable. A stopped context or an
// internal engine failure leaves the VM unusable and poisons the sandbox.
func (s *sandbox) jsErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if se, ok := errors.AsType[*ekuma.ScriptError](err); ok {
		return s.scriptError(ctx, se)
	}
	if syn, ok := errors.AsType[*ekuma.SyntaxError](err); ok {
		return &ScriptError{Name: "SyntaxError", Message: syn.Message, Stack: syn.Error()}
	}
	if ctx.Err() != nil {
		return s.stopped(ctx)
	}
	if _, ok := errors.AsType[*ekuma.InternalError](err); ok {
		return s.poison(err)
	}
	return err
}

// scriptError converts a thrown value, reading name, message and stack from an
// object. Reading them can run getters; if ctx stops one, the sandbox is
// poisoned.
func (s *sandbox) scriptError(ctx context.Context, se *ekuma.ScriptError) error {
	v := se.Value
	if t := v.Type(); t != ekuma.TypeObject && t != ekuma.TypeFunction {
		return &ScriptError{Message: se.Error()}
	}
	str := func(key string) string {
		x, err := v.Get(ctx, key)
		if err != nil || x.Type() != ekuma.TypeString {
			return ""
		}
		return x.String()
	}
	out := &ScriptError{Name: str("name"), Message: str("message"), Stack: str("stack")}
	if ctx.Err() != nil {
		return s.stopped(ctx)
	}
	if out.Name == "" && out.Message == "" && out.Stack == "" {
		out.Message = se.Error()
	}
	return out
}

// uncaught reports an exception nothing in JavaScript caught: a throwing timer
// callback or an unhandled rejection. While Run is active, the first one ends
// Run.
func (s *sandbox) uncaught(err error, what string) {
	s.log.Error("uncaught "+what, "error", err.Error())
	if s.running && s.runErr == nil {
		s.runErr = err
	}
}
