// SPDX-License-Identifier: MIT

package gostd_test

// Self-deadlock: a Call that awaits something only its own sandbox could
// release returns ErrStalled at once instead of waiting for its deadline.

import (
	"errors"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
)

// stalls calls fn and requires ErrStalled within a second, with no deadline
// configured, and a sandbox that is still usable.
func stalls(t *testing.T, sb sandbox.Sandbox, fn string) {
	t.Helper()
	start := time.Now()
	_, err := sb.Call(sbtest.Context(t), fn)
	if !errors.Is(err, sandbox.ErrStalled) {
		t.Fatalf("%s: err = %v, want ErrStalled", fn, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("%s: ErrStalled took %v", fn, d)
	}
	if sb.Poisoned() {
		t.Fatalf("%s: the stall poisoned the sandbox", fn)
	}
}

func TestSelfDeadlockStalls(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		const m = go.mutex();
		let second;
		export async function lockTwice() { await m.lock(); second = m.lock(); await second; }
		export async function unlockAndWait() { m.unlock(); await second; return m.tryLock(); }

		export async function semaphore() {
			const s = go.semaphore(2);
			await s.acquire(2);
			await s.acquire(1);
		}
		export async function rwUpgrade() {
			const rw = go.rwmutex();
			await rw.rLock();
			await rw.lock();
		}
		export async function waitGroup() {
			const wg = go.waitGroup();
			wg.add(1);
			await wg.wait();
		}
		export async function onceWaitsOnItself() {
			const o = go.once();
			await o.do(() => o.do(() => 1));
		}
		export async function contextNeverCancelled() {
			await go.context().done;
		}
		export async function localContextOption() {
			const m2 = go.mutex(), ctx = go.context();
			await m2.lock();
			await m2.lock({ ctx });
		}
	`)
	for _, fn := range []string{"lockTwice", "semaphore", "rwUpgrade", "waitGroup", "onceWaitsOnItself", "contextNeverCancelled", "localContextOption"} {
		stalls(t, sb, fn)
	}
	// The stalled lock is still waiting; a later call releases it.
	if got := sbtest.Call(t, sb, "unlockAndWait"); got != "false" {
		t.Fatalf("unlockAndWait() = %s; want the stalled waiter to hold the lock", got)
	}
}

// Waits that something other than the sandbox's own JavaScript can end are
// not stalls.
func TestNotADeadlock(t *testing.T) {
	leakcheck.Check(t)
	mu := gostd.NewMutex()
	parent := gostd.NewContext(nil)
	sb := newGo(t, gostd.Options{Grant: map[string]any{"mu": mu, "parent": parent}}, `
		import { mu, parent } from "ajar:go/granted";
		export async function grantedHeldByGo() { await mu.lock(); mu.unlock(); return "locked"; }
		export async function timerReleases() {
			const m = go.mutex();
			await m.lock();
			setTimeout(() => m.unlock(), 20);
			await m.lock();
			return "locked";
		}
		export async function grantedContext() {
			const m = go.mutex();
			await m.lock();
			return await name(() => m.lock({ ctx: go.context(parent) }));
		}
	`)
	if err := mu.Lock(sbtest.Context(t)); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		mu.Unlock()
	}()
	if got := sbtest.Call(t, sb, "grantedHeldByGo"); got != `"locked"` {
		t.Fatalf("grantedHeldByGo() = %s", got)
	}
	if got := sbtest.Call(t, sb, "timerReleases"); got != `"locked"` {
		t.Fatalf("timerReleases() = %s", got)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		parent.Cancel()
	}()
	if got := sbtest.Call(t, sb, "grantedContext"); got != `"GoContextDone"` {
		t.Fatalf("grantedContext() = %s; a context Go can cancel must not stall", got)
	}
}

// Under a fake clock, a pending timer or a timeout can still end the wait,
// so the call waits for the clock to move rather than stalling.
func TestStallWithFakeClock(t *testing.T) {
	leakcheck.Check(t)
	clk := clock.NewFake(time.Unix(0, 0))
	sb := newGo(t, gostd.Options{}, `
		export async function timerUnlocks() {
			const m = go.mutex();
			await m.lock();
			setTimeout(() => m.unlock(), 10_000);
			await m.lock();
			return "locked";
		}
		export async function timeoutContext() {
			const m = go.mutex();
			await m.lock();
			return await name(() => m.lock({ ctx: go.context().withTimeout(10_000) }));
		}
		export async function noTimer() {
			const m = go.mutex();
			await m.lock();
			await m.lock();
		}
	`, func(c *sandbox.Config) { c.Clock = clk })

	for fn, want := range map[string]string{"timerUnlocks": `"locked"`, "timeoutContext": `"GoContextDone"`} {
		done := make(chan string, 1)
		go func() {
			out, err := sb.Call(sbtest.Context(t), fn)
			if err != nil {
				done <- err.Error()
				return
			}
			done <- string(out)
		}()
		// Wait until the call is blocked on the clock, then check it has
		// not stalled, and move the clock.
		deadline := time.Now().Add(5 * time.Second)
		for clk.Timers() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		select {
		case got := <-done:
			t.Fatalf("%s returned %s before the clock moved", fn, got)
		case <-time.After(20 * time.Millisecond):
		}
		clk.Advance(10 * time.Second)
		if got := <-done; got != want {
			t.Fatalf("%s() = %s, want %s", fn, got, want)
		}
	}
	stalls(t, sb, "noTimer")
}

// Run returns once only self-deadlocked waits are left.
func TestRunIdlesOnSelfDeadlock(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export function start() {
			const m = go.mutex();
			setTimeout(async () => { await m.lock(); await m.lock(); }, 1);
		}
	`)
	sbtest.Call(t, sb, "start")
	done := make(chan error, 1)
	go func() { done <- sb.Run(sbtest.Context(t)) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return with only a self-deadlocked wait pending")
	}
}

