// SPDX-License-Identifier: MIT

package gostd

import (
	"context"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/JayJamieson/ajar/internal/bridge"
)

// codec carries elements of type T across the bridge. A sandbox-allocated
// primitive stores canonical JSON (T is string) and is charged its length; a
// granted one decodes into Go's T and is charged nothing.
type codec[T any] struct {
	kind string // what the shim checks before encoding: a Contracts kind, or "key"
	in   func(data string) (T, error)
	out  func(v T) (string, error)
	size func(v T) int64
}

// kinds are the element kinds a sandbox may ask for.
var kinds = []string{"json", "int64", "float64", "string", "bool", "bytes"}

func localCodec(kind string) codec[string] {
	c := codec[string]{
		kind: kind,
		in:   func(d string) (string, error) { return d, nil },
		out:  func(v string) (string, error) { return v, nil },
		size: func(v string) int64 { return int64(len(v)) },
	}
	if kind == "int64" {
		c.in = canonicalInt64 // a BigInt arrives as a string
	}
	return c
}

func canonicalInt64(d string) (string, error) {
	var n int64
	if err := bridge.Unmarshal([]byte(d), &n); err != nil {
		return "", typeError("expected an int64 value")
	}
	b, err := bridge.Marshal(n)
	return string(b), err
}

func grantCodec[T any]() (codec[T], error) {
	t := reflect.TypeFor[T]()
	if err := bridge.CheckType(t); err != nil {
		return codec[T]{}, err
	}
	return codec[T]{
		kind: kindOf(t),
		in: func(d string) (T, error) {
			var v T
			if err := bridge.Unmarshal([]byte(d), &v); err != nil {
				return v, typeError("%s", bridge.ArgMessage(err))
			}
			return v, nil
		},
		out: func(v T) (string, error) {
			b, err := bridge.Marshal(v)
			return string(b), err
		},
		size: func(T) int64 { return 0 },
	}, nil
}

// kindOf is the kind JavaScript checks for a granted element type: one of
// the Contracts' kinds when T is exactly that, json otherwise, and "" for a
// primitive without elements (nil).
func kindOf(t reflect.Type) string {
	if t == nil {
		return ""
	}
	if t == bridge.DurationType || t == bridge.TimeType || t == bridge.BigIntType || bridge.Custom(t) != "" {
		return "json"
	}
	switch t.Kind() {
	case reflect.Int64, reflect.Int:
		return "int64"
	case reflect.Float64:
		return "float64"
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "bool"
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 && bridge.Custom(t.Elem()) == "" {
			return "bytes"
		}
	}
	return "json"
}

// jsonArray joins JSON values into a JSON array.
func jsonArray(items []string) string { return "[" + strings.Join(items, ",") + "]" }

func outOfRange(i, n int) error { return rangeError("index %d out of range for length %d", i, n) }

// jsSlice is a sandbox's view of a Slice of any element type.
type jsSlice interface {
	view
	kind() string
	push(data string) (int, error)
	pop() (string, bool, error)
	at(i int) (string, bool, error)
	set(i int, data string) error
	removeAt(i int) (string, error)
	clear()
	len() int
	toArray() (string, error)
}

type sliceView[T any] struct {
	s    *Slice[T]
	c    codec[T]
	acct *account
}

func (v *sliceView[T]) release()     {}
func (v *sliceView[T]) kind() string { return v.c.kind }
func (v *sliceView[T]) len() int     { return v.s.Len() }

func (v *sliceView[T]) push(data string) (int, error) {
	x, err := v.c.in(data)
	if err != nil {
		return 0, err
	}
	if err := v.acct.charge(1, v.c.size(x)); err != nil {
		return 0, err
	}
	return v.s.Push(x), nil
}

func (v *sliceView[T]) pop() (string, bool, error) {
	x, ok := v.s.Pop()
	if !ok {
		return "", false, nil
	}
	v.acct.charge(-1, -v.c.size(x))
	out, err := v.c.out(x)
	return out, true, err
}

