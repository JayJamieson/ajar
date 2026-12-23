// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

func init() {
	orig := natives
	natives = sandbox.InstallerFunc(func(h sandbox.Host) error {
		if err := orig(h); err != nil {
			return err
		}
		vm := h.VM()
		for name, f := range map[string]func(){
			"segfault": func() { syscall.Kill(os.Getpid(), syscall.SIGSEGV) },
			"goPanic":  func() { go panic("a goroutine of the consumer's panicked") },
		} {
			err := vm.Global().Set(context.Background(), name, vm.FuncOf(name, func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
				f()
				time.Sleep(time.Hour)
				return nil, nil
			}))
			if err != nil {
				return err
			}
		}
		return nil
	})
}

const exitJS = `
import { pid } from "app:test";
export async function getPid() { return await pid(); }
export function count() { return 1; }
export function exitNow(code) { exit(code); }
export function crash() { segfault(); }
export function panicky() { goPanic(); }
export function blockVM() { block(); }
export function spin() { for (;;) {} }
`

// Done and Exit tell the program how a child ended, for each way one can
// end without a cgroup.
func TestExitReason(t *testing.T) {
	dir := sbtest.WriteDir(t, map[string]string{"exit.js": exitJS})
	for _, tc := range []struct {
		name     string
		deadline time.Duration
		act      func(context.Context, *proc.Sandbox)
		want     proc.Reason
		err      error
		state    string
		fatal    string
	}{
		{"close", 0, func(_ context.Context, sb *proc.Sandbox) { sb.Close() }, proc.Closed, sandbox.ErrClosed, "exit status 0", ""},
		{"exit", 0, func(ctx context.Context, sb *proc.Sandbox) { sb.Call(ctx, "exitNow", sbtest.Args(t, 3)...) }, proc.Exited, proc.ErrExited, "exit status 3", ""},
		{"signal", 0, func(ctx context.Context, sb *proc.Sandbox) { syscall.Kill(pidOf(t, sb), syscall.SIGKILL) }, proc.Exited, proc.ErrExited, "signal: killed", ""},
		{"segfault", 0, func(ctx context.Context, sb *proc.Sandbox) { sb.Call(ctx, "crash") }, proc.Crashed, proc.ErrExited, "exit status 2", "SIGSEGV: segmentation violation"},
		{"panic", 0, func(ctx context.Context, sb *proc.Sandbox) { sb.Call(ctx, "panicky") }, proc.Crashed, proc.ErrExited, "exit status 2", "panic: a goroutine of the consumer's panicked"},
		{"killed", 0, func(_ context.Context, sb *proc.Sandbox) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			sb.Call(ctx, "blockVM")
		}, proc.Killed, sandbox.ErrDeadline, "signal: killed", ""},
		{"poisoned", 50 * time.Millisecond, func(ctx context.Context, sb *proc.Sandbox) { sb.Call(ctx, "spin") }, proc.Poisoned, sandbox.ErrDeadline, "exit status 0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leakcheck.Check(t)
			sb, err := proc.New(sbtest.Context(t), childOptions(t, params{Dir: dir, Deadline: tc.deadline}, proc.Options{Grace: 200 * time.Millisecond}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { sb.Close() })
			sbtest.Load(t, sb, "exit.js")
			if sb.Exit() != nil {
				t.Fatal("Exit is not nil while the child runs")
			}
			select {
			case <-sb.Done():
				t.Fatal("Done is closed while the child runs")
			default:
			}
			tc.act(sbtest.Context(t), sb)
			select {
			case <-sb.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("Done was not closed")
			}
			ex := sb.Exit()
			t.Logf("%+v", *ex)
			if ex.Reason != tc.want || !errors.Is(ex.Err, tc.err) || ex.State != tc.state || !strings.HasPrefix(ex.Fatal, tc.fatal) || (tc.fatal == "") != (ex.Fatal == "") {
				t.Errorf("Exit = %+v; want %v, an error matching %v, state %q and fatal %q", *ex, tc.want, tc.err, tc.state, tc.fatal)
			}
			if _, err := sb.Call(sbtest.Context(t), "count"); err != ex.Err {
				t.Errorf("a later call failed with %v, want Exit.Err %v", err, ex.Err)
			}
		})
	}
}
