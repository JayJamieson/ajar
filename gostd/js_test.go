// SPDX-License-Identifier: MIT

package gostd_test

import (
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// prelude is imported by every test script. name(f) runs f and returns the
// class of what it throws or rejects with, or "ok".
const prelude = `
import * as go from "ajar:go";
export { go };
export const name = async (f) => {
	try { await f(); return "ok"; } catch (e) { return e.name + (e.code ? ":" + e.code : ""); }
};
export const tick = () => new Promise((r) => setTimeout(r, 1));
`

func newGo(t *testing.T, opts gostd.Options, script string, cfg ...func(*sandbox.Config)) sandbox.Sandbox {
	t.Helper()
	dir := sbtest.WriteDir(t, map[string]string{
		"prelude.js": prelude,
		"main.js":    `import { go, name, tick } from "./prelude.js";` + "\n" + script,
	})
	c := sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{platform.Core(), gostd.Install(opts)}}
	for _, f := range cfg {
		f(&c)
	}
	sb := sbtest.New(t, c)
	sbtest.Load(t, sb, "main.js")
	return sb
}

// expect calls each exported function and compares its JSON result.
func expect(t *testing.T, sb sandbox.Sandbox, cases map[string]string) {
	t.Helper()
	for fn, want := range cases {
		if got := sbtest.Call(t, sb, fn); got != want {
			t.Errorf("%s() = %s\n\twant %s", fn, got, want)
		}
	}
	if sb.Poisoned() {
		t.Fatal("the sandbox was poisoned")
	}
}

func TestJSSlice(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export function basics() {
			const s = go.slice();
			s.push({ a: 1 }); s.push("two"); s.push(3);
			const r = [s.len, s.at(0), s.at(-1), s.at(9)];
			s.set(1, "TWO");
			r.push(s.removeAt(0), s.pop(), s.toArray(), s.pop(), s.pop());
			return r;
		}
		export async function errors() {
			const s = go.slice("int64");
			return [
				await name(() => s.push("1")),
				await name(() => s.push(1.5)),
				await name(() => s.set(0, 1)),
				await name(() => s.removeAt(0)),
				await name(() => s.at("x")),
				await name(() => go.slice("uint8")),
			];
		}
		export function int64() {
			const s = go.slice("int64");
			s.push(2n ** 60n); s.push(-7); s.push(9007199254740991n);
			return s.toArray();
		}
		export function bytes() {
			const s = go.slice("bytes");
			s.push(new Uint8Array([1, 2, 3]));
			return s.at(0);
		}
		export async function freed() {
			const s = go.slice();
			s.free();
			s.free();
			let disposed;
			{ using d = go.slice(); disposed = d; }
			return [await name(() => s.len), await name(() => disposed.push(1))];
		}
		export function clear() {
			const s = go.slice("string");
			s.push("a"); s.push("b"); s.clear();
			return [s.len, s.toArray()];
		}
	`)
	expect(t, sb, map[string]string{
		"basics": `[3,{"a":1},3,null,{"a":1},3,["TWO"],"TWO",null]`,
		"errors": `["TypeError","TypeError","RangeError","RangeError","TypeError","TypeError"]`,
		"int64":  `["1152921504606846976",-7,9007199254740991]`,
		"bytes":  `"AQID"`,
		"freed":  `["TypeError","TypeError"]`,
		"clear":  `[0,[]]`,
	})
}

func TestJSMap(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export function basics() {
			const m = go.map();
			m.set("b", 2).set("a", { x: 1 }).set(1, "one").set(true, "yes");
			const r = [m.size, m.get("a"), m.get(1), m.get("1"), m.has("b"), m.delete("b"), m.delete("b"), m.has("b")];
			r.push(m.keys(), m.entries());
			return r;
		}
		export async function errors() {
			const m = go.map("string");
			return [
				await name(() => m.set({}, "x")),
				await name(() => m.set("k", 1)),
				await name(() => m.get(NaN)),
			];
		}
	`)
	expect(t, sb, map[string]string{
		"basics": `[4,{"x":1},"one",null,true,true,false,false,["a",1,true],[["a",{"x":1}],[1,"one"],[true,"yes"]]]`,
		"errors": `["TypeError","TypeError","TypeError"]`,
	})
}

