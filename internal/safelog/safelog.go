// SPDX-License-Identifier: MIT

// Package safelog keeps a panicking slog.Handler from crashing the program
// or poisoning a sandbox. A consumer's handler runs inside host functions
// and the sandbox's own goroutines, where a panic would otherwise end the
// call or the process.
package safelog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
)

// Logger returns a logger whose handler is l's, with every call into it
// recovered. A record whose handling panics is dropped. The first panic is
// reported to os.Stderr as it is at that moment, written directly rather than
// through slog so the report cannot panic or recurse. Later panics are dropped
// without a report.
func Logger(l *slog.Logger) *slog.Logger {
	return slog.New(&handler{h: l.Handler(), once: &once{w: func() io.Writer { return os.Stderr }}})
}

// LoggerTo is Logger with the report written to w.
func LoggerTo(l *slog.Logger, w io.Writer) *slog.Logger {
	return slog.New(&handler{h: l.Handler(), once: &once{w: func() io.Writer { return w }}})
}

// once reports the first panic of a handler and the handlers derived from it.
type once struct {
	sync.Once
	w func() io.Writer
}

func (o *once) report(where string, p any) {
	o.Do(func() {
		fmt.Fprintf(o.w(), "ajar: a log handler panicked in %s: %v; the record was dropped, and later panics will be dropped without a report\n", where, p)
	})
}

type handler struct {
	h    slog.Handler
	once *once
}

func (h *handler) Enabled(ctx context.Context, level slog.Level) (enabled bool) {
	defer func() {
		if p := recover(); p != nil {
			h.once.report("Enabled", p)
			enabled = false
		}
	}()
	return h.h.Enabled(ctx, level)
}

func (h *handler) Handle(ctx context.Context, r slog.Record) (err error) {
	defer func() {
		if p := recover(); p != nil {
			h.once.report("Handle", p)
			err = nil
		}
	}()
	return h.h.Handle(ctx, r)
}

func (h *handler) WithAttrs(attrs []slog.Attr) (out slog.Handler) {
	defer func() {
		if p := recover(); p != nil {
			h.once.report("WithAttrs", p)
			out = h
		}
	}()
	return &handler{h: h.h.WithAttrs(attrs), once: h.once}
}

func (h *handler) WithGroup(name string) (out slog.Handler) {
	defer func() {
		if p := recover(); p != nil {
			h.once.report("WithGroup", p)
			out = h
		}
	}()
	return &handler{h: h.h.WithGroup(name), once: h.once}
}