func (v *sliceView[T]) at(i int) (string, bool, error) {
	x, ok := v.s.at(i)
	if !ok {
		return "", false, nil
	}
	out, err := v.c.out(x)
	return out, true, err
}

func (v *sliceView[T]) set(i int, data string) error {
	x, err := v.c.in(data)
	if err != nil {
		return err
	}
	if v.acct != nil {
		// Only this sandbox can reach a slice it allocated, so the element
		// cannot change between At and Set.
		old, ok := v.s.At(i)
		if !ok {
			return outOfRange(i, v.s.Len())
		}
		if err := v.acct.charge(0, v.c.size(x)-v.c.size(old)); err != nil {
			return err
		}
	}
	if _, ok := v.s.Set(i, x); !ok {
		return outOfRange(i, v.s.Len())
	}
	return nil
}

func (v *sliceView[T]) removeAt(i int) (string, error) {
	x, ok := v.s.RemoveAt(i)
	if !ok {
		return "", outOfRange(i, v.s.Len())
	}
	v.acct.charge(-1, -v.c.size(x))
	return v.c.out(x)
}

func (v *sliceView[T]) clear() {
	for _, x := range v.s.Clear() {
		v.acct.charge(-1, -v.c.size(x))
	}
}

func (v *sliceView[T]) toArray() (string, error) {
	vals := v.s.Values()
	items := make([]string, len(vals))
	for i, x := range vals {
		out, err := v.c.out(x)
		if err != nil {
			return "", err
		}
		items[i] = out
	}
	return jsonArray(items), nil
}

// jsMap is a sandbox's view of a Map of any key and value types.
type jsMap interface {
	view
	kinds() (key, value string)
	get(k string) (string, bool, error)
	set(k, data string) error
	delete(k string) (bool, error)
	has(k string) (bool, error)
	size() int
	keys() (string, error)
	entries() (string, error)
}

type mapView[K comparable, V any] struct {
	m    *Map[K, V]
	kc   codec[K]
	vc   codec[V]
	acct *account
}

func (v *mapView[K, V]) release()                   {}
func (v *mapView[K, V]) kinds() (key, value string) { return v.kc.kind, v.vc.kind }
func (v *mapView[K, V]) size() int                  { return v.m.Len() }

func (v *mapView[K, V]) get(k string) (string, bool, error) {
	key, err := v.kc.in(k)
	if err != nil {
		return "", false, err
	}
	x, ok := v.m.Get(key)
	if !ok {
		return "", false, nil
	}
	out, err := v.vc.out(x)
	return out, true, err
}

func (v *mapView[K, V]) set(k, data string) error {
	key, err := v.kc.in(k)
	if err != nil {
		return err
	}
	x, err := v.vc.in(data)
	if err != nil {
		return err
	}
	if v.acct != nil {
		// Only this sandbox can reach a map it allocated.
		elements, bytes := int64(1), v.kc.size(key)+v.vc.size(x)
		if old, had := v.m.Get(key); had {
			elements, bytes = 0, v.vc.size(x)-v.vc.size(old)
		}
		if err := v.acct.charge(elements, bytes); err != nil {
			return err
		}
	}
	v.m.Set(key, x)
	return nil
}

func (v *mapView[K, V]) delete(k string) (bool, error) {
	key, err := v.kc.in(k)
	if err != nil {
		return false, err
	}
	old, had := v.m.Delete(key)
	if had {
		v.acct.charge(-1, -v.kc.size(key)-v.vc.size(old))
	}
	return had, nil
}

func (v *mapView[K, V]) has(k string) (bool, error) {
	key, err := v.kc.in(k)
	if err != nil {
		return false, err
	}
	return v.m.Has(key), nil
}

