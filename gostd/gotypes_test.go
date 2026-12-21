// SPDX-License-Identifier: MIT

package gostd_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/internal/leakcheck"
)

// soon is a context that ends after a short wait, for calls expected to block.
func soon(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

func mustPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s did not panic", what)
		}
	}()
	f()
}

func TestMutex(t *testing.T) {
	leakcheck.Check(t)
	ctx := context.Background()
	m := gostd.NewMutex()
	if err := m.Lock(ctx); err != nil {
		t.Fatal(err)
	}
	if m.TryLock() {
		t.Fatal("TryLock succeeded on a held mutex")
	}
	if err := m.Lock(soon(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock on a held mutex: err = %v, want the context's", err)
	}
	m.Unlock()
	if !m.TryLock() {
		t.Fatal("a cancelled Lock left the mutex held")
	}
	m.Unlock()
	mustPanic(t, "Unlock of an unlocked mutex", m.Unlock)

	// Waiters are served in arrival order.
	if err := m.Lock(ctx); err != nil {
		t.Fatal(err)
	}
	var order []int
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.Lock(ctx); err != nil {
				t.Error(err)
				return
			}
			order = append(order, i)
			m.Unlock()
		}()
		time.Sleep(5 * time.Millisecond) // let goroutine i queue before i+1
	}
	m.Unlock()
	wg.Wait()
	for i, v := range order {
		if v != i {
			t.Fatalf("waiters got the lock in order %v, want arrival order", order)
		}
	}
}

func TestRWMutex(t *testing.T) {
	leakcheck.Check(t)
	ctx := context.Background()
	m := gostd.NewRWMutex()
	if err := m.RLock(ctx); err != nil {
		t.Fatal(err)
	}
	if !m.TryRLock() {
		t.Fatal("a second reader was refused")
	}
	if m.TryLock() {
		t.Fatal("a writer got the lock while readers held it")
	}
	mustPanic(t, "Unlock while only readers hold it", m.Unlock)

	// A waiting writer holds back readers that arrive after it.
	locked := make(chan error)
	go func() { locked <- m.Lock(ctx) }()
	time.Sleep(10 * time.Millisecond)
	if m.TryRLock() {
		t.Fatal("a new reader overtook a waiting writer")
	}
	m.RUnlock()
	m.RUnlock()
	if err := <-locked; err != nil {
		t.Fatal(err)
	}
	if m.TryRLock() {
		t.Fatal("a reader got the lock while a writer held it")
	}
	mustPanic(t, "RUnlock while a writer holds it", m.RUnlock)
	m.Unlock()
	mustPanic(t, "Unlock of an unlocked RWMutex", m.Unlock)
	mustPanic(t, "RUnlock of an unlocked RWMutex", m.RUnlock)

	// A writer that gives up lets the readers queued behind it through.
	if err := m.RLock(ctx); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithCancel(ctx)
	wdone := make(chan error)
	go func() { wdone <- m.Lock(wctx) }()
	time.Sleep(10 * time.Millisecond)
	rdone := make(chan error)
	go func() { rdone <- m.RLock(ctx) }()
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-wdone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled writer: err = %v", err)
	}
	if err := <-rdone; err != nil {
		t.Fatalf("reader behind a cancelled writer: err = %v", err)
	}
	m.RUnlock()
	m.RUnlock()
	if !m.TryLock() {
		t.Fatal("the lock is not free after every holder left")
	}
}

func TestSemaphore(t *testing.T) {
	leakcheck.Check(t)
	ctx := context.Background()
	s := gostd.NewSemaphore(3)
	if err := s.Acquire(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if s.TryAcquire(2) {
		t.Fatal("TryAcquire(2) succeeded with 1 permit free")
	}
	if err := s.Acquire(ctx, 4); err == nil {
		t.Fatal("Acquire(4) on a semaphore of 3 did not fail")
	}
	if err := s.Acquire(soon(t), 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire(2) with 1 free: err = %v", err)
	}
	if !s.TryAcquire(1) {
		t.Fatal("a cancelled Acquire kept permits")
	}
	s.Release(3)
	mustPanic(t, "releasing more permits than held", func() { s.Release(1) })
}

func TestWaitGroup(t *testing.T) {
	leakcheck.Check(t)
	wg := gostd.NewWaitGroup()
	if err := wg.Wait(context.Background()); err != nil {
		t.Fatalf("Wait at zero: %v", err)
	}
	wg.Add(2)
	if err := wg.Wait(soon(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait at 2: err = %v", err)
	}
	done := make(chan error)
	go func() { done <- wg.Wait(context.Background()) }()
	wg.Done()
	wg.Done()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mustPanic(t, "a negative counter", wg.Done)
	wg.Add(1) // reusable after reaching zero
	wg.Done()
}

func TestOnce(t *testing.T) {
	leakcheck.Check(t)
	o := gostd.NewOnce()
	var runs atomic.Int32
	var wg sync.WaitGroup
	results := make([]string, 8)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := o.Do(context.Background(), func() (json.RawMessage, error) {
				runs.Add(1)
				time.Sleep(10 * time.Millisecond)
				return json.RawMessage(`"ready"`), nil
			})
			if err != nil {
				t.Error(err)
			}
			results[i] = string(v)
		}()
	}
	wg.Wait()
	if runs.Load() != 1 {
		t.Fatalf("f ran %d times", runs.Load())
	}
	for _, r := range results {
		if r != `"ready"` {
			t.Fatalf("results = %v", results)
		}
	}

	failed := gostd.NewOnce()
	boom := errors.New("boom")
	if _, err := failed.Do(context.Background(), func() (json.RawMessage, error) { return nil, boom }); err != boom {
		t.Fatalf("first Do: err = %v", err)
	}
	if _, err := failed.Do(context.Background(), func() (json.RawMessage, error) { return json.RawMessage("1"), nil }); err != boom {
		t.Fatalf("second Do ran again or lost the error: %v", err)
	}
}

