// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/sandbox"
)

func TestGoReceivesEachSaveInOrder(t *testing.T) {
	leakcheck.Check(t)
	ctx := context.Background()
	a, err := start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var want []Event
	for id := range 20 {
		if err := a.save(ctx, id); err != nil {
			a.stop()
			t.Fatal(err)
		}
		want = append(want, Event{Kind: "saved", ID: int64(id)})
	}
	if got := a.stop(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Go received %+v, want %+v", got, want)
	}
}

func TestEventThatDoesNotDecodeIsATypeError(t *testing.T) {
	leakcheck.Check(t)
	ctx := context.Background()
	a, err := start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = a.save(ctx, map[string]any{"not": "an id"})
	var se *sandbox.ScriptError
	if !errors.As(err, &se) || se.Name != "TypeError" {
		a.stop()
		t.Fatalf("onSave with an object id returned %v, want a TypeError", err)
	}
	if err := a.save(ctx, 8); err != nil {
		a.stop()
		t.Fatalf("onSave after the TypeError: %v", err)
	}
	if got, want := a.stop(), []Event{{Kind: "saved", ID: 8}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Go received %+v, want only %+v", got, want)
	}
}
