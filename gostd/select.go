// SPDX-License-Identifier: MIT

package gostd

import (
	"cmp"
	"context"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/hajimehoshi/ekuma"
)

// selectCase is one case of go.select: a receive, a send of a decoded value
// whose bytes are already charged, or a timeout on the sandbox's clock.
// The op of a select case, numbered as the shim numbers them.
const (
	opRecv = iota
	opSend
	opAfter
)

type selectCase struct {
	op   int
	ch   jsChan
	val  any
	size int64
	d    time.Duration
}

// nSelect reads the shim's case list, [op, channel, valueJSON, ms] each, and
// waits for one case on a goroutine with a single Go select.
func (st *state) nSelect(ctx context.Context, args []ekuma.Value) (any, error) {
	list := arg(args, 0)
	uctx, err := st.ctxArg(arg(args, 1))
	if err != nil {
		return nil, err
	}
	n, err := list.Get(ctx, "length")
	if err != nil {
		return nil, err
	}
	// Read every field first: reading can run script code, such as an
	// index getter, which must not run between a charge and its use.
	type raw struct {
		op       int
		ch, data ekuma.Value
		ms       float64
	}
	var raws []raw
	for i := range n.Int() {
		item, err := list.Index(ctx, i)
		if err != nil {
			return nil, err
		}
		var f [4]ekuma.Value
		for j := range f {
			if f[j], err = item.Index(ctx, j); err != nil {
				return nil, err
			}
		}
		raws = append(raws, raw{op: f[0].Int(), ch: f[1], data: f[2], ms: f[3].Float()})
	}

	var cases []selectCase
	var hs []*handle
	refund := func() {
		for _, c := range cases {
			if c.op == opSend {
				c.ch.account().charge(0, -c.size)
			}
		}
	}
	for _, r := range raws {
		c := selectCase{op: r.op}
		if c.op == opAfter {
			c.d = millis(r.ms)
			cases = append(cases, c)
			continue
		}
		h, ch, err := viewOf[jsChan](st, r.ch, "channel")
		if err != nil {
			refund()
			return nil, err
		}
		c.ch = ch
		if c.op == opSend {
			if c.val, c.size, err = ch.in(r.data.String()); err != nil {
				refund()
				return nil, err
			}
			if err := ch.account().charge(0, c.size); err != nil {
				refund()
				return nil, err
			}
		}
		cases = append(cases, c)
		if !slices.Contains(hs, h) {
			hs = append(hs, h)
		}
	}
	// Channel waits are not reported as blocked: a goroutine that has just
	// received cannot be told from one still waiting.
	return st.wait(hs, uctx, nil, func(ctx context.Context) string { return st.runSelect(ctx, cases) }), nil
}

// runSelect waits for one case. It holds the send lock of every channel it
// sends to, taken in channel-id order so that two selects cannot deadlock,
// which stops a Close from closing a channel under an armed send case.
func (st *state) runSelect(ctx context.Context, cases []selectCase) string {
	var sends []jsChan
	for _, c := range cases {
		if c.op == opSend && !slices.ContainsFunc(sends, func(s jsChan) bool { return s.id() == c.ch.id() }) {
			sends = append(sends, c.ch)
		}
	}
	slices.SortFunc(sends, func(a, b jsChan) int { return cmp.Compare(a.id(), b.id()) })
	for _, ch := range sends {
		ch.lockSend()
		defer ch.unlockSend()
	}
	refundSends := func(except int) {
		for i, c := range cases {
			if c.op == opSend && i != except {
				c.ch.account().charge(0, -c.size)
			}
		}
	}
	// A send on a channel that is already closed fails, as it panics in Go,
	// even if another case is ready.
	for _, ch := range sends {
		if x, _ := ch.closing().TryRecv(); x.IsValid() {
			refundSends(-1)
			return envError(ErrChanClosed)
		}
	}

	sc := make([]reflect.SelectCase, 0, len(cases)+len(sends)+1)
	for _, c := range cases {
		switch c.op {
		case opRecv:
			sc = append(sc, c.ch.recvCase())
		case opSend:
			sc = append(sc, c.ch.sendCase(c.val))
		default:
			t := st.clock.NewTimer(c.d)
			defer t.Stop()
			sc = append(sc, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(t.C())})
		}
	}
	for _, ch := range sends {
		sc = append(sc, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: ch.closing()})
	}
	sc = append(sc, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())})

	chosen, rv, ok := reflect.Select(sc)
	switch {
	case chosen == len(sc)-1:
		refundSends(-1)
		return envError(context.Cause(ctx))
	case chosen >= len(cases):
		refundSends(-1)
		return envError(ErrChanClosed)
	}
	refundSends(chosen)
	c := cases[chosen]
	res := `{"index":` + strconv.Itoa(chosen)
	if c.op != opRecv {
		return envValue(res + `,"ok":true}`)
	}
	if !ok {
		return envValue(res + `,"ok":false}`)
	}
	s, size, err := c.ch.out(c.ch.received(rv))
	c.ch.account().charge(0, -size)
	if err != nil {
		return envError(err)
	}
	return envValue(res + `,"value":` + s + `,"ok":true}`)
}
