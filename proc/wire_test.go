// SPDX-License-Identifier: MIT

package proc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// TestWireErrorRoundTrip sends every kind of error a sandbox returns through
// the codec and the JSON on the wire, and checks that the parent's error has
// the text, errors.Is matches and errors.As fields that an in-process
// caller would see. The child's errors come from real sandboxes.
func TestWireErrorRoundTrip(t *testing.T) {
	leakcheck.Check(t)
	dir := sbtest.WriteDir(t, map[string]string{
		"main.js": `
			export function boom() { throw new TypeError("boom"); }
			export async function hang() { await new Promise(() => {}); }
			export async function sleepy() { await new Promise((r) => setTimeout(r, 3_600_000)); }
			export function spin() { for (;;) {} }
			export function echo(x) { return x; }
			export function panics() { hostPanic(); }
		`,
		"pending.js": `setTimeout(() => {}, 3_600_000);`,
	})
	panicky := sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		return vm.Global().Set(context.Background(), "hostPanic", vm.FuncOf("hostPanic", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
			panic("host bug")
		}))
	})
	newSB := func(t *testing.T, lim limits.Call, entry string) sandbox.Sandbox {
		sb := sbtest.New(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{platform.Core(), panicky}, Limits: lim})
		if entry != "" {
			sbtest.Load(t, sb, entry)
		}
		return sb
	}
	call := func(t *testing.T, sb sandbox.Sandbox, ctx context.Context, fn string, args ...json.RawMessage) error {
		_, err := sb.Call(ctx, fn, args...)
		if err == nil {
			t.Fatalf("%s: no error", fn)
		}
		return err
	}
	// endedBy returns a context that ends with cause after a moment, as the
	// child's request context ends when the parent's does.
	endedBy := func(t *testing.T, cause error) context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		timer := time.AfterFunc(20*time.Millisecond, func() { cancel(cause) })
		t.Cleanup(func() { timer.Stop(); cancel(nil) })
		return ctx
	}
	mine := errors.New("the caller's own cause")
	scriptErr := &sandbox.ScriptError{Name: "TypeError", Message: "boom", Stack: "TypeError: boom\n    at boom (main.js:2:33)"}

	cases := []struct {
		name     string
		child    func(t *testing.T) error // what the child's sandbox returned
		callers  map[uint64]error         // the causes of the parent's request contexts
		wantText string                   // "" means the child's text
		wantIs   []error
		wantAs   any // a *sandbox.ScriptError or *limits.Error the decoded error must hold, field for field
	}{
		{
			name: "script error",
			child: func(t *testing.T) error {
				return call(t, newSB(t, limits.Call{}, "main.js"), sbtest.Context(t), "boom")
			},
			wantAs: &sandbox.ScriptError{Name: "TypeError", Message: "boom"},
		},
		{
			name:   "wrapped script error",
			child:  func(*testing.T) error { return fmt.Errorf("outer: %w", scriptErr) },
			wantAs: scriptErr,
		},
		{
			name: "stalled",
			child: func(t *testing.T) error {
				return call(t, newSB(t, limits.Call{}, "main.js"), sbtest.Context(t), "hang")
			},
			wantIs: []error{sandbox.ErrStalled},
		},
		{
			name: "closed",
			child: func(t *testing.T) error {
				sb := newSB(t, limits.Call{}, "main.js")
				sb.Close()
				return call(t, sb, sbtest.Context(t), "echo")
			},
			wantIs: []error{sandbox.ErrClosed},
		},
		{
			name: "poisoned by Limits.Deadline",
			child: func(t *testing.T) error {
				return call(t, newSB(t, limits.Call{Deadline: 20 * time.Millisecond}, "main.js"), sbtest.Context(t), "spin")
			},
			wantText: "sandbox: poisoned: sandbox: deadline exceeded",
			wantIs:   []error{sandbox.ErrPoisoned, sandbox.ErrDeadline},
		},
		{
			name: "poisoned by the caller's context, with the caller's own cause",
			child: func(t *testing.T) error {
				return call(t, newSB(t, limits.Call{}, "main.js"), endedBy(t, &parentContext{id: 7}), "sleepy")
			},
			callers:  map[uint64]error{7: mine},
			wantText: "sandbox: poisoned: the caller's own cause",
			wantIs:   []error{sandbox.ErrPoisoned, mine},
		},
		{
			name: "poisoned by the caller's context deadline",
			child: func(t *testing.T) error {
				return call(t, newSB(t, limits.Call{}, "main.js"), endedBy(t, &parentContext{id: 7}), "spin")
			},
			callers:  map[uint64]error{7: context.DeadlineExceeded},
			wantText: "sandbox: poisoned: sandbox: deadline exceeded",
			wantIs:   []error{sandbox.ErrPoisoned, sandbox.ErrDeadline},
		},
		{
			name: "Run ended by the caller's context",
			child: func(t *testing.T) error {
				return newSB(t, limits.Call{}, "pending.js").Run(endedBy(t, &parentContext{id: 3}))
			},
			callers:  map[uint64]error{3: context.Canceled},
			wantText: context.Canceled.Error(),
			wantIs:   []error{context.Canceled},
		},
		{
			name: "limit",
			child: func(t *testing.T) error {
				return call(t, newSB(t, limits.Call{MaxBridgeBytes: 10}, "main.js"), sbtest.Context(t), "echo", json.RawMessage(`"`+strings.Repeat("x", 20)+`"`))
			},
			wantAs: &limits.Error{Limit: limits.BridgeBytes, Max: 10},
		},
		{
			name: "missing module",
			child: func(t *testing.T) error {
				return newSB(t, limits.Call{}, "").Load(sbtest.Context(t), "missing.js")
			},
			wantIs: []error{fs.ErrNotExist},
		},
		{
			name: "other",
			child: func(t *testing.T) error {
				return call(t, newSB(t, limits.Call{}, ""), sbtest.Context(t), "echo")
			},
		},
		{
			name: "poisoned by a host panic",
			child: func(t *testing.T) error {
				return call(t, newSB(t, limits.Call{}, "main.js"), sbtest.Context(t), "panics")
			},
			wantIs: []error{sandbox.ErrPoisoned},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			childErr := tc.child(t)
			raw, err := json.Marshal(encodeError(childErr))
			if err != nil {
				t.Fatal(err)
			}
			var w *wireError
			if err := json.Unmarshal(raw, &w); err != nil {
				t.Fatal(err)
			}
			got := decodeError(w, func(id uint64) error {
				cause, ok := tc.callers[id]
				if !ok {
					t.Fatalf("decodeError asked for the context of request %d", id)
				}
				return cause
			})

			want := tc.wantText
			if want == "" {
				want = childErr.Error()
			}
			if got == nil || got.Error() != want {
				t.Fatalf("decoded %q, want %q", got, want)
			}
			for _, target := range tc.wantIs {
				if !errors.Is(got, target) {
					t.Errorf("decoded %q does not match %v", got, target)
				}
			}
			for _, sentinel := range []error{sandbox.ErrPoisoned, sandbox.ErrDeadline, sandbox.ErrClosed, sandbox.ErrStalled, fs.ErrNotExist} {
				if errors.Is(got, sentinel) != errors.Is(childErr, sentinel) && !slices.Contains(tc.wantIs, sentinel) {
					t.Errorf("errors.Is(decoded, %v) = %v, but %v for the child's error", sentinel, errors.Is(got, sentinel), errors.Is(childErr, sentinel))
				}
			}
			switch want := tc.wantAs.(type) {
			case *sandbox.ScriptError:
				se, ok := errors.AsType[*sandbox.ScriptError](got)
				if !ok {
					t.Fatalf("decoded %q holds no *ScriptError", got)
				}
				childSE, _ := errors.AsType[*sandbox.ScriptError](childErr)
				if *se != *childSE || se.Name != want.Name || se.Message != want.Message {
					t.Errorf("ScriptError = %+v, want %+v", *se, *childSE)
				}
			case *limits.Error:
				le, ok := errors.AsType[*limits.Error](got)
				if !ok || !reflect.DeepEqual(le, want) {
					t.Errorf("limits.Error = %+v, want %+v", le, want)
				}
			}
		})
	}
	if decodeError(nil, nil) != nil || encodeError(nil) != nil {
		t.Error("nil did not round-trip as nil")
	}
}

