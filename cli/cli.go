// SPDX-License-Identifier: MIT

// Package cli is the ajar command, exported so that consumers can build their
// own binary with their host modules compiled in:
//
//	func main() {
//		cli.Main(cli.WithModules(geo, storage))
//	}
//
// Every sandbox the commands create, ajar repl's included, installs the
// platform globals, "ajar:go" and the host modules given to WithModules. The project's ajar.json, read
// from the working directory or the directory given with -C, sets the
// source, the entry module and function, the limits and which files are
// tests.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
	"github.com/hajimehoshi/ekuma"
)

// Option configures the CLI.
type Option func(*options)

type options struct {
	modules    []*host.Module
	grant      map[string]any
	interrupts <-chan os.Signal
	stdin      io.Reader
}

// WithModules adds host modules to every sandbox the CLI creates, and their
// declarations to the output of ajar types.
func WithModules(mods ...*host.Module) Option {
	return func(o *options) { o.modules = append(o.modules, mods...) }
}

// WithGrants shares Go-owned gostd primitives with every sandbox the CLI
// creates, as gostd.Options.Grant, and adds their declarations to the output
// of ajar types.
func WithGrants(grant map[string]any) Option {
	return func(o *options) { o.grant = grant }
}

// withInterrupts gives Run the process's interrupts. The first one cancels a
// command, except in ajar repl, which takes each one to stop an evaluation or
// clear its input.
func withInterrupts(ch <-chan os.Signal) Option {
	return func(o *options) { o.interrupts = ch }
}

// withStdin sets the input of ajar repl, which is os.Stdin by default.
func withStdin(r io.Reader) Option {
	return func(o *options) { o.stdin = r }
}

// Main runs the command line in os.Args and exits with its status. An
// interrupt cancels the running command, and in ajar repl it stops the
// current evaluation.
func Main(opts ...Option) {
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	code := Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, append(slices.Clip(opts), withInterrupts(interrupts))...)
	signal.Stop(interrupts)
	os.Exit(code)
}

const usage = `usage: ajar [-C dir] <command> [arguments]

Commands:
  init                         create a project: ajar.json, main.js, a test and the types
  run [-export fn] [entry] [-- args...]
                               load the entry module, call its main (or fn) with
                               args, and run until nothing is pending
  call <file> <fn> [json args] call an exported function; args is a JSON array
  check                        parse the entry and test files and resolve their imports
  types [-o dir]               write .d.ts files for the globals and modules (default dir: types)
  test                         run the test files with a fake clock
  repl                         evaluate JavaScript interactively; Ctrl-C stops an evaluation, Ctrl-D exits

-C dir works in dir instead of the working directory. init creates dir if it is missing.
`

// Run runs one command line, writing to stdout and stderr, and returns the
// exit status: 0 on success, 1 when a script or test fails, 2 for a usage
// error.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, opts ...Option) int {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	fl := flag.NewFlagSet("ajar", flag.ContinueOnError)
	fl.SetOutput(stderr)
	fl.Usage = func() { fmt.Fprint(stderr, usage) }
	dir := fl.String("C", ".", "directory holding ajar.json")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() == 0 {
		fl.Usage()
		return 2
	}
	cfg, err := loadConfig(*dir)
	if err != nil {
		fmt.Fprintln(stderr, "ajar:", err)
		return 1
	}
	cmd, rest := fl.Arg(0), fl.Args()[1:]
	if o.interrupts != nil && cmd != "repl" {
		var stop func()
		ctx, stop = cancelOnInterrupt(ctx, o.interrupts)
		defer stop()
	}
	c := &command{ctx: ctx, cfg: cfg, opts: &o, stdout: stdout, stderr: stderr}
	switch cmd {
	case "init":
		return c.init(rest)
	case "run":
		return c.run(rest)
	case "call":
		return c.call(rest)
	case "check":
		return c.check(rest)
	case "types":
		return c.types(rest)
	case "test":
		return c.test(rest)
	case "repl":
		return c.repl(rest)
	}
	fmt.Fprintf(stderr, "ajar: unknown command %q\n\n", cmd)
	fl.Usage()
	return 2
}

