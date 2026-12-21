// SPDX-License-Identifier: MIT

// Command actors runs Durable-Objects-style actors: one sandbox per object id,
// a Go channel as each object's mailbox, an app:storage host module over the
// consumer's store, and a ticker that calls an object's alarm() once its
// stored alarm time passes. A method that runs past its deadline poisons only
// its own object's sandbox; the next message rebuilds it, and the object's
// state survives because it lives in the store.
//
//	go run ./examples/actors -deadline 200ms -alarm 300ms
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"time"

	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

//go:embed objects
var objects embed.FS

func newCounters(cfg Config) (*System, error) {
	scripts, err := fs.Sub(objects, "objects")
	if err != nil {
		return nil, err
	}
	cfg.Store = NewMemStore()
	cfg.Source = source.FS(scripts)
	cfg.Entry = "counter.js"
	return NewSystem(cfg), nil
}

// report is what the session in run observed.
type report struct {
	A, B       int
	SpinErr    error
	Rebuilt    bool
	AlarmAfter time.Duration
}

// run plays a short session against counter objects "a" and "b" on the real
// clock, writing each step to w.
func run(ctx context.Context, w io.Writer, deadline, alarmDelay time.Duration) (report, error) {
	var rep report
	sys, err := newCounters(Config{Limits: limits.Call{Deadline: deadline}})
	if err != nil {
		return rep, err
	}
	defer sys.Close()
	send := func(id, method string, args ...json.RawMessage) (json.RawMessage, error) {
		out, err := sys.Send(ctx, id, method, args...)
		if err == nil {
			fmt.Fprintf(w, "%s.%s() -> %s\n", id, method, out)
		}
		return out, err
	}
	for range 3 {
		if _, err := send("a", "increment"); err != nil {
			return rep, err
		}
	}
	if _, err := send("b", "increment"); err != nil {
		return rep, err
	}
	before, err := send("a", "sandboxId")
	if err != nil {
		return rep, err
	}
	_, rep.SpinErr = send("a", "spin")
	fmt.Fprintf(w, "a.spin() failed: %v\n", rep.SpinErr)
	after, err := send("a", "sandboxId")
	if err != nil {
		return rep, err
	}
	rep.Rebuilt = string(before) != string(after)
	if rep.A, err = getCount(ctx, sys, "a"); err != nil {
		return rep, err
	}
	fmt.Fprintf(w, "a.get() -> %d in a rebuilt sandbox\n", rep.A)

	ms, _ := json.Marshal(map[string]int64{"ms": alarmDelay.Milliseconds()})
	if _, err := send("a", "scheduleReset", ms); err != nil {
		return rep, err
	}
	start := time.Now()
	for {
		n, err := getCount(ctx, sys, "a")
		if err != nil {
			return rep, err
		}
		if n == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return rep, fmt.Errorf("alarm never reset a: %w", ctx.Err())
		case <-time.After(alarmDelay / 10):
		}
	}
	rep.AlarmAfter = time.Since(start)
	fmt.Fprintf(w, "a's alarm fired after %v: a.get() -> 0\n", rep.AlarmAfter.Round(time.Millisecond))
	if rep.B, err = getCount(ctx, sys, "b"); err != nil {
		return rep, err
	}
	fmt.Fprintf(w, "b.get() -> %d\n", rep.B)
	return rep, nil
}

func getCount(ctx context.Context, sys *System, id string) (int, error) {
	out, err := sys.Send(ctx, id, "get")
	if err != nil {
		return 0, err
	}
	var n int
	return n, json.Unmarshal(out, &n)
}

func main() {
	deadline := flag.Duration("deadline", 200*time.Millisecond, "wall time each message may run")
	alarm := flag.Duration("alarm", 300*time.Millisecond, "delay a.scheduleReset asks for")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rep, err := run(ctx, os.Stdout, *deadline, *alarm)
	if err != nil {
		log.Fatal(err)
	}
	if !errors.Is(rep.SpinErr, sandbox.ErrDeadline) || !rep.Rebuilt {
		log.Fatalf("a.spin() should poison a's sandbox and the next message rebuild it: %v, rebuilt %v", rep.SpinErr, rep.Rebuilt)
	}
	fmt.Printf("actors: a kept its count of %d through a poisoned call and its alarm reset it after %v; b kept %d\n",
		rep.A, rep.AlarmAfter.Round(time.Millisecond), rep.B)
}
