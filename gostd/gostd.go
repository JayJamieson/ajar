// SPDX-License-Identifier: MIT

// Package gostd gives JavaScript Go slices, maps, channels and sync
// primitives, and lets Go share its own with a sandbox.
//
// Install defines two modules in a sandbox. "ajar:go" allocates primitives
// that belong to the sandbox:
//
//	import * as go from "ajar:go";
//	const jobs = go.chan({ cap: 16 });
//	const gate = go.semaphore(4);
//
// "ajar:go/granted" exports the Go-owned primitives listed in Options.Grant,
// by name, which is how Go and JavaScript share a channel or a lock:
//
//	inbox := gostd.NewChan[Event](256)
//	gostd.Install(gostd.Options{Grant: map[string]any{"inbox": inbox}})
//
// Elements cross as JSON, by the same rules as host functions. Blocking
// methods return promises. A goroutine waits and the sandbox's event loop
// settles the promise. A sandbox's handles end when it is closed or poisoned,
// or when free() is called: pending operations stop, and the locks, permits,
// WaitGroup counts and running Once that the sandbox holds are released.
//
// The Go types are safe to share between goroutines and sandboxes.
package gostd

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/bridge"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// Module names defined by Install.
const (
	ModuleName  = "ajar:go"
	GrantedName = "ajar:go/granted"
)

// Options configures Install.
type Options struct {
	// Limits bounds the primitives the sandbox allocates. Granted primitives
	// are not charged.
	Limits Limits
	// Grant lists Go-owned primitives that "ajar:go/granted" exports, by
	// name. A value must be a *Chan, *Slice, *Map, *Mutex, *RWMutex,
	// *Semaphore, *WaitGroup, *Once or *Context, and a name must be a
	// JavaScript identifier.
	Grant map[string]any
}

// Limits bounds what one sandbox allocates through "ajar:go". A zero field
// means no limit. Going over throws a HostError with code
// ERR_LIMIT_GO_HANDLES, ERR_LIMIT_GO_ELEMENTS or ERR_LIMIT_GO_BYTES.
type Limits struct {
	MaxHandles  int   // live handles
	MaxElements int   // slice and map entries, plus every channel's capacity
	MaxBytes    int64 // JSON stored in slices, maps and channel buffers
}

// Install returns an installer that defines "ajar:go" and "ajar:go/granted".
// It calls Host.Unreplayable, so a sandbox with a Config.Journal, or one
// that sandbox.Replay runs, refuses it, also when another installer runs it.
func Install(opts Options) sandbox.Installer { return installer{opts} }

type installer struct{ opts Options }

func (i installer) Install(h sandbox.Host) error {
	if err := install(h, i.opts); err != nil {
		return fmt.Errorf("gostd: %w", err)
	}
	return nil
}

//go:embed shim.js
var shimSource string

var shim = bridge.NewShim("ajar:go", shimSource)

// state is gostd in one sandbox.
type state struct {
	h      sandbox.Host
	vm     *ekuma.VM
	clock  clock.Clock
	limits Limits

	// Usage of sandbox-allocated primitives. Goroutines refund channel
	// bytes, so these are atomic.
	handles, elements, bytes atomic.Int64

	// mu guards what each view records as held, and orders it against the
	// end of a handle: a goroutine that acquires records the hold only while
	// the handle is live, and the end releases what is recorded.
	mu sync.Mutex

	root    context.Context // parent of every handle's context, ends with the sandbox
	endRoot context.CancelCauseFunc
	ops     sync.WaitGroup // goroutines started by gostd in this sandbox

	live map[*handle]struct{} // owner goroutine only
	fail ekuma.Value          // the shim's fail(name, message, code), which builds an error
}

// handle is one primitive as one sandbox sees it, attached to its JavaScript
// object with SetHostData.
type handle struct {
	st    *state
	v     view
	acct  *account // what the handle is charged, nil if it is granted
	ctx   context.Context
	end   context.CancelCauseFunc
	ops   sync.WaitGroup // goroutines operating on the handle
	freed bool           // owner goroutine only
}

// view is a sandbox's view of a primitive.
type view interface {
	// release gives back what the sandbox holds of the primitive. It runs
	// once, with state.mu held, after the handle's context has ended.
	release()
}

var (
	errFreed       = errors.New("the handle was freed")
	errEnded       = errors.New("the sandbox was closed or poisoned")
	errContextDone = errors.New("the context was cancelled")
)

