// SPDX-License-Identifier: MIT

package gostd

import "sync"

// Slice is a slice of T guarded by a mutex, which Go and sandboxes can share.
// Call NewSlice.
type Slice[T any] struct {
	mu sync.Mutex
	s  []T
}

// NewSlice returns an empty slice.
func NewSlice[T any]() *Slice[T] { return &Slice[T]{} }

// Push appends values and returns the new length.
func (s *Slice[T]) Push(v ...T) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.s = append(s.s, v...)
	return len(s.s)
}

// Pop removes and returns the last value. ok is false if the slice is empty.
func (s *Slice[T]) Pop() (v T, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.s) == 0 {
		return v, false
	}
	v = s.s[len(s.s)-1]
	var zero T
	s.s[len(s.s)-1] = zero
	s.s = s.s[:len(s.s)-1]
	return v, true
}

// At returns the value at index i. ok is false if i is out of range.
func (s *Slice[T]) At(i int) (v T, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.s) {
		return v, false
	}
	return s.s[i], true
}

// at is At with a negative i counting back from the end, as Array.prototype.at.
func (s *Slice[T]) at(i int) (v T, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 {
		i += len(s.s)
	}
	if i < 0 || i >= len(s.s) {
		return v, false
	}
	return s.s[i], true
}

// Set replaces the value at index i and returns the old one. ok is false,
// and nothing changes, if i is out of range.
func (s *Slice[T]) Set(i int, v T) (old T, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.s) {
		return old, false
	}
	old, s.s[i] = s.s[i], v
	return old, true
}

// RemoveAt removes and returns the value at index i, shifting later values
// down. ok is false if i is out of range.
func (s *Slice[T]) RemoveAt(i int) (v T, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.s) {
		return v, false
	}
	v = s.s[i]
	copy(s.s[i:], s.s[i+1:])
	var zero T
	s.s[len(s.s)-1] = zero
	s.s = s.s[:len(s.s)-1]
	return v, true
}

// Clear removes every value and returns them.
func (s *Slice[T]) Clear() []T {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.s
	s.s = nil
	return old
}

// Len returns the number of values.
func (s *Slice[T]) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.s)
}

// Values returns a copy of the values.
func (s *Slice[T]) Values() []T {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]T(nil), s.s...)
}

// Map is a map from K to V guarded by a mutex, which Go and sandboxes can
// share. Call NewMap.
type Map[K comparable, V any] struct {
	mu sync.Mutex
	m  map[K]V
}

// NewMap returns an empty map.
func NewMap[K comparable, V any]() *Map[K, V] { return &Map[K, V]{m: map[K]V{}} }

// Get returns the value for k. ok is false if k is absent.
func (m *Map[K, V]) Get(k K) (v V, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok = m.m[k]
	return v, ok
}

// Set stores v under k and returns the value it replaced, if any.
func (m *Map[K, V]) Set(k K, v V) (old V, had bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, had = m.m[k]
	m.m[k] = v
	return old, had
}

// Delete removes k and returns its value. had is false if k was absent.
func (m *Map[K, V]) Delete(k K) (old V, had bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, had = m.m[k]
	delete(m.m, k)
	return old, had
}

// Has reports whether k is present.
func (m *Map[K, V]) Has(k K) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.m[k]
	return ok
}

// Len returns the number of entries.
func (m *Map[K, V]) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.m)
}

// Clear removes every entry and returns them.
func (m *Map[K, V]) Clear() map[K]V {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.m
	m.m = map[K]V{}
	return old
}

// Entries returns a copy of the map.
func (m *Map[K, V]) Entries() map[K]V {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[K]V, len(m.m))
	for k, v := range m.m {
		out[k] = v
	}
	return out
}