// sorted returns the entries' JSON sorted by key JSON, so iteration order
// does not depend on Go's map order.
func (v *mapView[K, V]) sorted() ([][2]string, error) {
	var out [][2]string
	for k, x := range v.m.Entries() {
		ks, err := v.kc.out(k)
		if err != nil {
			return nil, err
		}
		xs, err := v.vc.out(x)
		if err != nil {
			return nil, err
		}
		out = append(out, [2]string{ks, xs})
	}
	slices.SortFunc(out, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
	return out, nil
}

func (v *mapView[K, V]) keys() (string, error) {
	es, err := v.sorted()
	if err != nil {
		return "", err
	}
	items := make([]string, len(es))
	for i, e := range es {
		items[i] = e[0]
	}
	return jsonArray(items), nil
}

func (v *mapView[K, V]) entries() (string, error) {
	es, err := v.sorted()
	if err != nil {
		return "", err
	}
	items := make([]string, len(es))
	for i, e := range es {
		items[i] = "[" + e[0] + "," + e[1] + "]"
	}
	return jsonArray(items), nil
}

// jsChan is a sandbox's view of a Chan of any element type. Values pass
// between its methods as T in an any.
type jsChan interface {
	view
	kind() string
	account() *account
	// in decodes a value to send and returns the bytes to charge for it.
	in(data string) (any, int64, error)
	// out encodes a received value and returns the bytes to refund for it.
	out(v any) (string, int64, error)
	trySend(v any) (bool, error)
	send(ctx context.Context, v any) error
	tryRecv() (v any, ok, ready bool)
	recv(ctx context.Context) (v any, ok bool, err error)
	close() error
	len() int
	cap() int

	// For select.
	id() uint64
	lockSend()
	unlockSend()
	closing() reflect.Value // a channel closed once Close has started
	sendCase(v any) reflect.SelectCase
	recvCase() reflect.SelectCase
	received(rv reflect.Value) any
}

type chanView[T any] struct {
	ch   *Chan[T]
	c    codec[T]
	acct *account
}

func (v *chanView[T]) release()          {}
func (v *chanView[T]) kind() string      { return v.c.kind }
func (v *chanView[T]) account() *account { return v.acct }
func (v *chanView[T]) len() int          { return v.ch.Len() }
func (v *chanView[T]) cap() int          { return v.ch.Cap() }
func (v *chanView[T]) close() error      { return v.ch.Close() }

func (v *chanView[T]) in(data string) (any, int64, error) {
	x, err := v.c.in(data)
	if err != nil {
		return nil, 0, err
	}
	return x, v.c.size(x), nil
}

func (v *chanView[T]) out(x any) (string, int64, error) {
	t := x.(T)
	s, err := v.c.out(t)
	return s, v.c.size(t), err
}

func (v *chanView[T]) trySend(x any) (bool, error)           { return v.ch.TrySend(x.(T)) }
func (v *chanView[T]) send(ctx context.Context, x any) error { return v.ch.Send(ctx, x.(T)) }

func (v *chanView[T]) tryRecv() (any, bool, bool) {
	x, ok, ready := v.ch.tryRecv()
	return x, ok, ready
}

func (v *chanView[T]) recv(ctx context.Context) (any, bool, error) {
	x, ok, err := v.ch.recv(ctx)
	return x, ok, err
}

func (v *chanView[T]) id() uint64             { return v.ch.id }
func (v *chanView[T]) lockSend()              { v.ch.mu.RLock() }
func (v *chanView[T]) unlockSend()            { v.ch.mu.RUnlock() }
func (v *chanView[T]) closing() reflect.Value { return reflect.ValueOf(v.ch.closing) }

func (v *chanView[T]) sendCase(x any) reflect.SelectCase {
	t := x.(T)
	return reflect.SelectCase{Dir: reflect.SelectSend, Chan: reflect.ValueOf(v.ch.c), Send: reflect.ValueOf(&t).Elem()}
}

func (v *chanView[T]) recvCase() reflect.SelectCase {
	return reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(v.ch.c)}
}