func install(h sandbox.Host, opts Options) error {
	h.Unreplayable("gostd's synchronous methods, such as unlock and tryRecv, read Go-side state that its goroutines change, which a replay does not run")
	ctx := context.Background()
	vm := h.VM()
	st := &state{h: h, vm: vm, clock: h.Clock(), limits: opts.Limits, live: map[*handle]struct{}{}}
	st.root, st.endRoot = context.WithCancelCause(context.Background())
	h.Cleanup(st.end)

	hostError, err := bridge.InstallLib(ctx, h)
	if err != nil {
		return err
	}
	encode, err := bridge.Encoder(ctx, vm)
	if err != nil {
		return err
	}
	natives := map[string]any{}
	for name, f := range st.natives() {
		natives[name] = vm.FuncOf(name, st.wrap(f))
	}
	api, err := shim.Eval(ctx, vm, natives, hostError, encode)
	if err != nil {
		return err
	}
	if st.fail, err = api.Get(ctx, "fail"); err != nil {
		return err
	}
	exports, err := entries(ctx, api, "exports")
	if err != nil {
		return err
	}
	if err := h.DefineModule(ModuleName, vm.NewSyntheticModule(ModuleName, exports)); err != nil {
		return err
	}
	granted, err := st.grant(ctx, api, opts.Grant)
	if err != nil {
		return err
	}
	return h.DefineModule(GrantedName, vm.NewSyntheticModule(GrantedName, granted))
}

// entries reads obj[key], an array of [name, value] pairs.
func entries(ctx context.Context, obj ekuma.Value, key string) (map[string]ekuma.Value, error) {
	list, err := obj.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	n, err := list.Get(ctx, "length")
	if err != nil {
		return nil, err
	}
	out := map[string]ekuma.Value{}
	for i := range n.Int() {
		pair, err := list.Index(ctx, i)
		if err != nil {
			return nil, err
		}
		name, err := pair.Index(ctx, 0)
		if err != nil {
			return nil, err
		}
		v, err := pair.Index(ctx, 1)
		if err != nil {
			return nil, err
		}
		out[name.String()] = v
	}
	return out, nil
}

// grant wraps each granted primitive in a handle object.
func (st *state) grant(ctx context.Context, api ekuma.Value, grants map[string]any) (map[string]ekuma.Value, error) {
	wrap, err := api.Get(ctx, "wrap")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(grants))
	for name := range grants {
		names = append(names, name)
	}
	slices.Sort(names)
	out := map[string]ekuma.Value{}
	for _, name := range names {
		if !bridge.IsIdentifier(name) {
			return nil, fmt.Errorf("grant name %q is not a JavaScript identifier", name)
		}
		g, ok := grants[name].(grantable)
		if !ok || reflect.ValueOf(grants[name]).IsNil() {
			return nil, fmt.Errorf("grant %q: %T is not a gostd primitive", name, grants[name])
		}
		typ, key, elem, v, err := g.grantView()
		if err != nil {
			return nil, fmt.Errorf("grant %q: %w", name, err)
		}
		obj, err := wrap.Invoke(ctx, typ, kindOf(elem), kindOf(key))
		if err != nil {
			return nil, err
		}
		st.attach(obj, v, nil)
		out[name] = obj
	}
	return out, nil
}

// grantable is a Go primitive that can be granted to a sandbox. grantView
// returns the shim's type name, the Go key and element types (nil for a
// primitive without them), and a fresh view, or an error if an element type
// cannot cross the bridge.
type grantable interface {
	grantView() (typ string, key, elem reflect.Type, v view, err error)
}

// attach makes obj a handle for v. acct is nil for a granted primitive.
func (st *state) attach(obj ekuma.Value, v view, acct *account) *handle {
	h := &handle{st: st, v: v, acct: acct}
	h.ctx, h.end = context.WithCancelCause(st.root)
	obj.SetHostData(h)
	st.live[h] = struct{}{}
	return h
}

// allocate charges a new sandbox-allocated handle, then attaches it. acct is
// what the view charges its contents to, or nil if it has none.
func (st *state) allocate(obj ekuma.Value, v view, acct *account) (*handle, error) {
	if !charge(&st.handles, 1, int64(st.limits.MaxHandles)) {
		return nil, &limitError{"handles", int64(st.limits.MaxHandles)}
	}
	if acct == nil {
		acct = st.newAccount()
	}
	return st.attach(obj, v, acct), nil
}

// free ends a handle: its pending operations reject with GoCancelled and what
// the sandbox holds through it is released. Freeing twice does nothing.
func (st *state) free(h *handle) {
	if h.freed {
		return
	}
	h.freed = true
	delete(st.live, h)
	func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		h.end(errFreed)
		h.v.release()
	}()
	h.ops.Wait() // they stop promptly now that h.ctx has ended
	if h.acct != nil {
		h.acct.refundAll()
		st.handles.Add(-1)
	}
}

// end is the sandbox's cleanup: it ends every handle and waits for gostd's
// goroutines, so nothing the sandbox held outlives Close.
func (st *state) end() {
	func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.endRoot(errEnded)
		for h := range st.live {
			h.v.release()
		}
	}()
	st.ops.Wait()
	clear(st.live)
}

// keep records an acquisition with record, unless the handle has ended. It
// reports whether it recorded. If not, the caller must undo the acquisition.
func (h *handle) keep(record func()) bool {
	h.st.mu.Lock()
	defer h.st.mu.Unlock()
	if h.ctx.Err() != nil {
		return false
	}
	record()
	return true
}

