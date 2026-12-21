// SPDX-License-Identifier: MIT

// Package sandbox runs JavaScript modules in one Ekuma VM owned by one
// goroutine, with an event loop for timers and Go-completed promises.
//
// Every Sandbox method is safe to call from any goroutine. The owner goroutine
// runs requests one at a time in FIFO order. A call that is stopped by its
// deadline or context, or by a host panic or engine failure, poisons the
// sandbox: Poisoned reports true and every later request fails fast with an
// error matching ErrPoisoned. Build a replacement from the same Config.
//
// Timers run only while a Load, Call or Run is active. A Call fires the timers
// that are due before invoking its function, and again once its result settles.
package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"sync"
	"sync/atomic"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// Config configures a sandbox. The zero value is usable but has no Source, so
// Load fails until one is set.
type Config struct {
	Clock   clock.Clock   // Date and timers; nil means clock.Real()
	Rand    io.Reader     // Math.random; nil means crypto/rand. If it also implements rand.Source (math/rand/v2) it is used directly.
	Source  source.Source // resolves the entry module and its imports
	Globals []Installer   // run in order on the fresh VM; the sandbox installs nothing else (see platform.Core)
	Limits  limits.Call
	Log     *slog.Logger // console output; nil means slog.Default()
	Cache   *Cache       // compiled modules; nil means the process-wide cache
	Name    string       // value of the "sandbox" attribute on console records; empty means an assigned id
}

// Sandbox owns one VM. See the package documentation for its rules.
type Sandbox interface {
	// Load compiles (cached) and evaluates the entry module, and waits for its
	// evaluation, including top-level await, to finish.
	Load(ctx context.Context, entry string) error
	// Call invokes a function exported by the entry module with arguments
	// decoded from JSON, awaits its promise, and returns the JSON of the
	// settled value. undefined becomes null.
	Call(ctx context.Context, fn string, args ...json.RawMessage) (json.RawMessage, error)
	// Run drives the event loop until no timer or Go operation is pending,
	// except Host.GoWait work that only the sandbox's own JavaScript could
	// end, or until ctx ends. Requests made while Run is active are served between events.
	// An uncaught exception in a timer or an unhandled rejection ends Run with
	// that error.
	Run(ctx context.Context) error
	// Poisoned reports that the VM can no longer run JavaScript.
	Poisoned() bool
	// Close cancels pending work and releases everything the sandbox owns,
	// waiting for its goroutine to exit. It is idempotent. It must not be
	// called from a host function running in the sandbox.
	Close() error
}

var (
	// ErrDeadline reports that a call ran past limits.Call.Deadline or its
	// context's deadline. The sandbox is poisoned afterwards.
	ErrDeadline = errors.New("sandbox: deadline exceeded")
	// ErrPoisoned matches every error from a poisoned sandbox, including the
	// one from the call that poisoned it.
	ErrPoisoned = errors.New("sandbox: poisoned")
	// ErrClosed reports a request made to, or interrupted by, Close.
	ErrClosed = errors.New("sandbox: closed")
	// ErrStalled reports that a Call or Load is waiting on a promise that
	// nothing left in the sandbox can settle: no timer is pending, and every
	// Go operation in flight is a Host.GoWait that only this sandbox's
	// JavaScript could end. The sandbox stays usable.
	ErrStalled = errors.New("sandbox: promise can never settle")
)

// ScriptError is a JavaScript exception that reached Go.
type ScriptError struct {
	Name    string // the error's name, such as "TypeError"; empty for a thrown non-object
	Message string
	Stack   string // the stack trace with the name and message on its first line, when available
}

func (e *ScriptError) Error() string {
	switch {
	case e.Stack != "":
		return e.Stack
	case e.Name == "":
		return e.Message
	default:
		return e.Name + ": " + e.Message
	}
}

// poisonedError is the error of a poisoned sandbox. It matches ErrPoisoned and
// unwraps to the cause, such as ErrDeadline.
type poisonedError struct{ cause error }

func (e *poisonedError) Error() string        { return "sandbox: poisoned: " + e.cause.Error() }
func (e *poisonedError) Is(target error) bool { return target == ErrPoisoned }
func (e *poisonedError) Unwrap() error        { return e.cause }

