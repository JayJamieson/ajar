# ajar

ajar (AJAR Just Adds Runtime) runs JavaScript modules from Go on [Ekuma](https://github.com/hajimehoshi/ekuma), a pure-Go JavaScript engine. It adds what Ekuma leaves out: an event loop, web globals, typed host modules, Go primitives for scripts, limits, and an `ajar` command to run and test scripts.

ajar needs Go 1.27.

## Install

```sh
go get github.com/JayJamieson/ajar
```

To install the CLI:

```sh
go install github.com/JayJamieson/ajar/cmd/ajar@latest
```

## Use it from Go

```js
// scripts/main.js
export async function greet(name) {
	await new Promise((resolve) => setTimeout(resolve, 10));
	return `hello, ${name}`;
}
```

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

func main() {
	ctx := context.Background()
	sb, err := sandbox.New(sandbox.Config{
		Source:      source.Dir("scripts"),
		Globals:     []sandbox.Installer{platform.Core()},
		CallTimeout: time.Second,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer sb.Close()

	if err := sb.Load(ctx, "main.js"); err != nil {
		log.Fatal(err)
	}
	out, err := sb.Call(ctx, "greet", json.RawMessage(`"world"`))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(out)) // "hello, world"
}
```

A sandbox gets only what `Config.Globals` installs. Without `platform.Core()`, a script has no `console` and no `setTimeout`. A call that runs past its deadline poisons the sandbox, and you build a new one from the same `Config`.

## Use the CLI

Start a project, test it, run it, and try code at a prompt:

```sh
$ ajar init
created ajar.json
created main.js
...
$ ajar test
  greet.test.js
    greet says hello            ok
    timers run on a fake clock  ok  (clock advanced 60s)
2 passed
$ ajar run -- you
Hello, you!
exit 0 · idle · 9ms
$ ajar repl
ajar repl. Ctrl-C stops an evaluation or clears the line, Ctrl-D exits.
> let x = 1
undefined
> Promise.resolve(x + 41)
42
> import("./greet.js").then((m) => m.greet("you"))
"Hello, you!"
```

Run a script, or call one of its exports:

```sh
$ cat hello.js
setTimeout(() => console.log("hello after 100ms"), 100);
$ ajar run hello.js
hello after 100ms
exit 0 · idle · 118ms
$ cat app.js
export async function main(args) { console.log(args); return 3; }
$ ajar run app.js -- --name world -v
["--name","world","-v"]
exit 3 · idle · 7ms
$ ajar -C scripts call main.js greet '["world"]'
"hello, world"
19ms
```

`ajar run` calls the entry's `main` export, if it has one, with the arguments after `--` as an array of strings. `-export fn`, or `"run": {"export": "fn"}` in `ajar.json`, names another export. `main` runs like the rest of the program, until nothing is pending, and the per-call deadline does not stop it. A returned integer from 0 to 255 is the exit status.

The commands are `init`, `run`, `call`, `check`, `types`, `test`, `repl` and `version`. `ajar init` writes a project that passes `ajar test` straight away, and never overwrites a file. `ajar test` runs `*.test.js` files on a fake clock, so timers fire without real waiting. `ajar repl` has the same globals and modules as `ajar run`, awaits a promise before printing it, and lets you declare a `let` or `const` again. `ajar version`, or `ajar -version`, prints the version that Go recorded in the binary. An `ajar.json` in the project directory sets the source, entry module and limits. `ajar run -memory 256M` runs a long-lived script in a child process with a memory, CPU and pids limit, under `systemd-run --user --scope -p Delegate=yes` or a delegated cgroup named with `-cgroup-parent`. The entry function, its arguments and its exit status work the same there.

### Embedding the CLI

To put your own host modules in the `ajar` command, build your own binary around `cli.Main`, and make it the first call in `main`:

```go
func main() {
	cli.Main(cli.WithModules(geo, storage))
}
```

`ajar run`'s limit flags start the binary again as the script's child process, and only `cli.Main` serves it there. A program that calls `cli.Run` itself can use every command, but not the limit flags. In the child, `cli.Run` fails at once and says so.

`ajar init -go` starts such a program, with an example host module, `app:text`, that a module and its test import:

```sh
$ ajar init -go
created ajar.json
...
created main.go
created text.go
created go.mod
...
running go mod tidy
$ go run . test
  greet.test.js
    greet says hello            ok
    timers run on a fake clock  ok  (clock advanced 60s)
  text.test.js
    Go counts words and characters  ok
3 passed
$ go run . run -- you
Hello, you!
2 words, 11 characters
exit 0 · idle · 8ms
$ go run . version
myapp (devel) go1.27.5 linux/amd64
ajar v0.3.0
```

`-module path` names the Go module, which is otherwise the directory's name. A released ajar puts its own version in `go.mod`, and a development build leaves the version to `go mod tidy`, which picks the latest release. `go run` keeps the `go` command in the same cgroup, so for the limit flags build the program and start it directly: `go build -o app . && systemd-run --user --scope -p Delegate=yes -- ./app run -memory 256M -- you`.

## Features

- **Sandboxes.** One Ekuma VM per sandbox, owned by one goroutine, with timers and an event loop. Every method is safe from any goroutine. A sandbox that hits a deadline or a host panic is poisoned, and you replace it.
- **Web globals.** `console`, timers, `queueMicrotask`, `URL` and `URLSearchParams` (a port of the WHATWG parser), `TextEncoder`, `TextDecoder`, `atob`, `btoa`, `structuredClone`, `performance.now` and `crypto.getRandomValues` and `randomUUID`. `Intl` is opt-in through `platform/intl`.
- **Typed host modules.** `host.NewModule` turns Go functions into an importable module. Arguments and results cross as JSON, and `.d.ts` declarations are generated from the same Go types.
- **Go primitives for scripts.** `gostd` gives scripts Go channels, slices, maps, mutexes, semaphores, `RWMutex`, `WaitGroup`, `Once` and contexts, and lets Go share its own with a sandbox. Everything a sandbox holds is released when it closes.
- **Module sources.** A directory, any `fs.FS` such as `embed.FS`, or S3. Compiled modules are cached and shared across sandboxes.
- **Limits.** A timeout per call, and allocation limits for `gostd`.
- **Child processes.** `proc` runs a sandbox in a child process behind the same `sandbox.Sandbox` interface, optionally in a cgroup v2 with memory, CPU and pids limits on Linux, and reports how each child ended so you can restart it.
- **Record and replay.** A sandbox can record a run to a journal, and `sandbox.Replay` repeats it and reports the first difference.
- **Determinism.** Inject a fake clock and a seeded random source, and the same inputs give the same run.

## Module names

Library modules use the `ajar:` prefix: `ajar:host`, `ajar:go`, `ajar:go/granted` and `ajar:test`. Give your own host modules another prefix, such as `app:`.

## Learn more

- `ARCHITECTURE.md` covers the layers, how a call flows, and the sandbox lifecycle.
- `examples/` has seven runnable programs: a worker pool, a channel shared with Go, a typed host binding, a deterministic game loop, actors, request handlers with a sandbox pool, and tenant hooks. Run one with `go run ./examples/<name>`.

## Licence

MIT.