func TestJSChan(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export async function buffered() {
			const c = go.chan({ cap: 2, kind: "string" });
			await c.send("a");
			const r = [c.trySend("b"), c.trySend("c"), c.len, c.cap];
			r.push(await c.recv(), c.tryRecv(), c.tryRecv());
			return r;
		}
		export async function closed() {
			const c = go.chan({ cap: 1 });
			await c.send(1);
			c.close();
			return [
				await c.recv(), await c.recv(),
				await name(() => c.send(2)),
				await name(() => c.trySend(2)),
				await name(() => c.close()),
			];
		}
		export async function unbuffered() {
			const c = go.chan();
			const got = [];
			const reader = (async () => { for await (const v of c) got.push(v); })();
			for (let i = 0; i < 5; i++) await c.send(i);
			c.close();
			await reader;
			return got;
		}
		export async function blockedSendThenClose() {
			const c = go.chan();
			const p = name(() => c.send("x"));
			await tick();
			c.close();
			return await p;
		}
		export async function freePending() {
			const c = go.chan();
			const p = name(() => c.recv());
			await tick();
			c.free();
			return await p;
		}
		export async function badCap() {
			return [await name(() => go.chan({ cap: -1 })), await name(() => go.chan({ cap: 1.5 })), await name(() => go.chan({ cap: 2 ** 30 }))];
		}
	`)
	expect(t, sb, map[string]string{
		"buffered":             `[true,false,2,2,{"value":"a","ok":true},{"value":"b","ok":true},null]`,
		"closed":               `[{"value":1,"ok":true},{"ok":false},"TypeError","TypeError","TypeError"]`,
		"unbuffered":           `[0,1,2,3,4]`,
		"blockedSendThenClose": `"TypeError"`,
		"freePending":          `"GoCancelled"`,
		"badCap":               `["RangeError","TypeError","RangeError"]`,
	})
}

func TestSelect(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export async function ready() {
			const a = go.chan({ cap: 1 }), b = go.chan({ cap: 1 });
			await b.send("from b");
			return await go.select([{ recv: a }, { recv: b }]);
		}
		export async function send() {
			const a = go.chan({ cap: 1 });
			const r = await go.select([{ send: a, value: 42 }]);
			return [r, await a.recv()];
		}
		export async function after() {
			const a = go.chan();
			return await go.select([{ recv: a }, { after: 5 }]);
		}
		export async function closedRecv() {
			const a = go.chan();
			a.close();
			return await go.select([{ recv: a }]);
		}
		export async function sendOnClosed() {
			const a = go.chan({ cap: 1 }), b = go.chan({ cap: 1 });
			a.close();
			await b.send(1);
			return await name(() => go.select([{ send: a, value: 1 }, { recv: b }]));
		}
		export async function loserKeepsValue() {
			const a = go.chan({ cap: 1 }), b = go.chan({ cap: 1 });
			await a.send("a");
			await b.send("b");
			const r = await go.select([{ recv: a }, { recv: b }]);
			return [r.ok, a.len + b.len];
		}
		export async function withContext() {
			const ctx = go.context();
			const p = name(() => go.select([{ recv: go.chan() }], { ctx }));
			await tick();
			ctx.cancel();
			return await p;
		}
		export async function badCases() {
			return [await name(() => go.select([])), await name(() => go.select([{}])), await name(() => go.select([{ recv: {} }]))];
		}
	`)
	expect(t, sb, map[string]string{
		"ready":           `{"index":1,"value":"from b","ok":true}`,
		"send":            `[{"index":0,"ok":true},{"value":42,"ok":true}]`,
		"after":           `{"index":1,"ok":true}`,
		"closedRecv":      `{"index":0,"ok":false}`,
		"sendOnClosed":    `"TypeError"`,
		"loserKeepsValue": `[true,1]`,
		"withContext":     `"GoContextDone"`,
		"badCases":        `["TypeError","TypeError","TypeError"]`,
	})
}

