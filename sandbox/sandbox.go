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
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/safelog"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// Config configures a sandbox. The zero value is usable but has no Source, so
// Load fails until one is set.
type Config struct {
	Clock   clock.Clock   // Date and timers, clock.Real() if nil
	Rand    io.Reader     // Math.random, crypto/rand if nil. A Rand that is also a math/rand/v2 Source is used directly.
	Source  source.Source // resolves the entry module and its imports
	Globals []Installer   // run in order on the fresh VM, and nothing else is installed (see platform.Core)
	Log     *slog.Logger  // console output, slog.Default() if nil. A record whose handler panics is dropped, and the first such panic is reported on os.Stderr.
	Cache   *Cache        // compiled modules, the process-wide cache if nil
	Name    string        // value of the "sandbox" attribute on console records, an assigned id if empty

	// CallTimeout bounds the wall time of each Load and Call. A Load or Call
	// still running when it ends returns ErrDeadline and poisons the
	// sandbox. Run is not bounded. Zero means no bound.
	CallTimeout time.Duration

	// Journal, if set, receives a record of the run that Replay can repeat:
	// the requests the owner goroutine served and in what order, every clock
	// and random read, every Go result and when it settled, and every
	// Host.Effect. Recording changes nothing except that clock readings lose
	// their monotonic part. Go work in a recorded sandbox must not read
	// Host.Clock or Host.Rand. New fails if an installer calls
	// Host.Unreplayable.
	//
	// A goroutine of the sandbox writes the journal in calls of at most
	// 64 KiB, after each request and whenever 64 KiB are waiting, so a slow
	// writer never delays the sandbox. A writer 64 MiB behind fails the
	// journal and recording stops there. Close waits for the writer and
	// returns the journal's first error. If a Write has not returned after
	// 500ms, Close reports the journal incomplete and makes no further Write.
	//
	// The sandbox never closes or changes the journal, except to unblock a
	// Write it has given up on. Then it sets a write deadline in the past if
	// the journal has SetWriteDeadline, as a net.Conn or an *os.File pipe
	// does, or else closes it if it is an io.Closer, and waits up to another
	// 500ms. A journal with neither keeps its stalled Write, and the
	// goroutine in it, after Close returns.
	Journal io.Writer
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
	// Run drives the event loop until ctx ends or no timer or Go operation is
	// pending, not counting Host.GoWait work that only the sandbox's own
	// JavaScript could end. Requests made while Run is active are served
	// between events. An uncaught exception in a timer or an unhandled
	// rejection ends Run with that error.
	Run(ctx context.Context) error
	// Poisoned reports that the VM can no longer run JavaScript.
	Poisoned() bool
	// Close cancels pending work and releases everything the sandbox owns,
	// waiting for its goroutine to exit. It is idempotent. It must not be
	// called from a host function running in the sandbox.
	Close() error
}

var (
	// ErrDeadline reports that a call ran past Config.CallTimeout or its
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
	Name    string // the error's name, such as "TypeError", or empty for a thrown non-object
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
	s, err := newSandbox(cfg, nil)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// newSandbox builds and starts a sandbox, which replays rep if it is set.
func newSandbox(cfg Config, rep *replayer) (*sandbox, error) {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Reader
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	cfg.Log = safelog.Logger(cfg.Log)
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
		work:        workContexts{live: map[context.Context]context.CancelCauseFunc{}},
	}
	if rep != nil {
		s.rep, rep.s = rep, s
	} else if cfg.Journal != nil {
		rec, err := newRecorder(cfg.Journal, cfg.Name)
		if err != nil {
			return nil, err
		}
		s.rec = rec
		s.cfg.Clock = recClock{cfg.Clock, s.rec}
		s.cfg.Rand = recRand{cfg.Rand, randSource(cfg.Rand), s.rec}
	}
	life, endLife := context.WithCancelCause(context.Background())
	s.life = life
	s.endLife = func(cause error) {
		endLife(cause)
		s.work.end(context.Cause(life))
	}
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

// sandbox implements Sandbox.
type sandbox struct {
	cfg       Config
	log       *slog.Logger
	reqs      chan *request
	closing   chan struct{} // closed by Close
	closeOnce sync.Once
	exited    chan struct{} // closed when the owner goroutine returns
	life      context.Context
	endLife   context.CancelCauseFunc // ends pending Go work on Close or poison
	work      workContexts
	poisonErr atomic.Pointer[poisonedError]

	// Owned by the owner goroutine. No other goroutine touches these.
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
	held        *completion            // taken from completions but not yet settled
	pending     int                    // Go operations whose completions have not been run
	waits       map[uint64]func() bool // pending Host.GoWait operations by number, with their blocked functions
	lastOp      uint64                 // Go operations started, used to number them
	lastN       int                    // requests taken, used to number them
	cur         *request               // the innermost request being handled
	awaiting    []ekuma.Value
	rejections  []rejection
	running     bool  // Run is active
	runErr      error // first uncaught error while Run is active
	cleanups    []func()
	rec         *recorder // set while recording
	rep         *replayer // set while replaying
	refusal     string    // the reason an installer gave Host.Unreplayable while recording or replaying
}

func (s *sandbox) Poisoned() bool { return s.poisonErr.Load() != nil }

func (s *sandbox) Close() error {
	s.shut()
	<-s.exited
	if s.rec != nil {
		return s.rec.finish()
	}
	return nil
}

// shut starts closing the sandbox, once.
func (s *sandbox) shut() {
	s.closeOnce.Do(func() {
		close(s.closing)
		s.endLife(ErrClosed)
	})
}

func (s *sandbox) Load(ctx context.Context, entry string) error {
	return s.do(newRequest(ctx, methodLoad, entry, nil))
}

func (s *sandbox) Call(ctx context.Context, fn string, args ...json.RawMessage) (json.RawMessage, error) {
	r := newRequest(ctx, methodCall, fn, args)
	if err := s.do(r); err != nil {
		return nil, err
	}
	return r.out, nil
}

func (s *sandbox) Run(ctx context.Context) error {
	return s.do(newRequest(ctx, methodRun, "", nil))
}
