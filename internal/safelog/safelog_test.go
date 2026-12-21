// SPDX-License-Identifier: MIT

package safelog_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/internal/safelog"
)

// panicky panics in the methods named in where.
type panicky struct {
	where string
	n     *int // records handled
}

func (p panicky) Enabled(context.Context, slog.Level) bool {
	if strings.Contains(p.where, "Enabled") {
		panic("Enabled bug")
	}
	return true
}

func (p panicky) Handle(context.Context, slog.Record) error {
	if strings.Contains(p.where, "Handle") {
		panic("Handle bug")
	}
	*p.n++
	return nil
}

func (p panicky) WithAttrs([]slog.Attr) slog.Handler {
	if strings.Contains(p.where, "WithAttrs") {
		panic("WithAttrs bug")
	}
	return p
}

func (p panicky) WithGroup(string) slog.Handler {
	if strings.Contains(p.where, "WithGroup") {
		panic("WithGroup bug")
	}
	return p
}

func TestPanicsAreRecoveredAndReportedOnce(t *testing.T) {
	for _, where := range []string{"Enabled", "Handle", "WithAttrs", "WithGroup"} {
		t.Run(where, func(t *testing.T) {
			var report bytes.Buffer
			n := 0
			l := safelog.LoggerTo(slog.New(panicky{where: where, n: &n}), &report)
			for range 3 {
				l.With("k", "v").WithGroup("g").Info("hello")
			}
			if got := strings.Count(report.String(), "ajar: a log handler panicked in "+where); got != 1 {
				t.Errorf("report %q: %d reports for %s; want 1", report.String(), got, where)
			}
			if where != "Handle" && where != "Enabled" && n != 3 {
				t.Errorf("handled %d records after a panic in %s; want 3", n, where)
			}
		})
	}
}

func TestAWorkingHandlerIsUntouched(t *testing.T) {
	var out, report bytes.Buffer
	l := safelog.LoggerTo(slog.New(slog.NewTextHandler(&out, nil)), &report)
	l.With("a", 1).WithGroup("g").Info("hi", "b", 2)
	if !strings.Contains(out.String(), "msg=hi a=1 g.b=2") || report.Len() != 0 {
		t.Errorf("out %q, report %q", out.String(), report.String())
	}
}