// cancelOnInterrupt returns a context that ends at the first interrupt, and
// a function that releases it.
func cancelOnInterrupt(ctx context.Context, interrupts <-chan os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		select {
		case <-interrupts:
			cancel()
		case <-done:
		}
	}()
	return ctx, func() {
		close(done)
		cancel()
	}
}

// command is one invocation.
type command struct {
	ctx            context.Context
	cfg            *config
	opts           *options
	stdout, stderr io.Writer
	src            source.Source
}

// source returns the configured source, building it on first use: an S3
// source loads the AWS credential chain once per command.
func (c *command) source() (source.Source, error) {
	if c.src != nil {
		return c.src, nil
	}
	if c.cfg.isS3() {
		src, err := newS3Source(c.ctx, c.cfg.Source.S3)
		if err != nil {
			return nil, err
		}
		c.src = src
	} else {
		c.src = source.Dir(c.cfg.sourceDir())
	}
	return c.src, nil
}

func (c *command) fail(err error) int {
	fmt.Fprintln(c.stderr, "ajar:", err)
	return 1
}

func (c *command) usageError(msg string) int {
	fmt.Fprintf(c.stderr, "ajar: %s\n\n%s", msg, usage)
	return 2
}

// newSandbox builds a sandbox from ajar.json: the platform globals,
// "ajar:go" with the configured limits, the binary's host modules, then
// extra, which may replace fields of the config first.
func (c *command) newSandbox(edit func(*sandbox.Config), extra ...sandbox.Installer) (sandbox.Sandbox, error) {
	src, err := c.source()
	if err != nil {
		return nil, err
	}
	globals := []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{Limits: c.cfg.gostdLimits(), Grant: c.opts.grant})}
	for _, m := range c.opts.modules {
		globals = append(globals, m)
	}
	cfg := sandbox.Config{
		Source:      src,
		Globals:     append(globals, extra...),
		CallTimeout: c.cfg.callTimeout(),
		Log:         slog.New(&consoleHandler{stdout: c.stdout, stderr: c.stderr}),
		Name:        "ajar",
	}
	if edit != nil {
		edit(&cfg)
	}
	return sandbox.New(cfg)
}

// scriptError prints err, which for a script error is its stack.
func (c *command) scriptError(err error) int {
	if se, ok := errors.AsType[*sandbox.ScriptError](err); ok {
		fmt.Fprintln(c.stderr, se.Error())
		return 1
	}
	return c.fail(err)
}

func (c *command) call(args []string) int {
	if len(args) < 2 || len(args) > 3 {
		return c.usageError("call needs a file, a function name and optionally a JSON array of arguments")
	}
	var callArgs []json.RawMessage
	if len(args) == 3 {
		if err := json.Unmarshal([]byte(args[2]), &callArgs); err != nil {
			return c.usageError("call arguments must be a JSON array: " + err.Error())
		}
	}
	start := time.Now()
	sb, err := c.newSandbox(nil)
	if err != nil {
		return c.fail(err)
	}
	defer sb.Close()
	if err := sb.Load(c.ctx, args[0]); err != nil {
		return c.scriptError(err)
	}
	out, err := sb.Call(c.ctx, args[1], callArgs...)
	if err != nil {
		return c.scriptError(err)
	}
	fmt.Fprintln(c.stdout, string(out))
	fmt.Fprintf(c.stderr, "%s\n", time.Since(start).Round(time.Millisecond))
	return 0
}

