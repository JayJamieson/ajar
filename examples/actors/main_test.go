// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
)

var quiet = slog.New(slog.DiscardHandler)

func start(t *testing.T, cfg Config) *System {
	t.Helper()
	cfg.Log = quiet
	sys, err := newCounters(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sys.Close() })
	return sys
}

func send(t *testing.T, sys *System, id, method string, args ...json.RawMessage) json.RawMessage {
	t.Helper()
	out, err := sys.Send(context.Background(), id, method, args...)
	if err != nil {
		t.Fatalf("%s.%s: %v", id, method, err)
	}
	return out
}

func count(t *testing.T, sys *System, id string) int {
	t.Helper()
	n, err := getCount(context.Background(), sys, id)
	if err != nil {
		t.Fatalf("%s.get: %v", id, err)
	}
	return n
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

func TestObjectsKeepSeparateState(t *testing.T) {
	leakcheck.Check(t)
	sys := start(t, Config{})
	send(t, sys, "a", "increment")
	send(t, sys, "a", "increment")
	send(t, sys, "b", "increment")
	if a, b := count(t, sys, "a"), count(t, sys, "b"); a != 2 || b != 1 {
		t.Fatalf("a = %d, b = %d, want 2 and 1", a, b)
	}
}

func TestMessagesToOneObjectRunOneAtATime(t *testing.T) {
	leakcheck.Check(t)
	sys := start(t, Config{})
	const senders = 40
	got := make([]int, senders)
	var wg sync.WaitGroup
	for i := range senders {
		wg.Go(func() {
			out, err := sys.Send(context.Background(), "a", "increment")
			if err == nil {
				err = json.Unmarshal(out, &got[i])
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	slices.Sort(got)
	for i, n := range got {
		if n != i+1 {
			t.Fatalf("increments returned %v, want each of 1 to %d once", got, senders)
		}
	}
	if n := count(t, sys, "a"); n != senders {
		t.Fatalf("a = %d after %d increments", n, senders)
	}
}

func TestRunawayMethodPoisonsOnlyItsObject(t *testing.T) {
	leakcheck.Check(t)
	sys := start(t, Config{Limits: limits.Call{Deadline: 200 * time.Millisecond}})
	send(t, sys, "a", "increment")
	send(t, sys, "a", "increment")
	send(t, sys, "b", "increment")
	aBefore, bBefore := send(t, sys, "a", "sandboxId"), send(t, sys, "b", "sandboxId")

	_, err := sys.Send(context.Background(), "a", "spin")
	if !errors.Is(err, sandbox.ErrDeadline) {
		t.Fatalf("a.spin() = %v, want ErrDeadline", err)
	}
	if n := count(t, sys, "a"); n != 2 {
		t.Fatalf("a = %d after its sandbox was replaced, want 2", n)
	}
	if aAfter := send(t, sys, "a", "sandboxId"); string(aAfter) == string(aBefore) {
		t.Fatalf("a still runs in sandbox %s after it was poisoned", aAfter)
	}
	if bAfter := send(t, sys, "b", "sandboxId"); string(bAfter) != string(bBefore) {
		t.Fatalf("b moved from sandbox %s to %s when a was poisoned", bBefore, bAfter)
	}
	if n := send(t, sys, "a", "increment"); string(n) != "3" {
		t.Fatalf("a.increment() in the rebuilt sandbox = %s, want 3", n)
	}
}

func TestAlarmFiresWhenItsTimePasses(t *testing.T) {
	leakcheck.Check(t)
	clk := clock.NewFake(time.Unix(0, 0))
	sys := start(t, Config{Clock: clk})
	for range 3 {
		send(t, sys, "a", "increment")
	}
	send(t, sys, "b", "increment")
	send(t, sys, "a", "scheduleReset", json.RawMessage(`{"ms":5000}`))
	eventually(t, "the ticker waits on the clock", func() bool { return clk.Timers() == 1 })

	clk.Advance(4999 * time.Millisecond)
	if n := count(t, sys, "a"); n != 3 {
		t.Fatalf("a = %d one millisecond before its alarm, want 3", n)
	}
	clk.Advance(time.Millisecond)
	eventually(t, "a's alarm resets it", func() bool { return count(t, sys, "a") == 0 })
	if n := count(t, sys, "b"); n != 1 {
		t.Fatalf("b = %d after a's alarm, want 1", n)
	}
}

func TestCloseStopsEverything(t *testing.T) {
	leakcheck.Check(t)
	clk := clock.NewFake(time.Unix(0, 0))
	sys, err := newCounters(Config{Clock: clk, Limits: limits.Call{Deadline: time.Minute}, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	send(t, sys, "a", "increment")
	spun := make(chan error, 1)
	go func() {
		_, err := sys.Send(context.Background(), "a", "spin")
		spun <- err
	}()
	send(t, sys, "b", "increment")
	send(t, sys, "b", "scheduleReset", json.RawMessage(`{"ms":60000}`))
	eventually(t, "the ticker waits on the clock", func() bool { return clk.Timers() == 1 })

	closed := time.Now()
	sys.Close()
	if err := <-spun; err == nil {
		t.Fatal("a.spin() returned no error after Close")
	}
	if d := time.Since(closed); d > 10*time.Second {
		t.Fatalf("Close took %v with a running method; it should interrupt it", d)
	}
	if _, err := sys.Send(context.Background(), "b", "get"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Send after Close = %v, want ErrClosed", err)
	}
	sys.Close()
}

func TestSession(t *testing.T) {
	leakcheck.Check(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rep, err := run(ctx, io.Discard, 100*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(rep.SpinErr, sandbox.ErrDeadline) || !rep.Rebuilt || rep.A != 3 || rep.B != 1 || rep.AlarmAfter < 50*time.Millisecond {
		t.Fatalf("session reported %+v", rep)
	}
}
