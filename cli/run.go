// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"slices"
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

// runParams are what ajar run runs. A child gets them in its params.
type runParams struct {
	Entry  string   `json:"entry"`
	Export string   `json:"export"` // the entry function
	Must   bool     `json:"must"`   // Export was named, so it must be an exported function
	Args   []string `json:"args"`
}

// noExport is the error for a named entry function that the entry does not
// export.
func (p *runParams) noExport() string {
	return fmt.Sprintf("%s has no exported function %q", p.Entry, p.Export)
}

// code is the run entry. It calls the entry function with the arguments once
// begin's promise settles, and exports status for the CLI to read after Run.
func (p *runParams) code() string {
	spec, _ := json.Marshal("./" + p.Entry)
	key, _ := json.Marshal(p.Export)
	list, _ := json.Marshal(p.Args)
	code := "import * as entry from " + string(spec) + ";\n" +
		"import { begin, exit } from \"ajar:run\";\n" +
		"export { status } from \"ajar:run\";\n" +
		"const f = entry[" + string(key) + "];\n"
	if p.Must {
		msg, _ := json.Marshal(p.noExport())
		code += "if (typeof f !== \"function\") throw new TypeError(" + string(msg) + ");\n"
	}
	return code + "begin(typeof f)?.then(() => f(" + string(list) + ")).then(exit);\n"
}

// edit makes cfg's sandbox run p: it adds the run entry to the source and
// "ajar:run" to the globals.
func (p *runParams) edit(cfg *sandbox.Config) {
	cfg.Source = runSource{cfg.Source, p.code()}
	cfg.Globals = append(cfg.Globals, sandbox.InstallerFunc((&runner{}).install))
}

// runner is the Go side of "ajar:run" for one ajar run.
type runner struct {
	status int // the exit status the entry function returned
}

// install defines "ajar:run". begin, given a function's type, returns a
// promise that settles once the Load that called it has returned, so the
// entry function starts in a step of Run and never inside Load, with Load's
// deadline. The CLI makes no request between that Load and Run. Until Load
// returns, the promise is GoWait work that reports itself blocked, so it
// does not hide a stalled top-level await. exit keeps an integer status from
// 0 to 255, which status returns.
func (r *runner) install(h sandbox.Host) error {
	vm := h.VM()
	begin := vm.FuncOf("begin", func(load context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		if args[0].String() != "function" {
			return ekuma.Undefined(), nil
		}
		// Not load itself, which would cancel the work as Load returns.
		return h.GoWait(context.Background(), func(ctx context.Context) (any, error) {
			select {
			case <-load.Done():
				return nil, nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}, func() bool { return load.Err() == nil }), nil
	})
	exit := vm.FuncOf("exit", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		if v := args[0]; v.Type() == ekuma.TypeNumber {
			if f := v.Float(); f == math.Trunc(f) && f >= 0 && f <= 255 {
				r.status = int(f)
			}
		}
		return ekuma.Undefined(), nil
	})
	status := vm.FuncOf("status", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
		return r.status, nil
	})
	return h.DefineModule("ajar:run", vm.NewSyntheticModule("ajar:run", map[string]ekuma.Value{"begin": begin, "exit": exit, "status": status}))
}

// run loads the entry, calls its entry function with the arguments after
// "--", and runs until nothing is pending. The function is -export, else
// run.export in ajar.json, else main. A main that the entry does not export
// is skipped. A name given explicitly that is not an exported function is a
// usage error. With a limit flag, the script runs in a child process.
func (c *command) run(args []string) int {
	scriptArgs := []string{}
	if i := slices.Index(args, "--"); i >= 0 {
		args, scriptArgs = args[:i], args[i+1:]
	}
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	fl.SetOutput(c.stderr)
	fl.Usage = func() { fmt.Fprint(c.stderr, usage) }
	export := fl.String("export", c.cfg.Run.Export, "the function to call instead of main")
	var l limits
	l.flags(fl)
	if err := fl.Parse(args); err != nil {
		return 2
	}
	l.set(fl)
	p := runParams{Entry: c.cfg.Entry, Export: *export, Must: *export != "", Args: scriptArgs}
	switch fl.NArg() {
	case 0:
	case 1:
		p.Entry = fl.Arg(0)
	default:
		return c.usageError("run takes at most one entry module, after its flags")
	}
	if !fs.ValidPath(p.Entry) {
		return c.fail(fmt.Errorf("invalid entry module name %q", p.Entry))
	}
	if p.Export == "" {
		p.Export = "main"
	}
	start := time.Now()
	var sb sandbox.Sandbox
	var err error
	if l.child {
		sb, err = c.newChild(&p, &l)
	} else {
		sb, err = c.newSandbox(p.edit)
	}
	if err != nil {
		return c.fail(err)
	}
	defer sb.Close()
	if err := sb.Load(c.ctx, runEntry); err != nil {
		if se, ok := errors.AsType[*sandbox.ScriptError](err); ok && p.Must && se.Name == "TypeError" && se.Message == p.noExport() {
			return c.usageError(se.Message)
		}
		return c.runError(sb, err, &l)
	}
	if err := sb.Run(c.ctx); err != nil {
		return c.runError(sb, err, &l)
	}
	out, err := sb.Call(c.ctx, "status")
	if err != nil {
		return c.runError(sb, err, &l)
	}
	var status int
	json.Unmarshal(out, &status)
	fmt.Fprintf(c.stderr, "exit %d · idle · %s\n", status, time.Since(start).Round(time.Millisecond))
	return status
}