// check links the entry, if it exists, and every test file, each in its own
// sandbox, without evaluating any module.
func (c *command) check(args []string) int {
	if len(args) != 0 {
		return c.usageError("check takes no arguments")
	}
	var files []string
	if c.cfg.isS3() {
		files = []string{c.cfg.Entry}
	} else {
		tests, err := c.cfg.testFiles()
		if err != nil {
			return c.fail(err)
		}
		if _, err := os.Stat(filepath.Join(c.cfg.sourceDir(), filepath.FromSlash(c.cfg.Entry))); err == nil {
			files = append(files, c.cfg.Entry)
		}
		files = append(files, tests...)
	}
	failed := 0
	for _, f := range files {
		sb, err := c.newSandbox(nil, testModule(nil), linker(f))
		if err == nil {
			sb.Close()
			fmt.Fprintf(c.stdout, "ok    %s\n", f)
			continue
		}
		failed++
		if le, ok := errors.AsType[*linkError](err); ok {
			err = le.err
		}
		fmt.Fprintf(c.stdout, "FAIL  %s\n      %s\n", f, indent(err.Error(), "      "))
	}
	if failed > 0 {
		fmt.Fprintf(c.stdout, "%d of %d modules failed\n", failed, len(files))
		return 1
	}
	fmt.Fprintf(c.stdout, "%d modules checked\n", len(files))
	return 0
}

// linkError is a module that does not parse or whose imports do not resolve.
type linkError struct{ err error }

func (e *linkError) Error() string { return e.err.Error() }

// linker returns an installer that links a stub module importing file
// through the sandbox's loader, which parses file and resolves its imports,
// transitively, without running them. It must be the last installer.
func linker(file string) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		ctx := context.Background()
		spec, _ := json.Marshal("./" + file)
		m, err := h.VM().ParseModule(ctx, "ajar-check.js", "import "+string(spec)+";")
		if err == nil {
			err = m.Link(ctx)
		}
		if err != nil {
			if se, ok := errors.AsType[*ekuma.ScriptError](err); ok {
				err = errors.New(se.Error())
			}
			return &linkError{err}
		}
		return nil
	})
}

func indent(s, prefix string) string {
	return strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n"+prefix)
}

func (c *command) types(args []string) int {
	fl := flag.NewFlagSet("types", flag.ContinueOnError)
	fl.SetOutput(c.stderr)
	out := fl.String("o", "types", "directory to write the .d.ts files to, relative to ajar.json")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() != 0 {
		return c.usageError("types takes only -o")
	}
	dir := *out
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(c.cfg.dir, dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return c.fail(err)
	}
	for _, f := range c.opts.typeFiles() {
		p := filepath.Join(dir, f.name)
		if err := os.WriteFile(p, []byte(f.body), 0o644); err != nil {
			return c.fail(err)
		}
		fmt.Fprintln(c.stdout, p)
	}
	return 0
}

// file is a file the CLI writes: a name and its contents.
type file struct{ name, body string }

// typeFiles returns the .d.ts files for the globals, the library modules and
// the binary's grants and host modules, as ajar types and ajar init write
// them.
func (o *options) typeFiles() []file {
	files := []file{
		{"platform.d.ts", platform.DTS()},
		{"ajar-host.d.ts", host.LibDTS()},
		{"ajar-go.d.ts", gostd.DTS()},
		{"ajar-test.d.ts", testDTS},
	}
	if len(o.grant) > 0 {
		files = append(files, file{"ajar-go-granted.d.ts", gostd.GrantedDTS(o.grant)})
	}
	for _, m := range o.modules {
		files = append(files, file{fileName(m.Name()) + ".d.ts", m.DTS()})
	}
	return files
}

// fileName turns a module name such as "app:geo" into "app-geo".
func fileName(module string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '-'
	}, module)
}

// consoleHandler writes console output as plain lines: Info and Debug to
// stdout, Warn and Error to stderr. The sandbox's own records add their
// attributes as key=value.
type consoleHandler struct {
	stdout, stderr io.Writer
	attrs          []slog.Attr
}

func (h *consoleHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *consoleHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	write := func(a slog.Attr) bool {
		if a.Key != "sandbox" {
			fmt.Fprintf(&b, " %s=%s", a.Key, a.Value)
		}
		return true
	}
	for _, a := range h.attrs {
		write(a)
	}
	r.Attrs(write)
	b.WriteByte('\n')
	w := h.stdout
	if r.Level >= slog.LevelWarn {
		w = h.stderr
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func (h *consoleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &consoleHandler{stdout: h.stdout, stderr: h.stderr, attrs: append(append([]slog.Attr(nil), h.attrs...), attrs...)}
}

func (h *consoleHandler) WithGroup(string) slog.Handler { return h }
