// SPDX-License-Identifier: MIT

// Command tickloop runs a game-style simulation in a sandbox with a fake clock
// and a seeded random source, so the same seed always produces the same run.
//
//	go run ./examples/tickloop -seed 1 -ticks 1200
package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

//go:embed game
var game embed.FS

// Spawn is what the script asks the world to create.
type Spawn struct {
	Kind string `json:"kind"`
	X    int    `json:"x"`
	Wave int    `json:"wave"`
}

// Spawned is a Spawn with the tick and game time it happened at.
type Spawned struct {
	Spawn
	Tick int
	At   time.Duration
}

// world is the game state the script changes through game:world.
type world struct {
	mu      sync.Mutex
	clk     *clock.Fake
	start   time.Time
	tick    int
	spawned []Spawned
}

func (w *world) module() *host.Module {
	return host.NewModule("game:world").Func("spawn", host.Fn(func(_ context.Context, s Spawn) (struct{}, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.spawned = append(w.spawned, Spawned{Spawn: s, Tick: w.tick, At: w.clk.Now().Sub(w.start)})
		return struct{}{}, nil
	}))
}

// run plays ticks frames of 16 ms with the random source seeded by seed and
// returns what the script spawned.
func run(ctx context.Context, seed byte, ticks int) ([]Spawned, error) {
	scripts, err := fs.Sub(game, "game")
	if err != nil {
		return nil, err
	}
	start := time.Unix(0, 0)
	clk := clock.NewFake(start)
	w := &world{clk: clk, start: start}
	sb, err := sandbox.New(sandbox.Config{
		Clock:   clk,
		Rand:    rand.NewChaCha8([32]byte{seed}),
		Source:  source.FS(scripts),
		Globals: []sandbox.Installer{platform.Core(), w.module()},
	})
	if err != nil {
		return nil, err
	}
	defer sb.Close()
	if err := sb.Load(ctx, "main.js"); err != nil {
		return nil, err
	}
	frame := json.RawMessage(`{"dt":16}`)
	for tick := 1; tick <= ticks; tick++ {
		w.mu.Lock()
		w.tick = tick
		w.mu.Unlock()
		clk.Advance(16 * time.Millisecond)
		if _, err := sb.Call(ctx, "update", frame); err != nil {
			return nil, fmt.Errorf("tick %d: %w", tick, err)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.spawned, nil
}

func main() {
	seed := flag.Uint("seed", 1, "first byte of the ChaCha8 seed")
	ticks := flag.Int("ticks", 1200, "frames of 16 ms to play")
	flag.Parse()
	spawned, err := run(context.Background(), byte(*seed), *ticks)
	if err != nil {
		log.Fatal(err)
	}
	for _, s := range spawned {
		fmt.Printf("tick %4d  %6v  spawn %s at x=%d (wave %d)\n", s.Tick, s.At, s.Kind, s.X, s.Wave)
	}
	fmt.Printf("tickloop: %d ticks, %d spawns, seed %d\n", *ticks, len(spawned), *seed)
}