func TestLocks(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export async function mutex() {
			const m = go.mutex();
			const order = [];
			await m.lock();
			const waiter = m.with(async () => { order.push("waiter"); return "result"; });
			await tick();
			order.push("holder");
			const r = [m.tryLock()];
			m.unlock();
			r.push(await waiter, order, m.tryLock(), await name(() => (m.unlock(), m.unlock())));
			return r;
		}
		export async function cancelled() {
			const m = go.mutex(), ctx = go.context();
			await m.lock();
			const p = name(() => m.lock({ ctx }));
			await tick();
			ctx.cancel();
			const r = [await p];
			m.unlock();
			r.push(m.tryLock());
			return r;
		}
		export async function freedWhileWaiting() {
			const m = go.mutex();
			await m.lock();
			const p = name(() => m.lock());
			await tick();
			m.free();
			return await p;
		}
		export async function rw() {
			const m = go.rwmutex();
			await m.rLock();
			const r = [m.tryRLock(), m.tryLock()];
			m.rUnlock(); m.rUnlock();
			r.push(m.tryLock(), m.tryRLock(), await name(() => m.rUnlock()));
			m.unlock();
			return r;
		}
		export async function semaphore() {
			const s = go.semaphore(3);
			const release = await s.acquire(2);
			const r = [s.tryAcquire(2), s.tryAcquire(1)];
			release(); release();
			r.push(s.tryAcquire(2), await name(() => s.release(5)), await name(() => s.acquire(4)), await name(() => s.acquire(0)));
			s.release(3);
			return r;
		}
		export async function wrongType() {
			const proto = (h) => Object.getPrototypeOf(h);
			return [
				await name(() => proto(go.rwmutex()).rLock.call(go.mutex())),
				await name(() => proto(go.mutex()).lock.call(go.semaphore(1))),
				await name(() => proto(go.semaphore(1)).acquire.call(go.rwmutex())),
				await name(() => proto(go.slice()).push.call(go.map(), 1)),
			];
		}
	`)
	expect(t, sb, map[string]string{
		"mutex":             `[false,"result",["holder","waiter"],true,"TypeError"]`,
		"cancelled":         `["GoContextDone",true]`,
		"freedWhileWaiting": `"GoCancelled"`,
		"rw":                `[true,false,true,false,"TypeError"]`,
		"semaphore":         `[false,true,true,"TypeError","RangeError","RangeError"]`,
		"wrongType":         `["TypeError","TypeError","TypeError","TypeError"]`,
	})
}

func TestWaitGroupOnceContext(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export async function waitGroup() {
			const wg = go.waitGroup();
			const done = [];
			wg.add(3);
			for (let i = 0; i < 3; i++) setTimeout(() => { done.push(i); wg.done(); }, 1);
			await wg.wait();
			return [done.length, await name(() => wg.done())];
		}
		export async function once() {
			const o = go.once();
			let runs = 0;
			const f = async () => { runs++; await tick(); return { n: runs }; };
			const all = await Promise.all([o.do(f), o.do(f), o.do(f)]);
			return [runs, all];
		}
		export async function onceThrows() {
			const o = go.once();
			const a = await name(() => o.do(() => { throw new RangeError("bad"); }));
			const b = await name(() => o.do(() => 1));
			return [a, b];
		}
		export async function context() {
			const parent = go.context();
			const child = go.context(parent);
			let fired = false;
			child.done.then(() => { fired = true; });
			await tick();
			const before = fired;
			parent.cancel();
			await child.done;
			return [before, fired];
		}
	`)
	expect(t, sb, map[string]string{
		"waitGroup":  `[3,"TypeError"]`,
		"once":       `[1,[{"n":1},{"n":1},{"n":1}]]`,
		"onceThrows": `["RangeError","RangeError"]`,
		"context":    `[false,true]`,
	})
}

