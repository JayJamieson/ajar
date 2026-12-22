// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// runEntry is the module ajar run loads. It imports the entry, then passes
// the entry function to "ajar:run".
const runEntry = "ajar-run.js"

// runSource adds the run entry to a source.
type runSource struct {
	source.Source
	code string
}

func (s runSource) Open(ctx context.Context, name string) ([]byte, string, error) {
	if name != runEntry {
		return s.Source.Open(ctx, name)
	}
	// Every run entry has the same name, so the code is its version in the
	// compile cache.
	return []byte(s.code), s.code, nil
}

// runCode is the run entry that calls entry's export name with args once
// begin's promise settles.
func runCode(entry, name string, args []string) string {
	spec, _ := json.Marshal("./" + entry)
	key, _ := json.Marshal(name)
	list, _ := json.Marshal(args)
	return "import * as entry from " + string(spec) + ";\n" +
		"import { begin, exit } from \"ajar:run\";\n" +
		"const f = entry[" + string(key) + "];\n" +
		"begin(typeof f)?.then(() => f(" + string(list) + ")).then(exit);\n"
}

// runner is the Go side of "ajar:run" for one ajar run.
type runner struct {
	kind     string // the type of the entry's export, which begin reports
	status   int    // the exit status the entry function returned
	open     chan struct{}
	released atomic.Bool
}

// install defines "ajar:run". begin, given a function's type, returns a
// promise that settles once release is called, so the entry function starts
// in a step of Run and never inside Load, with Load's deadline and budget.
// Until then the promise is GoWait work that reports itself blocked, so it
// does not hide a stalled top-level await. exit keeps an integer status from
// 0 to 255.
func (r *runner) install(h sandbox.Host) error {
	vm := h.VM()
	begin := vm.FuncOf("begin", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		r.kind = args[0].String()
		if r.kind != "function" {
			return ekuma.Undefined(), nil
		}
		// Not the native's context: that is Load's, which ends before release.
		return h.GoWait(context.Background(), func(ctx context.Context) (any, error) {
			select {
			case <-r.open:
				return nil, nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}, func() bool { return !r.released.Load() }), nil
	})
	exit := vm.FuncOf("exit", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		if v := args[0]; v.Type() == ekuma.TypeNumber {
			if f := v.Float(); f == math.Trunc(f) && f >= 0 && f <= 255 {
				r.status = int(f)
			}
		}
		return ekuma.Undefined(), nil
	})
	return h.DefineModule("ajar:run", vm.NewSyntheticModule("ajar:run", map[string]ekuma.Value{"begin": begin, "exit": exit}))
}

func (r *runner) release() {
	r.released.Store(true)
	close(r.open)
}

// run loads the entry, calls its entry function with the arguments after
// "--", and runs until nothing is pending. The function is -export, else
// run.export in ajar.json, else main. A main that the entry does not export
// is skipped. A name given explicitly that is not an exported function is a
// usage error.
func (c *command) run(args []string) int {
	scriptArgs := []string{}
	if i := slices.Index(args, "--"); i >= 0 {
		args, scriptArgs = args[:i], args[i+1:]
	}
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	export := fl.String("export", c.cfg.Run.Export, "")
	if err := fl.Parse(args); err != nil {
		return c.usageError("run: " + err.Error())
	}
	entry := c.cfg.Entry
	switch fl.NArg() {
	case 0:
	case 1:
		entry = fl.Arg(0)
	default:
		return c.usageError("run takes at most one entry module")
	}
	if !fs.ValidPath(entry) {
		return c.fail(fmt.Errorf("invalid entry module name %q", entry))
	}
	name := *export
	if name == "" {
		name = "main"
	}
	start := time.Now()
	r := &runner{open: make(chan struct{})}
	code := runCode(entry, name, scriptArgs)
	sb, err := c.newSandbox(func(cfg *sandbox.Config) { cfg.Source = runSource{cfg.Source, code} }, sandbox.InstallerFunc(r.install))
	if err != nil {
		return c.fail(err)
	}
	defer sb.Close()
	if err := sb.Load(c.ctx, runEntry); err != nil {
		return c.scriptError(err)
	}
	if *export != "" && r.kind != "function" {
		return c.usageError(fmt.Sprintf("%s has no exported function %q", entry, name))
	}
	r.release()
	if err := sb.Run(c.ctx); err != nil {
		return c.scriptError(err)
	}
	fmt.Fprintf(c.stderr, "exit %d · idle · %s\n", r.status, time.Since(start).Round(time.Millisecond))
	return r.status
}
