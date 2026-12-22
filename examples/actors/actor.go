// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// ErrClosed reports a message sent to, or interrupted by, a closed System.
var ErrClosed = errors.New("actors: system closed")

// Config is what every object's sandbox is built from.
type Config struct {
	Store       Store
	Clock       clock.Clock // alarms and Date, clock.Real() when nil
	Source      source.Source
	Entry       string        // the module whose exports are the object's methods
	CallTimeout time.Duration // per message, so a runaway method poisons only its own object
	Log         *slog.Logger
}

// System runs one actor per object id. An actor is created by the first
// message to its id and lives until Close.
type System struct {
	cfg    Config
	ctx    context.Context // every sandbox call runs under it, and Close cancels it
	cancel context.CancelFunc
	wake   chan struct{} // an alarm changed, so the ticker re-reads the store
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	actors map[string]*actor
}

type message struct {
	method string
	args   []json.RawMessage
	reply  chan result // nil for alarms, which nobody waits for
}

type result struct {
	out json.RawMessage
	err error
}

// mailboxSize bounds how far senders can run ahead of a busy object.
const mailboxSize = 16

func NewSystem(cfg Config) *System {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &System{cfg: cfg, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), actors: map[string]*actor{}}
	s.wg.Add(1)
	go s.tick()
	return s
}

// Send runs method on object id with args and returns the JSON of its result.
// Messages to one id run one at a time, in the order they arrive. ctx bounds
// only the wait: once queued, a message runs under the object's CallTimeout.
func (s *System) Send(ctx context.Context, id, method string, args ...json.RawMessage) (json.RawMessage, error) {
	reply := make(chan result, 1)
	if err := s.post(ctx, id, message{method: method, args: args, reply: reply}); err != nil {
		return nil, err
	}
	select {
	case r := <-reply:
		return r.out, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, ErrClosed
	}
}

// Close stops every actor and the alarm ticker, interrupting running
// messages, and closes every sandbox. It is idempotent.
func (s *System) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
	return nil
}

func (s *System) post(ctx context.Context, id string, m message) error {
	a, err := s.actor(id)
	if err != nil {
		return err
	}
	select {
	case a.mail <- m:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return ErrClosed
	}
}

func (s *System) actor(id string) (*actor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	a := s.actors[id]
	if a == nil {
		a = &actor{id: id, sys: s, mail: make(chan message, mailboxSize)}
		s.actors[id] = a
		s.wg.Add(1)
		go a.run()
	}
	return a, nil
}

// tick sends "alarm" to each object whose stored alarm time has passed. It
// sleeps on a clock timer until the earliest alarm, and wakes early when an
// alarm is set or deleted. An alarm leaves the store when it is delivered, so
// one still queued at Close is lost. A system that needs every alarm would
// delete it only after alarm() succeeds.
func (s *System) tick() {
	defer s.wg.Done()
	for {
		var fire <-chan time.Time
		next, ok, err := s.dueAndNext()
		if err != nil && s.ctx.Err() == nil {
			s.cfg.Log.Error("alarm ticker", "err", err)
			next, ok = s.cfg.Clock.Now().Add(time.Second), true
		}
		var t clock.Timer
		if ok {
			t = s.cfg.Clock.NewTimer(next.Sub(s.cfg.Clock.Now()))
			fire = t.C()
		}
		select {
		case <-fire:
		case <-s.wake:
		case <-s.ctx.Done():
		}
		if t != nil {
			t.Stop()
		}
		if s.ctx.Err() != nil {
			return
		}
	}
}

// dueAndNext delivers the alarms that are due and returns when the next is.
func (s *System) dueAndNext() (time.Time, bool, error) {
	ids, err := s.cfg.Store.TakeDue(s.cfg.Clock.Now())
	if err != nil {
		return time.Time{}, false, err
	}
	for _, id := range ids {
		if err := s.post(s.ctx, id, message{method: "alarm"}); err != nil {
			return time.Time{}, false, err
		}
	}
	return s.cfg.Store.NextAlarm()
}

func (s *System) alarmChanged() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

type keyArg struct {
	Key string `json:"key"`
}

type putArg struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type alarmArg struct {
	DelayMs int64 `json:"delayMs"`
}

// storage is the app:storage module for one object: every function reads and
// writes only that object's keys and alarm.
func (s *System) storage(id string) *host.Module {
	st := s.cfg.Store
	return host.NewModule("app:storage").
		Func("get", host.Fn(func(_ context.Context, a keyArg) (json.RawMessage, error) {
			v, _, err := st.Get(id, a.Key)
			return v, err
		})).
		Func("put", host.Fn(func(_ context.Context, a putArg) (struct{}, error) {
			return struct{}{}, st.Put(id, a.Key, a.Value)
		})).
		Func("remove", host.Fn(func(_ context.Context, a keyArg) (bool, error) {
			return st.Remove(id, a.Key)
		})).
		Func("setAlarm", host.Fn(func(_ context.Context, a alarmArg) (struct{}, error) {
			err := st.SetAlarm(id, s.cfg.Clock.Now().Add(time.Duration(a.DelayMs)*time.Millisecond))
			s.alarmChanged()
			return struct{}{}, err
		})).
		Func("deleteAlarm", host.Fn(func(_ context.Context, _ struct{}) (struct{}, error) {
			err := st.DeleteAlarm(id)
			s.alarmChanged()
			return struct{}{}, err
		}))
}

// actor owns one object's sandbox and runs its mailbox one message at a time.
type actor struct {
	id   string
	sys  *System
	mail chan message
	sb   sandbox.Sandbox // only run touches it, and nil means the next message builds it
}

func (a *actor) run() {
	defer a.sys.wg.Done()
	defer a.closeSandbox()
	for {
		select {
		case m := <-a.mail:
			r := a.handle(m)
			if m.reply != nil {
				m.reply <- r
			} else if r.err != nil {
				a.sys.cfg.Log.Error("alarm failed", "object", a.id, "err", r.err)
			}
		case <-a.sys.ctx.Done():
			return
		}
	}
}

func (a *actor) handle(m message) result {
	if a.sb == nil {
		sb, err := a.sys.newSandbox(a.id)
		if err != nil {
			return result{err: err}
		}
		a.sb = sb
	}
	out, err := a.sb.Call(a.sys.ctx, m.method, m.args...)
	if a.sb.Poisoned() {
		// The object's durable state is in the store, so the next message
		// only has to rebuild the sandbox.
		a.closeSandbox()
	}
	return result{out, err}
}

func (a *actor) closeSandbox() {
	if a.sb != nil {
		a.sb.Close()
		a.sb = nil
	}
}

func (s *System) newSandbox(id string) (sandbox.Sandbox, error) {
	sb, err := sandbox.New(sandbox.Config{
		Clock:       s.cfg.Clock,
		Source:      s.cfg.Source,
		Globals:     []sandbox.Installer{platform.Core(), s.storage(id)},
		CallTimeout: s.cfg.CallTimeout,
		Log:         s.cfg.Log,
		Name:        id,
	})
	if err != nil {
		return nil, err
	}
	if err := sb.Load(s.ctx, s.cfg.Entry); err != nil {
		sb.Close()
		return nil, err
	}
	return sb, nil
}