// withTimeout and select's after follow the sandbox's clock: with a fake
// clock they fire only when it is advanced.
func TestFakeClockTimeouts(t *testing.T) {
	leakcheck.Check(t)
	clk := clock.NewFake(time.Unix(0, 0))
	sb := newGo(t, gostd.Options{}, `
		let result = "pending";
		export function start() {
			const ctx = go.context().withTimeout(10_000);
			name(() => go.chan().recv({ ctx })).then((r) => { result = r; });
		}
		export function result_() { return result; }
	`, func(c *sandbox.Config) { c.Clock = clk })
	sbtest.Call(t, sb, "start")
	time.Sleep(20 * time.Millisecond)
	if got := sbtest.Call(t, sb, "result_"); got != `"pending"` {
		t.Fatalf("before the fake clock moved, result = %s", got)
	}
	clk.Advance(10 * time.Second)
	if err := sb.Run(sbtest.Context(t)); err != nil {
		t.Fatal(err)
	}
	if got := sbtest.Call(t, sb, "result_"); got != `"GoContextDone"` {
		t.Fatalf("after advancing 10s, result = %s", got)
	}
}

func TestLimits(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{Limits: gostd.Limits{MaxHandles: 3, MaxElements: 4, MaxBytes: 20}}, `
		export async function handles() {
			const a = go.mutex(), b = go.mutex(), c = go.mutex();
			const over = await name(() => go.mutex());
			a.free();
			const again = await name(() => go.mutex().free());
			b.free(); c.free();
			return [over, again];
		}
		export async function elements() {
			const s = go.slice();
			for (let i = 0; i < 4; i++) s.push(i);
			const over = await name(() => s.push(4));
			const chanOver = await name(() => go.chan({ cap: 1 }));
			s.pop();
			const after = await name(() => s.push(4));
			s.free();
			return [over, chanOver, after, await name(() => go.chan({ cap: 4 }).free())];
		}
		export async function bytes() {
			const m = go.map();
			m.set("k", "0123456789");
			const over = await name(() => m.set("j", "0123456789"));
			const replace = await name(() => m.set("k", "short"));
			const c = go.chan({ cap: 1 });
			const sendBig = await name(() => c.send("0123456789"));
			await c.send("abcdefg");
			await c.recv();
			const again = await name(() => c.send("abcdefg"));
			m.free(); c.free();
			return [over, replace, sendBig, again];
		}
	`)
	expect(t, sb, map[string]string{
		"handles":  `["HostError:ERR_LIMIT_GO_HANDLES","ok"]`,
		"elements": `["HostError:ERR_LIMIT_GO_ELEMENTS","HostError:ERR_LIMIT_GO_ELEMENTS","ok","ok"]`,
		"bytes":    `["HostError:ERR_LIMIT_GO_BYTES","ok","HostError:ERR_LIMIT_GO_BYTES","ok"]`,
	})
}

type point struct {
	X int64 `json:"x"`
	Y int64 `json:"y"`
}

func TestGrantedTypes(t *testing.T) {
	leakcheck.Check(t)
	points := gostd.NewSlice[point]()
	points.Push(point{1, 2})
	counts := gostd.NewMap[string, int]()
	ids := gostd.NewChan[int64](4)
	sb := newGo(t, gostd.Options{Grant: map[string]any{"points": points, "counts": counts, "ids": ids}}, `
		import { points, counts, ids } from "ajar:go/granted";
		export async function run() {
			points.push({ x: 3, y: 4 });
			counts.set("a", 7);
			await ids.send(2n ** 62n);
			return [
				points.toArray(),
				await name(() => points.push({ x: "no" })),
				await name(() => counts.set(1, 1)),
				await name(() => ids.send("12")),
				counts.get("a"),
			];
		}
	`)
	expect(t, sb, map[string]string{
		"run": `[[{"x":1,"y":2},{"x":3,"y":4}],"TypeError","TypeError","TypeError",7]`,
	})
	if v, _ := counts.Get("a"); v != 7 {
		t.Errorf("Go sees counts[a] = %d", v)
	}
	if v, _ := ids.Recv(sbtest.Context(t)); v != 1<<62 {
		t.Errorf("Go received %d from ids", v)
	}
}

