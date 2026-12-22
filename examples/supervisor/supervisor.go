// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

//go:embed actor
var actorFiles embed.FS

// deadline bounds each message, so a hanging actor poisons its sandbox.
const deadline = 200 * time.Millisecond

// build is the child's Builder. It runs in the child process.
func build(json.RawMessage) (sandbox.Config, error) {
	return sandbox.Config{
		Source:  source.FS(actorFiles),
		Globals: []sandbox.Installer{platform.Core()},
		Limits:  limits.Call{Deadline: deadline},
	}, nil
}

// Supervisor keeps one actor running in a child process. When the child
// ends, for any reason, the next message starts a new one with the last
// count the actor acknowledged.
type Supervisor struct {
	Opts     proc.Options
	Log      io.Writer
	MaxStart int // restarts allowed before Run gives up

	sb       *proc.Sandbox
	count    int
	Restarts []proc.Reason
}

// Run delivers each message from inbox in turn until inbox closes or ctx
// ends. A child that dies between messages is restarted at once, which is
// what watching Done is for.
func (s *Supervisor) Run(ctx context.Context, inbox <-chan string) (int, error) {
	defer s.stop()
	for {
		if err := s.ensure(ctx); err != nil {
			return s.count, err
		}
		select {
		case <-ctx.Done():
			return s.count, ctx.Err()
		case <-s.sb.Done():
			s.ended()
		case msg, ok := <-inbox:
			if !ok {
				return s.count, nil
			}
			s.deliver(ctx, msg)
		}
	}
}

func (s *Supervisor) deliver(ctx context.Context, msg string) {
	arg, _ := json.Marshal(msg)
	out, err := s.sb.Call(ctx, "handle", arg)
	switch {
	case err == nil:
		json.Unmarshal(out, &s.count)
		fmt.Fprintf(s.Log, "%-4s -> %d\n", msg, s.count)
	case s.sb.Poisoned():
		fmt.Fprintf(s.Log, "%-4s -> lost\n", msg)
		<-s.sb.Done()
		s.ended()
	default:
		fmt.Fprintf(s.Log, "%-4s -> refused: %v\n", msg, err)
	}
}

// ensure starts a child if there is none, and restores the count into it.
func (s *Supervisor) ensure(ctx context.Context) error {
	if s.sb != nil {
		return nil
	}
	if len(s.Restarts) > s.MaxStart {
		return fmt.Errorf("supervisor: gave up after %d restarts", len(s.Restarts))
	}
	sb, err := proc.New(ctx, s.Opts)
	if err != nil {
		return err
	}
	if err := sb.Load(ctx, "actor/counter.js"); err != nil {
		sb.Close()
		return err
	}
	if _, err := sb.Call(ctx, "restore", json.RawMessage(fmt.Sprint(s.count))); err != nil {
		sb.Close()
		return err
	}
	s.sb = sb
	return nil
}

// ended records why the child ended and drops it, so the next message
// starts another.
func (s *Supervisor) ended() {
	ex := s.sb.Exit()
	s.Restarts = append(s.Restarts, ex.Reason)
	fmt.Fprintf(s.Log, "actor %s: %v; restarting with count %d\n", ex.Reason, errors.Unwrap(ex.Err), s.count)
	s.sb = nil
}

func (s *Supervisor) stop() {
	if s.sb != nil {
		s.sb.Close()
		s.sb = nil
	}
}
