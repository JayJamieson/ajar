// SPDX-License-Identifier: MIT

package gostd

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// ErrChanClosed reports a send on a closed channel, or closing it twice.
// Go panics in both cases, and gostd returns this error instead.
var ErrChanClosed = errors.New("gostd: channel is closed")

// Chan is a Go channel of T that Go and sandboxes can share. Sending on a
// closed channel returns ErrChanClosed instead of panicking, even when the
// close races the send. Call NewChan.
type Chan[T any] struct {
	c       chan T
	id      uint64        // orders channels, so select takes their locks in one order
	closing chan struct{} // closed first by Close, to release blocked senders
	// Senders hold mu for reading while they send. Close takes it for writing
	// after closing closing, so no send can reach the closed channel.
	mu   sync.RWMutex
	once sync.Once
}

var chanIDs atomic.Uint64

// NewChan returns a channel with the given buffer capacity.
func NewChan[T any](capacity int) *Chan[T] {
	return &Chan[T]{c: make(chan T, capacity), id: chanIDs.Add(1), closing: make(chan struct{})}
}

// Send sends v, waiting for buffer room or a receiver. It returns
// ErrChanClosed if the channel is or becomes closed, and ctx's cause if ctx
// ends first.
func (ch *Chan[T]) Send(ctx context.Context, v T) error {
	ch.mu.RLock()
	defer ch.mu.RUnlock()
	select {
	case <-ch.closing:
		return ErrChanClosed
	default:
	}
	select {
	case ch.c <- v:
		return nil
	case <-ch.closing:
		return ErrChanClosed
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// TrySend sends v if it can without waiting, and reports whether it did. It
// returns ErrChanClosed if the channel is closed.
func (ch *Chan[T]) TrySend(v T) (bool, error) {
	ch.mu.RLock()
	defer ch.mu.RUnlock()
	select {
	case <-ch.closing:
		return false, ErrChanClosed
	default:
	}
	select {
	case ch.c <- v:
		return true, nil
	default:
		return false, nil
	}
}

// Recv receives a value. ok is false once the channel is closed and drained,
// or if ctx ends first. Check ctx.Err to tell them apart.
func (ch *Chan[T]) Recv(ctx context.Context) (v T, ok bool) {
	v, ok, _ = ch.recv(ctx)
	return v, ok
}

func (ch *Chan[T]) recv(ctx context.Context) (v T, ok bool, err error) {
	select {
	case v, ok = <-ch.c:
		return v, ok, nil
	case <-ctx.Done():
		return v, false, context.Cause(ctx)
	}
}

// tryRecv receives a value if one is ready. ready is false if it would block.
func (ch *Chan[T]) tryRecv() (v T, ok, ready bool) {
	select {
	case v, ok = <-ch.c:
		return v, ok, true
	default:
		return v, false, false
	}
}

// C returns the receive side of the channel, for range loops and selects in
// Go.
func (ch *Chan[T]) C() <-chan T { return ch.c }

// Close closes the channel. Receivers drain the buffer, then see it closed.
// Closing a closed channel returns ErrChanClosed.
func (ch *Chan[T]) Close() error {
	err := ErrChanClosed
	ch.once.Do(func() {
		close(ch.closing)
		ch.mu.Lock() // waits for senders, which all leave on closing
		close(ch.c)
		ch.mu.Unlock()
		err = nil
	})
	return err
}

// Len returns the number of values in the buffer.
func (ch *Chan[T]) Len() int { return len(ch.c) }

// Cap returns the buffer capacity.
func (ch *Chan[T]) Cap() int { return cap(ch.c) }