func (v *chanView[T]) received(rv reflect.Value) any {
	var t T
	reflect.ValueOf(&t).Elem().Set(rv)
	return t
}

// lockView is what a sandbox holds of a Mutex, RWMutex or Semaphore, which
// are all weighted semaphores.
type lockView struct {
	w      *weighted
	write  int64 // units of a write lock: 1 for a Mutex, maxReaders for an RWMutex, 0 for a Semaphore
	writes int64 // write locks this sandbox holds
	units  int64 // read locks or permits this sandbox holds
}

func (v *lockView) release() {
	if v.writes > 0 {
		v.w.release(v.writes * v.write)
	}
	if v.units > 0 {
		v.w.release(v.units)
	}
	v.writes, v.units = 0, 0
}

// waitGroupView counts the adds this sandbox has not matched with a done.
type waitGroupView struct {
	wg    *WaitGroup
	added int
}

func (v *waitGroupView) release() {
	if v.added > 0 {
		v.wg.forgive(v.added)
	}
	v.added = 0
}

// onceView records whether this sandbox is running the Once's function.
type onceView struct {
	o       *Once
	running bool
}

func (v *onceView) release() {
	if v.running {
		v.running = false
		v.o.finish(nil, &jsError{"GoCancelled", "the sandbox running the function closed or freed the Once"})
	}
}

// contextView is a Context; one the sandbox created is cancelled when its
// handle ends, which also detaches it from a granted parent.
type contextView struct {
	c     *Context
	local bool
}

func (v *contextView) release() {
	if v.local {
		v.c.cancel(errCancelled)
	}
}

func (ch *Chan[T]) grantView() (string, reflect.Type, reflect.Type, view, error) {
	c, err := grantCodec[T]()
	return "chan", nil, reflect.TypeFor[T](), &chanView[T]{ch: ch, c: c}, err
}

func (s *Slice[T]) grantView() (string, reflect.Type, reflect.Type, view, error) {
	c, err := grantCodec[T]()
	return "slice", nil, reflect.TypeFor[T](), &sliceView[T]{s: s, c: c}, err
}

func (m *Map[K, V]) grantView() (string, reflect.Type, reflect.Type, view, error) {
	kc, err := grantCodec[K]()
	if err != nil {
		return "", nil, nil, nil, err
	}
	vc, err := grantCodec[V]()
	return "map", reflect.TypeFor[K](), reflect.TypeFor[V](), &mapView[K, V]{m: m, kc: kc, vc: vc}, err
}

func (m *Mutex) grantView() (string, reflect.Type, reflect.Type, view, error) {
	return "mutex", nil, nil, &lockView{w: &m.s, write: 1}, nil
}

func (m *RWMutex) grantView() (string, reflect.Type, reflect.Type, view, error) {
	return "rwmutex", nil, nil, &lockView{w: &m.s, write: maxReaders}, nil
}

func (s *Semaphore) grantView() (string, reflect.Type, reflect.Type, view, error) {
	return "semaphore", nil, nil, &lockView{w: &s.s}, nil
}

func (wg *WaitGroup) grantView() (string, reflect.Type, reflect.Type, view, error) {
	return "waitGroup", nil, nil, &waitGroupView{wg: wg}, nil
}

func (o *Once) grantView() (string, reflect.Type, reflect.Type, view, error) {
	return "once", nil, nil, &onceView{o: o}, nil
}

func (c *Context) grantView() (string, reflect.Type, reflect.Type, view, error) {
	return "context", nil, nil, &contextView{c: c}, nil
}

// parseKind checks a kind name from JavaScript.
func parseKind(k string) (string, error) {
	if slices.Contains(kinds, k) {
		return k, nil
	}
	return "", typeError("unknown kind %s; want one of %s", strconv.Quote(k), strings.Join(kinds, ", "))
}
