// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/proc"
)

func TestMain(m *testing.M) {
	proc.Main(build)
	os.Exit(m.Run())
}

func TestSupervisorRestartsTheActor(t *testing.T) {
	leakcheck.Check(t)
	parent := os.Getenv("AJAR_CGROUP_PARENT")
	msgs, s := demo(parent)
	s.Log = io.Discard
	count, err := s.Run(context.Background(), inbox(msgs))
	if err != nil {
		t.Fatal(err)
	}
	want := []proc.Reason{proc.Poisoned}
	wantCount := 3
	if parent != "" {
		want = append(want, proc.OutOfMemory)
		wantCount = 4
	}
	if count != wantCount || !slices.Equal(s.Restarts, want) {
		t.Errorf("count %d after restarts %v, want %d after %v", count, s.Restarts, wantCount, want)
	}
}

func TestSupervisorGivesUp(t *testing.T) {
	leakcheck.Check(t)
	s := &Supervisor{Log: io.Discard, MaxStart: 1}
	_, err := s.Run(context.Background(), inbox([]string{"hang", "hang", "hang", "add"}))
	if err == nil || len(s.Restarts) != 2 {
		t.Errorf("Run returned %v after restarts %v, want it to give up after 2", err, s.Restarts)
	}
}