var nextID atomic.Uint64

// New builds a sandbox: a fresh VM, with cfg.Globals installed in order,
// owned by a new goroutine. Without installers the VM has only the
// ECMAScript built-ins: no console and no timers.
func New(cfg Config) (Sandbox, error) {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Reader
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Cache == nil {
		cfg.Cache = defaultCache
	}
	if cfg.Name == "" {
		cfg.Name = fmt.Sprintf("sandbox-%d", nextID.Add(1))
	}
	s := &sandbox{
		cfg:         cfg,
		log:         cfg.Log.With("sandbox", cfg.Name),
		reqs:        make(chan *request),
		closing:     make(chan struct{}),
		exited:      make(chan struct{}),
		completions: make(chan completion),
		modules:     map[string]*ekuma.Module{},
		hostModules: map[string]*ekuma.Module{},
		timerByID:   map[int]*timer{},
		waits:       map[uint64]func() bool{},
	}
	s.life, s.endLife = context.WithCancelCause(context.Background())
	ready := make(chan error, 1)
	go s.own(ready)
	if err := <-ready; err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// readerSource adapts an io.Reader to a math/rand/v2 Source.
type readerSource struct{ r io.Reader }

func (s readerSource) Uint64() uint64 {
	var b [8]byte
	if _, err := io.ReadFull(s.r, b[:]); err != nil {
		panic(fmt.Sprintf("sandbox: reading Config.Rand: %v", err))
	}
	return binary.LittleEndian.Uint64(b[:])
}

func randSource(r io.Reader) mrand.Source {
	if src, ok := r.(mrand.Source); ok {
		return src
	}
	return readerSource{r}
}

// sandbox implements Sandbox. Fields below the line are owned by the owner
// goroutine and touched by no other.
type sandbox struct {
	cfg       Config
	log       *slog.Logger
	reqs      chan *request
	closing   chan struct{} // closed by Close
	closeOnce sync.Once
	exited    chan struct{} // closed when the owner goroutine returns
	life      context.Context
	endLife   context.CancelCauseFunc // ends pending Go work on Close or poison
	poisonErr atomic.Pointer[poisonedError]

	// Owned by the owner goroutine.
	vm          *ekuma.VM
	jsonParse   ekuma.Value
	jsonStr     ekuma.Value
	modules     map[string]*ekuma.Module // source modules by path
	hostModules map[string]*ekuma.Module // host modules by bare specifier
	entry       ekuma.Value              // namespace of the loaded entry module
	loaded      bool
	timers      timerHeap
	timerByID   map[int]*timer
	lastTimerID int
	timerSeq    uint64
	completions chan completion
	pending     int                    // Go operations whose completions have not been run
	waits       map[uint64]func() bool // the pending operations started by Host.GoWait, with their blocked functions
	lastWait    uint64
	awaiting    []ekuma.Value
	rejections  []rejection
	running     bool  // Run is active
	runErr      error // first uncaught error while Run is active
	cleanups    []func()
}

func (s *sandbox) Poisoned() bool { return s.poisonErr.Load() != nil }

func (s *sandbox) Close() error {
	s.closeOnce.Do(func() {
		close(s.closing)
		s.endLife(ErrClosed)
	})
	<-s.exited
	return nil
}

func (s *sandbox) Load(ctx context.Context, entry string) error {
	return s.do(ctx, func(ctx context.Context) error {
		ctx, cancel := s.callContext(ctx)
		defer cancel()
		return s.load(ctx, entry)
	})
}

func (s *sandbox) Call(ctx context.Context, fn string, args ...json.RawMessage) (json.RawMessage, error) {
	var out json.RawMessage
	err := s.do(ctx, func(ctx context.Context) error {
		ctx, cancel := s.callContext(ctx)
		defer cancel()
		var err error
		out, err = s.call(ctx, fn, args)
		return err
	})
	return out, err
}

func (s *sandbox) Run(ctx context.Context) error {
	return s.do(ctx, func(ctx context.Context) error {
		if s.running {
			return errors.New("sandbox: Run is already active")
		}
		ctx, cancel := s.runContext(ctx)
		defer cancel()
		return s.run(ctx)
	})
}
