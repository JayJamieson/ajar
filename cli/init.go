// SPDX-License-Identifier: MIT

package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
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

// init writes the scaffold and the types into the project directory. It
// never overwrites a file: one that exists is kept and reported.
func (c *command) init(args []string) int {
	if len(args) != 0 {
		return c.usageError("init takes no arguments")
	}
	files := scaffold
	for _, f := range c.opts.typeFiles() {
		files = append(files, file{"types/" + f.name, f.body})
	}
	keptConfig := false
	for _, f := range files {
		created, err := createFile(c.cfg.dir, f)
		if err != nil {
			return c.fail(err)
		}
		if created {
			fmt.Fprintf(c.stdout, "created %s\n", f.name)
			continue
		}
		fmt.Fprintf(c.stdout, "kept %s (exists)\n", f.name)
		keptConfig = keptConfig || f.name == ConfigFile
	}
	if keptConfig {
		switch entry := path.Join(filepath.ToSlash(c.cfg.Source.Dir), c.cfg.Entry); {
		case c.cfg.isS3():
			fmt.Fprintf(c.stdout, "note: the existing %s reads from S3, so ajar run does not run %s\n", ConfigFile, scaffoldEntry)
		case entry != scaffoldEntry:
			fmt.Fprintf(c.stdout, "note: the existing %s makes ajar run use %s, not %s\n", ConfigFile, entry, scaffoldEntry)
		}
	}
	ajar := "ajar"
	if c.cfg.dir != "." {
		ajar += " -C " + c.cfg.dir
	}
	fmt.Fprintf(c.stdout, "\nnext:\n  %[1]s test\n  %[1]s run\n  %[1]s repl\n", ajar)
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