// Everything a sandbox holds of granted sync primitives is released when it
// closes: read locks, permits, WaitGroup adds and a running Once.
func TestCloseReleasesGrantedHolds(t *testing.T) {
	leakcheck.Check(t)
	rw := gostd.NewRWMutex()
	sem := gostd.NewSemaphore(2)
	wg := gostd.NewWaitGroup()
	once := gostd.NewOnce()
	parent := gostd.NewContext(nil)
	sb := newGo(t, gostd.Options{Grant: map[string]any{"rw": rw, "sem": sem, "wg": wg, "once": once, "parent": parent}}, `
		import { rw, sem, wg, once, parent } from "ajar:go/granted";
		export async function hold() {
			await rw.rLock();
			await sem.acquire(2);
			wg.add(2);
			once.do(() => new Promise(() => {}));
			go.context(parent).withTimeout(3_600_000);
		}
	`)
	sbtest.Call(t, sb, "hold")
	if rw.TryLock() || sem.TryAcquire(1) {
		t.Fatal("Go took what the script holds")
	}
	sb.Close()
	if !rw.TryLock() {
		t.Error("the read lock was not released")
	}
	if !sem.TryAcquire(2) {
		t.Error("the permits were not released")
	}
	if err := wg.Wait(sbtest.Context(t)); err != nil {
		t.Errorf("the WaitGroup adds were not undone: %v", err)
	}
	if _, err := once.Do(sbtest.Context(t), nil); err == nil || !strings.Contains(err.Error(), "GoCancelled") {
		t.Errorf("the running Once was not finished with GoCancelled: %v", err)
	}
	if parent.Err() != nil {
		t.Error("closing the sandbox cancelled a granted parent context")
	}
}

func TestInstallErrors(t *testing.T) {
	leakcheck.Check(t)
	for name, grant := range map[string]map[string]any{
		"bad name":      {"not-ok": gostd.NewMutex()},
		"reserved name": {"class": gostd.NewMutex()},
		"not gostd":     {"x": 42},
		"nil":           {"x": (*gostd.Mutex)(nil)},
		"bad elem type": {"x": gostd.NewChan[chan int](0)},
	} {
		sb, err := sandbox.New(sandbox.Config{Globals: []sandbox.Installer{gostd.Install(gostd.Options{Grant: grant})}})
		if err == nil {
			sb.Close()
			t.Errorf("%s: New accepted the grant", name)
		}
	}
}

func TestIndexed(t *testing.T) {
	leakcheck.Check(t)
	sb := newGo(t, gostd.Options{}, `
		export function slice() {
			const s = go.indexed(go.slice());
			s.push("a"); s.push("b");
			s[1] = "B";
			return [s[0], s[1], s[2], s.length, 1 in s, 2 in s, s.toArray()];
		}
		export function map() {
			const m = go.indexed(go.map());
			m.alpha = 1;
			m.set("beta", 2);
			delete m.alpha;
			m.gamma = 3;
			return [m.beta, m.alpha, "gamma" in m, Object.keys(m), typeof m.get, { ...m }];
		}
	`)
	expect(t, sb, map[string]string{
		"slice": `["a","B",null,2,true,false,["a","B"]]`,
		"map":   `[2,null,true,["beta","gamma"],"function",{"beta":2,"gamma":3}]`,
	})
}