// Channel waits are not detected: a recv nothing will send to waits until
// the deadline (see docs/DECISIONS.md for why).
func TestChannelWaitIsNotDetected(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `export async function recv() { await go.chan().recv(); }`,
		func(c *sandbox.Config) { c.Limits = limits.Call{Deadline: 100 * time.Millisecond} })
	if _, err := sb.Call(sbtest.Context(t), "recv"); !errors.Is(err, sandbox.ErrDeadline) {
		t.Fatalf("recv on a channel nothing sends to: err = %v, want ErrDeadline", err)
	}
}

// A wait whose context the script has just cancelled is ending, not stuck,
// even before the cancellation reaches its goroutine.
func TestCancelledWaitIsNotAStall(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export async function run() {
			for (let i = 0; i < 300; i++) {
				const m = go.mutex(), ctx = go.context();
				await m.lock();
				const p = name(() => m.lock({ ctx }));
				ctx.cancel();
				const got = await p;
				if (got !== "GoContextDone") return i + ": " + got;
				m.free();
				ctx.free();
			}
			return "ok";
		}
		export async function freed() {
			for (let i = 0; i < 300; i++) {
				const m = go.mutex();
				await m.lock();
				const p = name(() => m.lock());
				m.free();
				const got = await p;
				if (got !== "GoCancelled") return i + ": " + got;
			}
			return "ok";
		}
	`)
	expect(t, sb, map[string]string{"run": `"ok"`, "freed": `"ok"`})
}

// A WaitGroup that reaches zero and is reused in the same turn has still
// released the waits pending on it.
func TestReusedWaitGroupIsNotAStall(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export async function run() {
			for (let i = 0; i < 50; i++) {
				const wg = go.waitGroup();
				wg.add(1);
				const p = wg.wait();
				await tick();
				wg.done();
				wg.add(1);
				await p;
				wg.done();
				wg.free();
			}
			return "ok";
		}
	`)
	expect(t, sb, map[string]string{"run": `"ok"`})
}
