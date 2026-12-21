// SPDX-License-Identifier: MIT

package gostd_test

// The M2 demo criteria from docs/M2.md.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// crawlJS is the design's worker-pool example, unchanged.
const crawlJS = `import * as go from "ajar:go";
import { fetchPage } from "app:pages";

export async function crawl(urls) {
  const jobs = go.chan({ cap: 16 });
  const results = go.map();
  const gate = go.semaphore(4);

  async function worker() {
    for await (const url of jobs) {
      const release = await gate.acquire();
      try { results.set(url, await fetchPage({ url })); }
      finally { release(); }
    }
  }

  const workers = Array.from({ length: 8 }, worker);
  for (const url of urls) await jobs.send(url);
  jobs.close();
  await Promise.all(workers);
  return results.size;
}
`

// Demo 1: the worker pool runs, every URL is fetched, and the semaphore keeps
// at most 4 fetches running at once.
func TestDemo1WorkerPool(t *testing.T) {
	leakcheck.Check(t)
	var running, peak, calls atomic.Int32
	type page struct {
		URL string `json:"url"`
	}
	pages := host.NewModule("app:pages").Func("fetchPage", host.Fn(func(ctx context.Context, p page) (string, error) {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		calls.Add(1)
		select {
		case <-time.After(3 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return "<html>" + p.URL + "</html>", nil
	}))
	dir := sbtest.WriteDir(t, map[string]string{"crawl.js": crawlJS})
	sb := sbtest.New(t, sandbox.Config{
		Source:  source.Dir(dir),
		Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{}), pages},
	})
	sbtest.Load(t, sb, "crawl.js")
	urls := make([]string, 50)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://example.com/%d", i)
	}
	if got := sbtest.Call(t, sb, "crawl", urls); got != "50" {
		t.Fatalf("crawl returned %s, want 50", got)
	}
	if calls.Load() != 50 {
		t.Fatalf("fetchPage ran %d times, want 50", calls.Load())
	}
	if p := peak.Load(); p > 4 || p < 2 {
		t.Fatalf("at most %d fetches ran at once; want between 2 and the semaphore's 4", p)
	}
	t.Logf("50 pages crawled by 8 workers, at most %d fetches at once", peak.Load())
}

// Event is the design's shared-channel element type.
type Event struct {
	Kind string `json:"kind"`
	ID   int64  `json:"id"`
}

// Demo 2: a Go goroutine reads a granted channel that JavaScript writes to.
func TestDemo2GoReadsGrantedChannel(t *testing.T) {
	leakcheck.Check(t)
	inbox := gostd.NewChan[Event](256)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `
		import { inbox } from "ajar:go/granted";

		export async function onSave(doc) {
		  await inbox.send({ kind: "saved", id: doc.id });
		}
	`})
	sb := sbtest.New(t, sandbox.Config{
		Source:  source.Dir(dir),
		Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{Grant: map[string]any{"inbox": inbox}})},
	})
	sbtest.Load(t, sb, "main.js")

	ctx, cancel := context.WithCancel(sbtest.Context(t))
	defer cancel()
	got := make(chan []Event)
	go func() {
		var evs []Event
		for len(evs) < 10 {
			ev, ok := inbox.Recv(ctx)
			if !ok {
				break
			}
			evs = append(evs, ev)
		}
		got <- evs
	}()
	for i := range 10 {
		sbtest.Call(t, sb, "onSave", map[string]any{"id": i})
	}
	evs := <-got
	if len(evs) != 10 {
		t.Fatalf("Go received %d events, want 10", len(evs))
	}
	for i, ev := range evs {
		if ev != (Event{Kind: "saved", ID: int64(i)}) {
			t.Fatalf("event %d = %+v", i, ev)
		}
	}
}

// holdAndWaitJS locks the granted mutex and leaves a recv pending on the
// granted unbuffered channel.
const holdAndWaitJS = `
	import { mu, ch } from "ajar:go/granted";
	export async function hold() { await mu.lock(); }
	export function wait() { ch.recv().then((r) => { globalThis.got = r.value; }); }
	export function got() { return globalThis.got ?? null; }
	export function spin() { for (;;) {} }
`

// endSandbox is a way for a sandbox to end: Close, or poisoning by a deadline.
type endSandbox func(t *testing.T, sb sandbox.Sandbox)

func holdAndWait(t *testing.T, end endSandbox) {
	mu := gostd.NewMutex()
	ch := gostd.NewChan[string](0)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": holdAndWaitJS})
	sb := sbtest.New(t, sandbox.Config{
		Source:  source.Dir(dir),
		Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{Grant: map[string]any{"mu": mu, "ch": ch}})},
		Limits:  limits.Call{Deadline: 200 * time.Millisecond},
	})
	sbtest.Load(t, sb, "main.js")
	sbtest.Call(t, sb, "hold")
	if mu.TryLock() {
		t.Fatal("Go took the mutex that the script holds")
	}
	sbtest.Call(t, sb, "wait")

	end(t, sb)

	if !mu.TryLock() {
		t.Fatal("the mutex is still held after the sandbox ended")
	}
	mu.Unlock()
	if ok, err := ch.TrySend("late"); ok || err != nil {
		t.Fatalf("TrySend after the sandbox ended = %v, %v; want no receiver left", ok, err)
	}
}

// Demo 3: closing a sandbox releases a held lock and cancels a pending recv.
func TestDemo3CloseReleasesAndCancels(t *testing.T) {
	leakcheck.Check(t)
	holdAndWait(t, func(t *testing.T, sb sandbox.Sandbox) { sb.Close() })
}

// Demo 4: poisoning releases the same way, before the poisoning call returns.
func TestDemo4PoisonReleasesAndCancels(t *testing.T) {
	leakcheck.Check(t)
	holdAndWait(t, func(t *testing.T, sb sandbox.Sandbox) {
		if _, err := sb.Call(sbtest.Context(t), "spin"); !errors.Is(err, sandbox.ErrDeadline) {
			t.Fatalf("spin: err = %v, want ErrDeadline", err)
		}
	})
}

// The control for demos 3 and 4: while the sandbox lives, its pending recv
// takes a value Go sends.
func TestPendingRecvReceivesWhileAlive(t *testing.T) {
	leakcheck.Check(t)
	mu := gostd.NewMutex()
	ch := gostd.NewChan[string](0)
	dir := sbtest.WriteDir(t, map[string]string{"main.js": holdAndWaitJS})
	sb := sbtest.New(t, sandbox.Config{
		Source:  source.Dir(dir),
		Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{Grant: map[string]any{"mu": mu, "ch": ch}})},
	})
	sbtest.Load(t, sb, "main.js")
	sbtest.Call(t, sb, "wait")
	if err := ch.Send(sbtest.Context(t), "hello"); err != nil {
		t.Fatal(err)
	}
	if err := sb.Run(sbtest.Context(t)); err != nil {
		t.Fatal(err)
	}
	if got := sbtest.Call(t, sb, "got"); got != `"hello"` {
		t.Fatalf("the script received %s, want \"hello\"", got)
	}
}
