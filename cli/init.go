// SPDX-License-Identifier: MIT

package cli

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
)

// scaffoldEntry is the entry module ajar init writes.
const scaffoldEntry = "main.js"

// scaffold is the project ajar init writes, apart from the types. The files
// are the user's code, so they carry no license header.
var scaffold = []file{
	{ConfigFile, `{
  "entry": "main.js"
}
`},
	{scaffoldEntry, `import { greet } from "./greet.js";

/** @param {string[]} args the arguments after -- in ajar run */
export function main(args) {
  console.log(greet(args[0] ?? "world"));
}
`},
	{"greet.js", `/** @param {string} name */
export function greet(name) {
  return ` + "`Hello, ${name}!`" + `;
}
`},
	{"greet.test.js", `import { test, advance, assertEqual } from "ajar:test";
import { greet } from "./greet.js";

test("greet says hello", () => {
  assertEqual(greet("ajar"), "Hello, ajar!");
});

test("timers run on a fake clock", async () => {
  let fired = false;
  setTimeout(() => { fired = true; }, 60_000);
  await advance(60_000);
  assertEqual(fired, true);
});
`},
	{"jsconfig.json", `{
  "compilerOptions": {
    "checkJs": true,
    "strict": true,
    "noEmit": true,
    "target": "esnext",
    "module": "esnext",
    "moduleResolution": "bundler",
    "lib": ["es2024", "esnext.disposable"],
    "types": []
  },
  "include": ["**/*.js", "types/*.d.ts"]
}
`},
}

// init writes the scaffold and the types into the project directory, and
// with -go a Go program that builds ajar's commands with a host module. It
// never overwrites a file: one that exists is kept and reported.
func (c *command) init(args []string) int {
	fl := flag.NewFlagSet("init", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	withGo := fl.Bool("go", false, "")
	module := fl.String("module", "", "")
	if err := fl.Parse(args); err != nil {
		return c.usageError("init: " + err.Error())
	}
	if fl.NArg() != 0 {
		return c.usageError("init takes only -go and -module")
	}
	if *module != "" && !*withGo {
		return c.usageError("init -module needs -go")
	}
	var types []file
	for _, f := range c.opts.typeFiles() {
		types = append(types, file{"types/" + f.name, f.body})
	}
	files := append(slices.Clip(scaffold), types...)
	var ajarVersion, why string
	if *withGo {
		bi, _ := debug.ReadBuildInfo()
		ajarVersion, why = requiredAjar(bi)
		files = goFiles(scaffold, types, cmp.Or(*module, modulePath(c.cfg.dir)), ajarVersion)
	}
	created := map[string]bool{}
	for _, f := range files {
		ok, err := createFile(c.cfg.dir, f)
		if err != nil {
			return c.fail(err)
		}
		if ok {
			created[f.name] = true
			fmt.Fprintf(c.stdout, "created %s\n", f.name)
			continue
		}
		fmt.Fprintf(c.stdout, "kept %s (exists)\n", f.name)
	}
	if !created[ConfigFile] {
		switch entry := path.Join(filepath.ToSlash(c.cfg.Source.Dir), c.cfg.Entry); {
		case c.cfg.isS3():
			fmt.Fprintf(c.stdout, "note: the existing %s reads from S3, so ajar run does not run %s\n", ConfigFile, scaffoldEntry)
		case entry != scaffoldEntry:
			fmt.Fprintf(c.stdout, "note: the existing %s makes ajar run use %s, not %s\n", ConfigFile, entry, scaffoldEntry)
		}
	}
	if !*withGo {
		ajar := "ajar"
		if c.cfg.dir != "." {
			ajar += " -C " + c.cfg.dir
		}
		fmt.Fprintf(c.stdout, "\nnext:\n  %[1]s test\n  %[1]s run\n  %[1]s repl\n", ajar)
		return 0
	}
	if code := c.initGoMod(created["go.mod"], ajarVersion, why); code != 0 {
		return code
	}
	fmt.Fprint(c.stdout, "\nnext:\n")
	if c.cfg.dir != "." {
		fmt.Fprintf(c.stdout, "  cd %s\n", c.cfg.dir)
	}
	fmt.Fprint(c.stdout, "  go run . test\n  go run . run -- you\n  go run . repl\n")
	return 0
}

// initGoMod finishes the go.mod of ajar init -go. A go.mod it just wrote gets
// go mod tidy, which fetches ajar and its dependencies, when go is on PATH.
// One that already existed is left alone.
func (c *command) initGoMod(created bool, version, why string) int {
	if !created {
		if mod, err := os.ReadFile(filepath.Join(c.cfg.dir, "go.mod")); err == nil && !strings.Contains(string(mod), ajarModule) {
			fmt.Fprintf(c.stdout, "note: the existing go.mod does not require ajar. Add it with: go get %s@%s\n", ajarModule, version)
		}
		return 0
	}
	if why != "" {
		fmt.Fprintf(c.stdout, "note: go.mod names no ajar version, so go mod tidy adds the latest release, because %s\n", why)
	}
	if c.opts.noTidy {
		return 0
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		fmt.Fprintf(c.stdout, "note: go is not on PATH. Install Go 1.27 or later, then run go mod tidy in %s\n", c.cfg.dir)
		return 0
	}
	fmt.Fprintln(c.stdout, "running go mod tidy")
	tidy := exec.CommandContext(c.ctx, goTool, "mod", "tidy")
	tidy.Dir, tidy.Stdout, tidy.Stderr = c.cfg.dir, c.stderr, c.stderr
	if err := tidy.Run(); err != nil {
		return c.fail(fmt.Errorf("go mod tidy in %s: %w. Every file is written, so fix the cause and run go mod tidy again", c.cfg.dir, err))
	}
	return 0
}

// createFile writes f under dir unless a file of that name exists, and
// reports whether it did.
func createFile(dir string, f file) (bool, error) {
	p := filepath.Join(dir, filepath.FromSlash(f.name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false, err
	}
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = out.WriteString(f.body)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err == nil, err
}
