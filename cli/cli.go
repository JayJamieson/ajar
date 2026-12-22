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
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/proc"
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
	release    func() // gives interrupts their default action back, so a second one ends the program
	stdin      io.Reader
	noTidy     bool // ajar init -go skips go mod tidy, for tests without a network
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

// Main runs the command line in os.Args and exits with its status. SIGINT,
// SIGTERM or SIGHUP cancels the running command, and a second one ends the
// program at once. In ajar repl, SIGINT stops the current evaluation
// instead. Main must be the first thing the program's main function does,
// because ajar run's limit flags start this program again as the script's
// child process, and Main serves it there.
func Main(opts ...Option) {
	proc.Main(childBuilder(opts))
	ctx, stop := signalContext(terminateSignals...)
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	release := func(o *options) { o.release = func() { signal.Stop(interrupts) } }
	code := Run(ctx, os.Args[1:], os.Stdout, os.Stderr, append(slices.Clip(opts), withInterrupts(interrupts), release)...)
	signal.Stop(interrupts)
	stop()
	os.Exit(code)
}

// signalContext ends with a signalError at the first of sigs, and then
// gives them their default action back.
func signalContext(sigs ...os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	ch := make(chan os.Signal, 1)
	if len(sigs) > 0 { // none would mean all
		signal.Notify(ch, sigs...)
	}
	go func() {
		select {
		case sig := <-ch:
			signal.Stop(ch)
			cancel(signalError{sig})
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(ch)
		cancel(nil)
	}
}

// signalError is the cause of a command cancelled by a signal.
type signalError struct{ sig os.Signal }

func (e signalError) Error() string { return e.sig.String() }

const usage = `usage: ajar [-C dir] <command> [arguments]

Commands:
  init [-go [-module path]]    create a project: ajar.json, main.js, a test and the types;
                               -go adds a Go program with ajar and a host module built in
  run [flags] [entry] [-- args...]
                               load the entry module, call its main (or fn) with
                               args, and run until nothing is pending
  call <file> <fn> [json args] call an exported function; args is a JSON array
  check                        parse the entry and test files and resolve their imports
  types [-o dir]               write .d.ts files for the globals and modules (default dir: types)
  test                         run the test files with a fake clock
  repl                         evaluate JavaScript interactively; Ctrl-C stops an evaluation, Ctrl-D exits
  version                      print ajar's version, and the program's when ajar is built into it

-C dir works in dir instead of the working directory. init creates dir if it is missing.
-version is the same as the version command.

run's flags:
  -export fn            the function to call instead of main (default run.export
                        in ajar.json)
The other flags run the script in a child process, in a cgroup v2 with
limits. Any one of them turns this on, and the others take their defaults.
A limit of 0 means none.
  -memory size          memory.max, such as 256M or 2G (default 512M)
  -cpus n               cpu.max in CPUs, such as 1.5 (default 2)
  -pids n               pids.max, the threads and processes it may have (default 128)
  -cgroup-parent path   the delegated cgroup to make its cgroup in
                        (default $AJAR_CGROUP_PARENT, else the systemd unit
                        ajar runs in with Delegate=yes and DelegateSubgroup=main,
                        else the cgroup it is alone in, such as a systemd-run
                        scope with Delegate=yes)
A child the kernel kills for its memory ends ajar with status 137, and one
that dies for another reason with status 1, each with one line saying why.
`

// Run runs one command line, writing to stdout and stderr, and returns the
// exit status: 0 on success, 1 when a script or test fails, 2 for a usage
// error, and 128 plus the signal's number when ctx ended with the cause Main
// gives it for a signal.
//
// A program that embeds the CLI must call Main, not Run, as the first thing
// in main if it wants ajar run's limit flags. They start the program again
// as the script's child process, and only Main serves it there. Run called
// in that child fails at once, saying so.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, opts ...Option) int {
	if os.Getenv("AJAR_PROC_CHILD") != "" { // proc's mark on a child, which Main would have served
		fmt.Fprintln(stderr, "ajar: ajar run's limit flags need cli.Main as the first call in main, and this program called cli.Run instead")
		return 2
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	fl := flag.NewFlagSet("ajar", flag.ContinueOnError)
	fl.SetOutput(stderr)
	fl.Usage = func() { fmt.Fprint(stderr, usage) }
	dir := fl.String("C", ".", "directory holding ajar.json")
	showVersion := fl.Bool("version", false, "print the version and exit")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *showVersion || fl.Arg(0) == "version" {
		if fl.NArg() > 1 || *showVersion && fl.NArg() > 0 {
			fmt.Fprintf(stderr, "ajar: version takes no arguments\n\n%s", usage)
			return 2
		}
		bi, _ := debug.ReadBuildInfo()
		fmt.Fprint(stdout, versionText(bi))
		return 0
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
		ctx, stop = cancelOnInterrupt(ctx, o.interrupts, o.release)
		defer stop()
	}
	c := &command{ctx: ctx, cfg: cfg, opts: &o, stdout: stdout, stderr: stderr}
	code := c.dispatch(cmd, rest)
	if se, ok := context.Cause(ctx).(signalError); ok && code == 1 {
		return signalStatus(se.sig)
	}
	return code
}

func (c *command) dispatch(cmd string, args []string) int {
	switch cmd {
	case "init":
		return c.init(args)
	case "run":
		return c.run(args)
	case "call":
		return c.call(args)
	case "check":
		return c.check(args)
	case "types":
		return c.types(args)
	case "test":
		return c.test(args)
	case "repl":
		return c.repl(args)
	}
	fmt.Fprintf(c.stderr, "ajar: unknown command %q\n\n%s", cmd, usage)
	return 2
}

// cancelOnInterrupt returns a context that ends at the first interrupt,
// with a signalError, and a function that releases it. It calls release, if
// set, after that interrupt.
func cancelOnInterrupt(ctx context.Context, interrupts <-chan os.Signal, release func()) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-interrupts:
			if release != nil {
				release()
			}
			cancel(signalError{sig})
		case <-done:
		}
	}()
	return ctx, func() {
		close(done)
		cancel(nil)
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
	if se, ok := context.Cause(c.ctx).(signalError); ok {
		err = se
	}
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
	cfg, err := c.sandboxConfig(extra...)
	if err != nil {
		return nil, err
	}
	if edit != nil {
		edit(&cfg)
	}
	return sandbox.New(cfg)
}

// sandboxConfig is the config newSandbox builds.
func (c *command) sandboxConfig(extra ...sandbox.Installer) (sandbox.Config, error) {
	src, err := c.source()
	if err != nil {
		return sandbox.Config{}, err
	}
	globals := []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{Limits: c.cfg.gostdLimits(), Grant: c.opts.grant})}
	for _, m := range c.opts.modules {
		globals = append(globals, m)
	}
	return sandbox.Config{
		Source:      src,
		Globals:     append(globals, extra...),
		CallTimeout: c.cfg.callTimeout(),
		Log:         slog.New(&consoleHandler{stdout: c.stdout, stderr: c.stderr}),
		Name:        "ajar",
	}, nil
}

// scriptError prints err, which for a script error is its stack.
func (c *command) scriptError(err error) int {
	if se, ok := errors.AsType[*sandbox.ScriptError](err); ok && c.ctx.Err() == nil {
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
