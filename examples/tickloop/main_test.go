// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
)

func TestSameSeedSameRun(t *testing.T) {
	leakcheck.Check(t)
	ctx := context.Background()
	first, err := run(ctx, 1, 1200)
	if err != nil {
		t.Fatal(err)
	}
	want := []Spawned{
		{Spawn{"slime", 3, 1}, 313, 5008 * time.Millisecond},
		{Spawn{"slime", 5, 2}, 626, 10016 * time.Millisecond},
		{Spawn{"slime", 2, 3}, 938, 15008 * time.Millisecond},
	}
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("seed 1 spawned %+v, want %+v", first, want)
	}
	again, err := run(ctx, 1, 1200)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, first) {
		t.Fatalf("seed 1 spawned %+v on the second run, %+v on the first", again, first)
	}
	other, err := run(ctx, 2, 1200)
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(other, first) {
		t.Fatalf("seed 2 spawned the same as seed 1: %+v", other)
	}
}