func TestContext(t *testing.T) {
	leakcheck.Check(t)
	parent := gostd.NewContext(nil)
	child := gostd.NewContext(parent)
	if child.Err() != nil {
		t.Fatal("new context is already cancelled")
	}
	parent.Cancel()
	select {
	case <-child.Done():
	case <-time.After(time.Second):
		t.Fatal("cancelling the parent did not cancel the child")
	}
	if child.Context().Err() == nil {
		t.Fatal("Context() is not the cancelled context")
	}
}

func TestGoChan(t *testing.T) {
	leakcheck.Check(t)
	ctx := context.Background()
	ch := gostd.NewChan[int](2)
	if err := ch.Send(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if ok, err := ch.TrySend(2); !ok || err != nil {
		t.Fatalf("TrySend into free buffer = %v, %v", ok, err)
	}
	if ok, _ := ch.TrySend(3); ok {
		t.Fatal("TrySend into a full buffer succeeded")
	}
	if err := ch.Send(soon(t), 3); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send into a full buffer: err = %v", err)
	}

	// A sender blocked on a full buffer gets ErrChanClosed when it closes.
	blocked := make(chan error)
	go func() { blocked <- ch.Send(ctx, 3) }()
	time.Sleep(10 * time.Millisecond)
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-blocked; !errors.Is(err, gostd.ErrChanClosed) {
		t.Fatalf("blocked Send after Close: err = %v", err)
	}
	if err := ch.Close(); !errors.Is(err, gostd.ErrChanClosed) {
		t.Fatalf("second Close: err = %v", err)
	}
	if _, err := ch.TrySend(4); !errors.Is(err, gostd.ErrChanClosed) {
		t.Fatalf("TrySend after Close: err = %v", err)
	}
	// Receivers drain the buffer, then see the channel closed.
	var got []int
	for v := range ch.C() {
		got = append(got, v)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("drained %v, want [1 2]", got)
	}
	if _, ok := ch.Recv(ctx); ok {
		t.Fatal("Recv on a closed, drained channel reported ok")
	}
}

// TestChanCloseRace sends from many goroutines while another closes the
// channel. No send may panic, and every send that reports success must be
// received.
func TestChanCloseRace(t *testing.T) {
	leakcheck.Check(t)
	for range 50 {
		ch := gostd.NewChan[int](4)
		var sent atomic.Int64
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					err := ch.Send(context.Background(), 1)
					if errors.Is(err, gostd.ErrChanClosed) {
						return
					}
					if err != nil {
						t.Error(err)
						return
					}
					sent.Add(1)
				}
			}()
		}
		var received int64
		recvDone := make(chan struct{})
		go func() {
			defer close(recvDone)
			for range ch.C() {
				received++
			}
		}()
		time.Sleep(time.Millisecond)
		ch.Close()
		wg.Wait()
		<-recvDone
		if received != sent.Load() {
			t.Fatalf("sent %d, received %d", sent.Load(), received)
		}
	}
}

func TestSliceAndMap(t *testing.T) {
	leakcheck.Check(t)
	s := gostd.NewSlice[string]()
	if n := s.Push("a", "b", "c"); n != 3 {
		t.Fatalf("Push returned %d", n)
	}
	if v, ok := s.RemoveAt(1); !ok || v != "b" {
		t.Fatalf("RemoveAt(1) = %q, %v", v, ok)
	}
	if old, ok := s.Set(1, "z"); !ok || old != "c" {
		t.Fatalf("Set(1) = %q, %v", old, ok)
	}
	if _, ok := s.Set(5, "x"); ok {
		t.Fatal("Set out of range succeeded")
	}
	if v, ok := s.Pop(); !ok || v != "z" {
		t.Fatalf("Pop = %q, %v", v, ok)
	}
	if vs := s.Values(); len(vs) != 1 || vs[0] != "a" {
		t.Fatalf("Values = %v", vs)
	}

	m := gostd.NewMap[string, int]()
	m.Set("a", 1)
	if old, had := m.Set("a", 2); !had || old != 1 {
		t.Fatalf("Set over a = %d, %v", old, had)
	}
	if v, ok := m.Get("a"); !ok || v != 2 || !m.Has("a") || m.Len() != 1 {
		t.Fatalf("Get(a) = %d, %v", v, ok)
	}
	if _, had := m.Delete("a"); !had || m.Has("a") {
		t.Fatal("Delete(a) did not remove it")
	}
}