// handleOf returns the live handle attached to v.
func (st *state) handleOf(v ekuma.Value) (*handle, error) {
	h, ok := v.HostData().(*handle)
	switch {
	case !ok:
		return nil, typeError("not a gostd handle")
	case h.st != st:
		return nil, typeError("a gostd handle from another sandbox")
	case h.freed:
		return nil, typeError("use of a freed gostd handle")
	}
	return h, nil
}

// viewOf returns the live handle attached to v and its view as a V.
func viewOf[V view](st *state, v ekuma.Value, what string) (*handle, V, error) {
	h, err := st.handleOf(v)
	if err != nil {
		var zero V
		return nil, zero, err
	}
	vv, ok := h.v.(V)
	if !ok {
		var zero V
		return nil, zero, typeError("not a gostd %s", what)
	}
	return h, vv, nil
}

// ctxArg returns the gostd Context passed as { ctx }, or nil for undefined.
func (st *state) ctxArg(v ekuma.Value) (*Context, error) {
	if v.IsUndefined() || v.IsNull() {
		return nil, nil
	}
	_, cv, err := viewOf[*contextView](st, v, "context")
	if err != nil {
		return nil, err
	}
	return cv.c, nil
}

// wait runs block on a goroutine and returns a promise of its envelope. The
// block's context ends when any of hs ends, when uctx is cancelled, or when
// the sandbox ends. It is not bound to the JavaScript call that started it,
// so an operation that is not awaited outlives that call, as a goroutine
// does in Go.
//
// blocked, if not nil, reports whether block can only wait for this
// sandbox's JavaScript, which lets the sandbox report a self-deadlock as
// ErrStalled. It is used only when nothing else could end the wait: every
// handle in hs is sandbox-allocated, and uctx is nil or one only this
// sandbox can cancel.
func (st *state) wait(hs []*handle, uctx *Context, blocked func() bool, block func(ctx context.Context) string) ekuma.Value {
	st.ops.Add(1)
	for _, h := range hs {
		h.ops.Add(1)
	}
	var done atomic.Bool
	work := func(ctx context.Context) (any, error) {
		defer st.ops.Done()
		for _, h := range hs {
			defer h.ops.Done()
		}
		defer done.Store(true) // also if block panics, so the probe stops reporting blocked
		ctx, cancel := opContext(ctx, hs, uctx)
		defer cancel()
		return block(ctx), nil
	}
	if blocked == nil || (uctx != nil && uctx.external) || slices.ContainsFunc(hs, func(h *handle) bool { return h.acct == nil }) {
		return st.h.Go(st.root, work)
	}
	// A wait whose handle or context has just ended is about to return,
	// even if its goroutine has not seen it yet: the cancellation reaches the
	// goroutine through context.AfterFunc, on another goroutine.
	ending := func() bool {
		if uctx != nil && uctx.ctx.Err() != nil {
			return true
		}
		return slices.ContainsFunc(hs, func(h *handle) bool { return h.ctx.Err() != nil })
	}
	return st.h.GoWait(st.root, work, func() bool { return !done.Load() && !ending() && blocked() })
}

// opContext ends when base (the Go work's context) ends, when any handle in
// hs ends, with that handle's cause, or when uctx is cancelled, with
// errContextDone. Deriving it from base ends an operation that involves no
// handle, such as a select on { after } alone, with the sandbox.
func opContext(base context.Context, hs []*handle, uctx *Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(base)
	stops := make([]func() bool, 0, len(hs)+1)
	for _, h := range hs {
		stops = append(stops, context.AfterFunc(h.ctx, func() { cancel(context.Cause(h.ctx)) }))
	}
	if uctx != nil {
		stops = append(stops, context.AfterFunc(uctx.ctx, func() { cancel(errContextDone) }))
	}
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel(nil)
	}
}

// account charges one sandbox-allocated primitive's elements and bytes to the
// sandbox's limits. A nil *account charges nothing.
type account struct {
	st              *state
	elements, bytes atomic.Int64
}

func (st *state) newAccount() *account { return &account{st: st} }

// charge adds elements and bytes, which may be negative. An increase that
// would pass a limit is refused, and nothing is charged.
func (a *account) charge(elements, bytes int64) error {
	if a == nil {
		return nil
	}
	st := a.st
	if !charge(&st.elements, elements, int64(st.limits.MaxElements)) {
		return &limitError{"elements", int64(st.limits.MaxElements)}
	}
	if !charge(&st.bytes, bytes, st.limits.MaxBytes) {
		st.elements.Add(-elements)
		return &limitError{"bytes", st.limits.MaxBytes}
	}
	a.elements.Add(elements)
	a.bytes.Add(bytes)
	return nil
}

func (a *account) refundAll() {
	a.st.elements.Add(-a.elements.Swap(0))
	a.st.bytes.Add(-a.bytes.Swap(0))
}

// charge adds d to n, refusing an increase past max when max is positive.
func charge(n *atomic.Int64, d, max int64) bool {
	v := n.Add(d)
	if d > 0 && max > 0 && v > max {
		n.Add(-d)
		return false
	}
	return true
}
