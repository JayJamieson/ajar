// SPDX-License-Identifier: MIT

package gostd_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// Event is the element type of a channel Go grants to JavaScript.
type Event struct {
	Kind string `json:"kind"`
	ID   int64  `json:"id"`
}

// A Go goroutine reads a granted channel that JavaScript writes to.
func TestGoReadsGrantedChannel(t *testing.T) {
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

// Closing a sandbox releases a held lock and cancels a pending recv.
func TestCloseReleasesAndCancels(t *testing.T) {
	leakcheck.Check(t)
	holdAndWait(t, func(t *testing.T, sb sandbox.Sandbox) { sb.Close() })
}

// Poisoning releases the same way, before the poisoning call returns.
func TestPoisonReleasesAndCancels(t *testing.T) {
	leakcheck.Check(t)
	holdAndWait(t, func(t *testing.T, sb sandbox.Sandbox) {
		if _, err := sb.Call(sbtest.Context(t), "spin"); !errors.Is(err, sandbox.ErrDeadline) {
			t.Fatalf("spin: err = %v, want ErrDeadline", err)
		}
	})
}

// While the sandbox lives, its pending recv takes a value Go sends.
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