// TestWireErrorCutsTextThatIsNotUTF8 checks that a Go error's text of
// arbitrary bytes, such as a file's, is cut like any other.
func TestWireErrorCutsTextThatIsNotUTF8(t *testing.T) {
	w := encodeError(errors.New(strings.Repeat("\x80", 1<<20)))
	if len(w.Text) > maxText+32 || !strings.HasSuffix(w.Text, " bytes cut]") {
		t.Errorf("text of %d bytes, ending %q: want at most 64 KiB of it", len(w.Text), w.Text[max(0, len(w.Text)-20):])
	}
}

// TestWireErrorCutsBigScriptErrors checks that an exception of any size
// crosses as a *sandbox.ScriptError, cut, and that its text crosses once
// with its fields rather than again on its own.
func TestWireErrorCutsBigScriptErrors(t *testing.T) {
	msg := strings.Repeat("y", 4<<20)
	se := &sandbox.ScriptError{Name: "RangeError", Message: msg, Stack: "RangeError: " + msg + "\n    at big (main.js:1:1)"}
	for err, texts := range map[error]int{se: 2, fmt.Errorf("outer: %w", se): 3} {
		raw, merr := json.Marshal(encodeError(err))
		if merr != nil {
			t.Fatal(merr)
		}
		if len(raw) > texts*maxText+1024 {
			t.Errorf("%.20s...: %d bytes on the wire, want %d cut texts", err, len(raw), texts)
		}
		var w *wireError
		if err := json.Unmarshal(raw, &w); err != nil {
			t.Fatal(err)
		}
		got, ok := errors.AsType[*sandbox.ScriptError](decodeError(w, nil))
		if !ok || got.Name != "RangeError" || !strings.HasPrefix(got.Message, "yyy") || !strings.HasSuffix(got.Message, " bytes cut]") || !strings.HasPrefix(got.Stack, "RangeError: yyy") {
			t.Errorf("%.20s...: decoded %.40q, want a cut RangeError", err, fmt.Sprint(got))
		}
	}
}
