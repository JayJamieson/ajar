# Architecture

ajar runs JavaScript modules on [Ekuma](https://github.com/hajimehoshi/ekuma), a pure-Go JavaScript engine, from Go. Ekuma runs JavaScript and promise jobs and nothing else. It has no event loop, no web globals, no way to share Go data with a script, and no memory accounting. ajar is the set of packages that fills those gaps, plus an `ajar` command for running and testing scripts.

This document is for an engineer new to the repo. It covers the layers, what each package owns, how a call moves through them, and the sandbox's lifecycle. Package doc comments hold the exact API.

## Layers

Each layer depends only on the ones below it.

```text
 consumers build these: actors, request pools, servers, storage   (see examples/)
 ---------------------------------------------------------------------------
 cli, cmd/ajar     the ajar command
 proc              a sandbox in a child process, with a hard memory limit
 ---------------------------------------------------------------------------
 platform          host              gostd             platform/intl
 web globals       typed modules     Go primitives     opt-in Intl
                   (host and gostd share internal/bridge, the JSON bridge)
 ---------------------------------------------------------------------------
 sandbox           one VM, its owner goroutine and event loop,
                   poison and replace, record and replay
 ---------------------------------------------------------------------------
 clock             limits            source
 real and fake     per-call budgets  module code
 ---------------------------------------------------------------------------
 Ekuma, stock      github.com/hajimehoshi/ekuma, public API only
```

`clock`, `limits` and `source` import nothing else from ajar. `sandbox.Config` takes a clock, a source and limits. `platform`, `host`, `gostd` and `platform/intl` do not import each other. Each provides `sandbox.Installer`s, so a consumer installs only what a sandbox needs. Record and replay is part of `sandbox`, because only the owner goroutine sees the order in which things happen.

## Packages

| Package | Owns |
| --- | --- |
| `sandbox` | `New`, the `Sandbox` interface, `Config`, `Installer` and `Host`. The owner goroutine, request queue, timer heap, completions channel, module loader, compile cache (`Cache`), poisoning, `ErrStalled`, the journal and `Replay`. |
| `clock` | `Clock`, `Real()`, and `Fake` with `Advance`. Timers, `Date` and `performance.now` read it. |
| `limits` | `limits.Call` (deadline, host calls, bridge bytes) and the per-call `Budget` that host bindings charge. |
| `source` | `Source`, with `Dir`, `FS` (`embed.FS`, `*zip.Reader`) and `S3` over a one-method `S3Getter`. Each `Open` returns code and a version for the compile cache. |
| `host` | `NewModule`, `Fn`, `Func`, `Const` and `DTS`. Turns typed Go functions into an importable module. |
| `internal/bridge` | The JSON bridge shared by `host` and `gostd`: Go encoding rules, the JavaScript encoder, the `ajar:host` module with `HostError`, and the `.d.ts` type generator. |
| `gostd` | Go slices, maps, channels, mutexes, semaphores, `RWMutex`, `WaitGroup`, `Once` and `Context` for JavaScript (`ajar:go`), and Go-owned grants (`ajar:go/granted`). The JavaScript half is `gostd/shim.js`. |
| `platform` | Web globals as installers: `Console`, `Timers`, `Encoding`, `StructuredClone`, `Performance`, `Crypto` and `URL`. `Core()` installs all of them. `DTS()` declares them. |
| `platform/internal/whatwg` | A Go port of the WHATWG URL parser and UTF-8 decoder, tested against web-platform-tests data. |
| `platform/intl` | Opt-in `Intl`. The only package that imports `ekuma/intl`. |
| `proc` | `Main` and `New`. Runs one sandbox per child process and returns it as a `sandbox.Sandbox`. |
| `cli` | `Main`, `Run`, `WithModules` and `WithGrants`. The `ajar` commands, `ajar.json`, and the `ajar:test` module. |
| `cmd/ajar` | The stock binary: `cli.Main()`. |
| `internal/leakcheck`, `internal/sbtest`, `internal/tsctest` | Test helpers. The goroutine-leak check, sandbox script runners, and the `tsc` runner. |
| `internal/safelog` | Wraps a `slog.Logger` so a panicking handler drops its record instead of crashing the program. |
| `examples/` | Seven runnable programs that build larger models from the public packages. Not library code. |

## How a call flows

A consumer calls `sb.Call(ctx, "fromAuckland", args)`, and the script awaits `distance` from a host module `app:geo`.

```text
 caller goroutine        owner goroutine                       work goroutine
 ----------------        ---------------                       --------------
 sb.Call ---request--->  take request (FIFO)
   (blocks)              derive ctx: deadline, budget
                         fire due timers
                         JSON.parse args, invoke export
                           JS: await distance({...})
                             shim encodes arg to JSON
                             native charges budget
                             Host.Go(ctx, work) ------------->  decode JSON into A
                             returns a promise                  f(ctx, a)
                         wait for: timer | completion |               |
                                   queued request                     |
                         <----------- completion -------------------- '
                         Resolve with the result
                           (Resolve runs the promise jobs:
                            the shim charges the result's
                            bytes and the await continues)
                         export's promise settles
                         fire due timers, JSON.stringify
       <----reply------
```

1. `Call` wraps the method and arguments in a request, puts it on the owner goroutine's queue, and waits for the reply.
2. The owner goroutine takes requests one at a time, in FIFO order. It derives the call's context from the caller's context, `Limits.Deadline` (starting now), a fresh `limits.Budget`, and the sandbox's own lifetime.
3. It fires the timers that are due, decodes the arguments with the VM's `JSON.parse`, and invokes the exported function. The argument bytes are charged to the budget.
4. The script calls `distance(args)`. The JavaScript shim encodes the argument to JSON and calls the Go native. The native charges one host call and the argument's bytes, reports the call as a `Host.Effect`, and hands the Go function and the JavaScript call's context to `Host.Go`. JavaScript gets a promise back at once.
5. `Host.Go` starts a goroutine with a context derived from the JavaScript call's, which also ends if the sandbox is closed or poisoned. The goroutine decodes the JSON into the function's argument type and calls the function with that context.
6. The goroutine sends its result to the completions channel. A panic is caught and re-raised on the owner goroutine, where it poisons the sandbox.
7. The owner goroutine takes the completion and resolves the promise. Ekuma's `PromiseResolver.Resolve` runs pending promise jobs before it returns. In those jobs the shim charges the result's bytes to the budget, and the script's `await` continues.
8. When the exported function's promise settles, the owner fires due timers again, encodes the result with `JSON.stringify`, charges its bytes, and replies. `undefined` becomes `null`. A rejection becomes a `*sandbox.ScriptError`.

## The owner goroutine and event loop

Each sandbox has one goroutine that owns its VM. Every `Sandbox` method is safe from any goroutine, because each one is a request the owner serves. `Host` and the VM belong to the owner goroutine too. An installer uses them during `Install` and inside host functions and callbacks, and nowhere else.

The owner goroutine never blocks on Go work. A host function that has to wait hands the wait to `Host.Go` or `Host.GoWait`, and a separate goroutine posts the result back. That keeps timers firing and queued requests moving while a script waits on I/O, a lock or a channel.

Each turn of the loop does one unit of progress. It fires the due timers, takes one ready completion, and, while `Run` is active, takes one queued request. If none was ready, it blocks until one is. Taking one of each per turn means timers that are always due cannot starve completions or requests.

Timer rules:

- Timers fire only while a `Load`, `Call` or `Run` is active. An idle sandbox runs no JavaScript.
- `Call` fires due timers before it invokes its function and again after the result settles.
- A pass fires only timers that were due and scheduled before the pass began, so a chain of zero-delay timers cannot spin forever on a fake clock.
- An interval that falls behind fires once and skips the occurrences it missed.
- Delays are capped at 2^31−1 ms. An interval is at least 1 ms.

An uncaught exception in a timer, or an unhandled rejection, is logged at Error level. While `Run` is active, the first one ends `Run` with that error. It never fails a `Call` and never poisons the sandbox.

## Sandbox lifecycle

`New` starts the owner goroutine, which builds a fresh VM and runs `Config.Globals` in order, so installers run on the owner goroutine too. The sandbox installs nothing else, so with no installers a script has only the ECMAScript built-ins.

`Load(ctx, entry)` fetches the entry module off the owner goroutine. `Source.Open`, the read and the compile (or a compile-cache hit) run as Go work, so timers fire and Go work settles meanwhile. Binding and evaluating, including top-level await, run on the owner goroutine. Modules the entry imports, statically or with `import()`, go through Ekuma's synchronous module loader on the owner goroutine. A slow source there stalls the sandbox, so bundle remote code to one file.

`Call(ctx, fn, args...)` invokes an export of the entry module, as in the flow above.

`Run(ctx)` drives the loop until nothing is pending or `ctx` ends. Requests made meanwhile are served between events. This is what `ajar run` uses.

A request's deadline is the earlier of `Limits.Deadline`, which starts when the request leaves the queue, and the caller's context deadline. Timers that fire during a call count toward that call. `Run` is bounded only by its context.

| Event | Result | Sandbox afterwards |
| --- | --- | --- |
| JavaScript exception | `*ScriptError` with `Name`, `Message` and `Stack` | Usable |
| Deadline or context ends a `Load` or `Call` | `ErrDeadline` or the context's cause | Poisoned |
| Context ends a `Run` while it waits | The context's cause | Usable |
| Context ends a `Run` while JavaScript runs, such as a timer callback | The context's cause | Poisoned |
| Deadline or context ends a `Load` while it fetches the entry | `ErrDeadline` or the context's cause | Usable, because no JavaScript ran |
| Host function returns an error | Its promise rejects with `HostError` | Usable |
| Host function or its `Host.Go` work panics | An error | Poisoned |
| Awaited promise can never settle | `ErrStalled` | Usable |
| Host-call, byte or `gostd` limit exceeded inside JavaScript | Thrown or rejected into JavaScript | Usable |
| `Call`'s own arguments or result over the byte limit | `*limits.Error` | Usable |
| `Close` | Pending work cancelled, everything released | Closed |

**Poison and replace.** A context that stops JavaScript leaves an Ekuma VM unusable, and every method on it panics. So the sandbox keeps its own poisoned flag and never touches the VM again. `Poisoned()` reports true, and every later request fails fast with an error that matches `ErrPoisoned` and the original cause. The consumer builds a replacement from the same `Config`. The compile cache makes that cheap. A new sandbox with `platform.Core` and one host module, then a `Load`, a `Call` and `Close`, measured 1.4 ms in total. Module-level variables survive between calls on one sandbox, but not a replacement, so treat them as a cache, never as storage.

**`ErrStalled`.** A `Call` or `Load` whose promise is pending returns `ErrStalled` once no timer is pending and every Go operation in flight is `Host.GoWait` work that reports itself blocked. `GoWait` work whose caller's context has ended is about to return, so it never counts as blocked. Nothing left could settle the promise, so waiting for the deadline would only waste it. The sandbox stays usable. `Run` returns in the same state.

**`Close`.** It is idempotent and waits for the owner goroutine to exit. It ends the contexts of all Go work, runs the `Host.Cleanup` functions newest first, then returns the journal's first error, if any. It must not be called from a host function running in the same sandbox.

## Installers and `Host`

An `Installer` has one method, `Install(h Host) error`. `platform.Core()`, a `*host.Module`, `gostd.Install(...)` and `intl.Install(locale)` are all installers. `InstallerFunc` adapts a plain function.

`Host` is the installer's view of the sandbox. Its methods fall into five groups:

- **The VM and its inputs.** `VM`, `Clock`, `Rand` and `Log`.
- **Timers.** `SetTimer`, `ClearTimer`, and `NextTimer`, which `ajar:test` uses to step a fake clock from one due timer to the next.
- **Modules.** `DefineModule` makes a module importable under a bare specifier such as `app:geo`. Defining a name twice fails `New`. `Module` looks one up.
- **Go work.** `Go` runs work on a goroutine and returns a promise that the owner settles. `GoWait` does the same for work that only this sandbox's JavaScript can let finish, and takes a `blocked` probe for stall detection. Both take the caller's context. Work's context carries the caller's values, and ends when the caller's context ends or when the sandbox is closed or poisoned. `Cleanup` registers a function that runs once on the owner goroutine when the sandbox closes or is poisoned.
- **Record and replay.** `Effect` reports something the script did outside the VM. `Unreplayable` marks an installer whose natives read state a journal cannot capture.

An installer uses `Host` only on the owner goroutine, puts every wait behind `Go` or `GoWait`, and releases what it holds in a `Cleanup`.

## Host modules and the JSON bridge

`host.NewModule("app:geo").Func("distance", host.Fn(f))` builds a module from typed Go functions. `Fn[A, R]` wraps `func(ctx, A) (R, error)`. Every exported function takes one argument and returns a `Promise`. An `A` of `struct{}` means no argument, and an `R` of `struct{}` resolves to `undefined`. A `*Module` is an installer. The first one installed in a sandbox also defines `ajar:host`, which exports `HostError`.

Arguments and results cross as JSON. Ekuma's public API converts only primitives, `[]any` and `map[string]any`, and cannot enumerate an object's keys. Walking a value from Go property by property measured no faster than JSON. The rules:

| Value | Crosses as |
| --- | --- |
| Numbers within ±(2^53−1) | JSON numbers |
| Go `int`, `int64`, `uint`, `uint64`, `uintptr` and `*big.Int` beyond that | Decimal strings |
| JavaScript `BigInt` | A decimal string, which decodes into any Go integer or `*big.Int` |
| `Date` | RFC 3339, into `time.Time` |
| `time.Duration` | Go's string form, such as `"1.5s"` |
| `[]byte`, typed arrays and `ArrayBuffer` | Base64 |
| `undefined` and functions | Dropped inside objects, `null` at the top level |
| `Map`, `Set`, symbols and cycles | `TypeError` |

A Go error rejects the promise with `HostError`. If the error, or one it wraps, has a `Code() string` method, the `HostError` has that code and the error's full text. Otherwise its code is `ERR_HOST` and its message is "host function failed", so paths and other internal details stay in Go. An argument that does not decode rejects with a `TypeError` that names the JSON path and the expected Go type.

## TypeScript declarations

The same Go types generate `.d.ts` files. `host.Module.DTS`, `host.LibDTS`, `gostd.DTS`, `gostd.GrantedDTS` and `platform.DTS` each return one module's declarations, and `ajar types` writes them all. Where JavaScript may send more than Go returns, input and output types differ. A 64-bit integer is `number | bigint | string` as an argument and `number | string` as a result. A struct containing one gets a second `NameInput` interface for argument positions. Tests type-check the output with `tsc --strict --checkJs`.

ajar runs JavaScript only. TypeScript is the consumer's build step, for example:

```sh
esbuild src/main.ts --bundle --format=esm --platform=neutral --target=esnext \
	--external:ajar:* --external:app:* --outfile=dist/main.js
```

## Limits

`limits.Call` bounds each `Load` and `Call`. `Deadline` is wall time, and running past it poisons the sandbox. `MaxHostCalls` and `MaxBridgeBytes` are charged to a `limits.Budget` carried in the call's context. Over a limit, a host call rejects with `HostError` code `ERR_LIMIT_HOST_CALLS` or `ERR_LIMIT_BRIDGE_BYTES`, and `Call`'s own arguments or result return a `*limits.Error`. The sandbox stays usable. `Run` has no budget.

`gostd.Limits` bounds the handles, elements and bytes that one sandbox allocates through `ajar:go`. Granted primitives are not charged, because Go owns their contents. gostd calls are not charged to `MaxHostCalls`.

Heap memory cannot be limited in-process, because Ekuma has no per-VM accounting. Ekuma fixes call depth for non-tail calls (9,999 frames, measured), and strict-mode tail calls are unbounded, so the deadline is what stops runaway recursion. For a hard memory ceiling, run the sandbox in a child process with `proc`.

## gostd

`gostd.Install(opts)` defines two modules. `ajar:go` lets a script allocate primitives that belong to its sandbox. `ajar:go/granted` exports the Go-owned primitives in `Options.Grant` by name, which is how Go and a script share a channel or a lock. The Go types (`Chan[T]`, `Map[K, V]`, `Mutex` and the rest) are safe to share between goroutines and sandboxes.

Elements cross as JSON, by the bridge's rules. Every blocking method returns a promise. It tries the operation on the owner goroutine first. If that would wait, a goroutine started through `Host.Go` or `Host.GoWait` waits instead. gostd passes its own context to them, not the JavaScript call's, so an operation that is not awaited outlives the `Call` that started it, as a goroutine does in Go. `select` is one Go `select`, so a losing case never consumes a value.

A sandbox's handles end when the script calls `free()`, when the sandbox closes, or when it is poisoned. `free()` releases what that handle holds at once. On close or poison, a `Host.Cleanup` releases the locks, permits, `WaitGroup` counts and running `Once` the sandbox holds, and waits for gostd's goroutines to exit. So `Close` returns only after no pending `recv()` can take a value.

A wait on a lock, semaphore, `WaitGroup`, `Once` or context that only the sandbox itself could release is `GoWait` work, so a self-deadlock returns `ErrStalled` at once. Waits on channels are not detected and run until the deadline.

gostd calls `Host.Unreplayable`, so a journaled sandbox refuses it.

## Sources and module resolution

A `Source` returns a module's code and a version. `Dir` and `FS` version by SHA-256 of the contents, and `S3` by ETag. The compile cache keys on name and version, is shared by every sandbox in the process, and `Config.Cache` replaces it.

Relative specifiers resolve against the importing file. Extensions are required, and `.json` files load as JSON modules. Bare specifiers resolve only to host modules. There is no `node_modules` and no directory index. A path that escapes the source root is an error, and `Dir` uses `os.OpenInRoot`, so symbolic links cannot escape either.

## Record and replay

`Config.Journal` records a run, and `sandbox.Replay(ctx, cfg, journal)` repeats it on a new sandbox and checks that it does the same.

The journal records the owner goroutine's decisions, because that is the only place that sees which of the timers, completions and queued requests runs next. It holds every clock and random read, every Go result and when it settled, idles and wakes, how each request ended, and every `Host.Effect`. `platform.Console` reports console lines as effects, `host` reports each host call with its argument, and uncaught errors are reported too.

A replay never runs Go work. Host functions are called, but the work they pass to `Host.Go` is skipped, and the recorded result settles the promise at the recorded point. The first difference in an event, an effect, a result or an error returns a `*Divergence` with the journal line. Only effects and results are compared, not `Host.Log` output. A run that depends on Go's garbage collector, through `WeakRef` or `FinalizationRegistry`, diverges.

A goroutine of the sandbox's own writes the journal, so a slow writer never blocks the owner. The header records the host's time zone and default locale, and the replay uses them.

## proc

`proc` runs a sandbox in a child process, so a script that runs out of memory takes down only its own process.

The child is the consumer's own binary. The consumer calls `proc.Main(builder)` first in `main` (and in `TestMain`). In a child, `Main` sets the memory limit, calls the `Builder` with `Options.Params` to get a `sandbox.Config`, serves the parent, and exits. Anywhere else it returns at once. `proc.New(ctx, opts)` starts a child and returns a `sandbox.Sandbox` with the same contracts as an in-process one, so moving a sandbox into a child is a one-line change.

The hard limit is `RLIMIT_DATA` at the child's start-up size plus `Options.MemoryLimit`, which the child sets on itself before it reads its parameters. Requests and replies are length-prefixed frames on fds 3 and 4, capped at 64 MiB. A `Load` or `Call` that the child has not answered `Grace` after its deadline is killed. A child's death matches `proc.ErrExited` and `sandbox.ErrPoisoned`, and an out-of-memory death also matches `proc.ErrMemoryLimit`. The parent classifies a death from the first fatal line on the child's fd 2, which only the Go runtime writes.

A child costs a process. On linux/amd64 a small one measured 9 to 17 ms to start, about 16 MiB resident, and about 150 µs per `Call` against 25 µs in-process. The memory limit needs Linux.

## The CLI

`ajar` runs, calls and tests scripts with `platform.Core()` and `gostd` installed.

| Command | What it does |
| --- | --- |
| `ajar init` | Write `ajar.json`, `main.js`, a module with a test, `jsconfig.json` and the types. Keep any file that exists. |
| `ajar run [-export fn] [entry] [-- args...]` | Load the entry, call its entry function with `args`, and run until nothing is pending. Exit 1 on an uncaught error. |
| `ajar call <file> <fn> [json args]` | Call one export and print its JSON result. The arguments are a JSON array. |
| `ajar check` | Parse the entry and test files and resolve their imports, without running anything. |
| `ajar types [-o dir]` | Write `.d.ts` files for the globals and every module in the binary. |
| `ajar test` | Run `**/*.test.js` files, each in a new sandbox with a fake clock and a fixed random seed. |
| `ajar repl` | Evaluate JavaScript at a prompt, in a sandbox built as for `ajar run`. |

`ajar.json` in the working directory, or in `-C dir`, sets the source (`dir` or `s3`), the entry, `run.export`, `limits`, `gostd` limits and `test.include`.

The entry function of `ajar run` is `-export`, else `run.export`, else `main`. It gets the arguments after `--` as an array of strings. An entry without `main` runs as a plain module, and a name given explicitly that is not an exported function is a usage error. `ajar run` loads a generated module, `ajar-run.js`, which imports the entry and hands the function to `ajar:run`. The function starts in a step of `Run`, after a `Host.GoWait` promise that the CLI releases once `Load` returns. So it is bounded like `Run`, by the command's context and Ctrl-C, with no per-call deadline or budget, and no request comes between `Load` and `Run` to fire the entry's timers outside `Run`. After it settles, the loop runs until nothing is pending. A throw or rejection exits 1. A returned integer from 0 to 255 is the exit status, and any other value is ignored. Test files import `test`, `advance`, `assert` and `assertEqual` from `ajar:test`. `advance(ms)` moves the fake clock to each due timer in turn, so a 10-second interval fires six times in `advance(60_000)`.

`ajar repl` loads a generated entry module whose `evaluate` export runs each entry through `Sandbox.Call`, so `limits.deadlineMs` applies to every entry. A script that declares a top-level `let` or `const` again throws a `SyntaxError`, and rewriting declarations would need a JavaScript parser. Instead each entry runs as a sloppy direct `eval` inside a continuation that the previous entry created. Each entry gets a new lexical scope nested in the last one, so a second `let x` shadows the first, earlier bindings stay visible, `const` stays immutable, and `var` and functions persist through the chain. A function defined before a redeclaration keeps seeing the old binding, unlike the Chrome console. A returned promise is awaited before its result is printed. Between entries, one background `Run` fires timers. An interrupt during an evaluation stops it, which poisons the sandbox. A poisoned sandbox is replaced, and the REPL says that earlier definitions are gone. On a terminal, `golang.org/x/term` gives line editing and history. Piped input gets no prompt, so stdout holds only results and console output.

A consumer who needs their own host modules in the CLI builds their own binary:

```go
func main() {
	cli.Main(cli.WithModules(geo, storage), cli.WithGrants(map[string]any{"inbox": inbox}))
}
```

## What consumers build

The library stops at these packages. Actor systems, sandbox pools, request servers, tenant routing, storage and durable timers belong to the consumer. A sandbox keeps no durable state, so anything that must survive a poisoned or replaced sandbox lives in a host module the consumer writes. Each example under `examples/` is a short program built from the public packages, with a test:

| Example | Shows |
| --- | --- |
| `workerpool` | Eight JavaScript workers reading a `go.chan`, with a `go.semaphore(4)` limiting fetches. |
| `sharedchan` | A Go-owned `Chan[Event]` granted to a sandbox, written by JavaScript and read by Go. |
| `geo` | A typed host binding and the `.d.ts` generated from it. |
| `tickloop` | A deterministic game loop on a fake clock and a seeded random source. |
| `actors` | One sandbox per object id, a channel as its mailbox, a storage module and alarms. A poisoned sandbox is rebuilt and its state survives in the store. |
| `handlers` | `net/http` requests served by a pool of sandboxes. A sandbox is replaced after 1,000 calls or any error. |
| `hooks` | One sandbox per tenant and code version, with a deadline and Go-side validation of the output. |

Isolation rests on three rules. A sandbox has only the globals and modules its `Config` installs, so it has no filesystem, network or process access unless a host module gives it one. Tenants never share a sandbox, because realms in one VM share jobs and heap. Any host panic or engine failure poisons the VM. In-process isolation is as strong as Ekuma's correctness and the Go runtime's, with no memory ceiling. A granted `gostd` primitive shares its contents with every holder, so grant deliberately.
