// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/JayJamieson/ajar/sandbox"
)

var errPoolClosed = errors.New("pool closed")

// Pool lends sandboxes that all run one entry module from one Config, so they
// share one source version. A sandbox serves one Call at a time. It is replaced
// after MaxUses calls, or after any call that returns an error, which includes
// every call that poisons it.
//
// Module-level variables in the script survive from one call to the next on a
// sandbox, and are gone when it is replaced: a cache, never storage.
type Pool struct {
	// MaxUses is how many calls a sandbox serves before it is replaced. Set it
	// before the first Call.
	MaxUses int

	cfg       sandbox.Config
	entry     string
	idle      chan *slot // holds every slot not lent out; its capacity is the pool size
	done      chan struct{}
	closeOnce sync.Once
}

// slot is one place in the pool. Its sandbox is built by the Call that finds it
// empty, so replacing a sandbox costs the request that retired it only a Close.
type slot struct {
	sb   sandbox.Sandbox
	uses int
}

// NewPool returns a pool of size sandboxes built from cfg, each loading entry.
// None is built until a Call needs it.
func NewPool(cfg sandbox.Config, entry string, size int) *Pool {
	p := &Pool{
		MaxUses: 1000,
		cfg:     cfg,
		entry:   entry,
		idle:    make(chan *slot, size),
		done:    make(chan struct{}),
	}
	for range size {
		p.idle <- &slot{}
	}
	return p
}

// Call waits until a sandbox is idle or ctx ends, calls fn on it, and returns
// the sandbox to the pool, replacing it if it is spent or the call failed.
func (p *Pool) Call(ctx context.Context, fn string, args ...json.RawMessage) (json.RawMessage, error) {
	s, err := p.get(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.sb.Call(ctx, fn, args...)
	s.uses++
	if err != nil || s.uses >= p.MaxUses {
		s.sb.Close()
		*s = slot{}
	}
	p.idle <- s
	return out, err
}

func (p *Pool) get(ctx context.Context) (*slot, error) {
	var s *slot
	select {
	case s = <-p.idle:
	case <-p.done:
		return nil, errPoolClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-p.done:
		p.idle <- s
		return nil, errPoolClosed
	default:
	}
	if s.sb == nil {
		sb, err := p.build(ctx)
		if err != nil {
			p.idle <- s
			return nil, err
		}
		s.sb = sb
	}
	return s, nil
}

func (p *Pool) build(ctx context.Context) (sandbox.Sandbox, error) {
	sb, err := sandbox.New(p.cfg)
	if err != nil {
		return nil, err
	}
	if err := sb.Load(ctx, p.entry); err != nil {
		sb.Close()
		return nil, err
	}
	return sb, nil
}

// Close makes every later and waiting Call fail, waits for the calls in flight
// to return their sandboxes, and closes every sandbox. Limits.Deadline bounds
// that wait. Close is idempotent.
func (p *Pool) Close() error {
	p.closeOnce.Do(func() {
		close(p.done)
		for range cap(p.idle) {
			if s := <-p.idle; s.sb != nil {
				s.sb.Close()
			}
		}
	})
	return nil
}
