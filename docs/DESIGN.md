# Scriptable runtime on Ekuma: design plan

Dec 20, 2026 · @Jay

## Goals and decisions

A small Go library of primitives for running JavaScript on stock Ekuma, plus a `ajar` CLI to run and test scripts. It stops at the primitives: actor systems, request handlers, tenant hooks and game loops are things library consumers build on top, and `examples/` shows how.

| Decision | Choice |
| --- | --- |
| Shape | A Go library of composable packages; the `ajar` CLI runs scripts and tests on top of them |
| Layers | L0 stock Ekuma, L1 `sandbox`, L2 `platform`, `host`, `gostd`, `source`, `limits` |
| Not in the library | Object model, mailboxes, storage, alarms, request routing, tenant management; consumers build these |
| Go primitives from JavaScript | `gostd`: slices, maps, channels, mutexes and semaphores allocated and used from JS, scoped to one sandbox |
| Host bindings | `host.NewModule` with typed Go functions and generated `.d.ts` |
| Platform APIs | Minimal: console, timers, URL, TextEncoder and TextDecoder, structuredClone, atob and btoa. `Intl` is opt-in through `platform/intl` |
| Engine | Stock Ekuma; no patches and no fork |

Out of scope: outbound `fetch`, TypeScript compilation, persistence, durable timers and in-process memory limits. Timers are in-memory only, and anything durable is a host module the consumer writes.

## What stock Ekuma forces us to build

Ekuma is a pure-Go engine with no platform globals, no event loop, no memory accounting, no snapshots and no way for JavaScript to share Go data, so the library supplies those. These findings came from reading the source and examples; M0 checked each by running it (see `docs/M0-REPORT.md`).

| Gap in stock Ekuma | What we build | Layer |
| --- | --- | --- |
| No `setTimeout`, `console`, `URL`, `TextEncoder`, `structuredClone`, `fetch`, `atob` (only the test harness has them) | A `platform` package of host-bound globals; `structuredClone` is written in JS, where key enumeration works | L2 |
| No event loop; the engine runs no goroutines | One goroutine owns each VM; our own timer heap and completions channel resolve promises. `PromiseResolver.Resolve` runs the continuations itself, so the loop never calls `AwaitJobs` | L1 |
| `ValueOf` maps only primitives, `[]any` and `map[string]any`; no key enumeration or property accessors on the public API | A JSON bridge for arguments and results: JS-side `stringify` and `parse` shim, Go-side `encoding/json` | L2 |
| JavaScript cannot allocate or share Go slices, maps and channels, or use Go locks | `gostd`: opaque handles with methods, promise-based blocking calls, all scoped to one sandbox | L2 |
| A context stop, internal error or host panic permanently poisons the VM | Poison-and-replace: the sandbox reports `Poisoned()`, and the consumer builds a new one | L1 |
| No snapshot or serialize facility | The library keeps no durable state; the VM is disposable, and consumers keep state in their own host modules | L1 |
| No memory accounting; string and buffer caps are compile-time constants | Per-call deadline, call and byte budgets, and `gostd` allocation limits in-process; a hard memory ceiling needs a separate process | L2 |
| Call depth fixed at 10,000 frames for non-tail calls; strict-mode tail calls (all module code) reuse their frame, so they are unbounded and leave the caller out of stack traces; the stack-slot limit is settable only from tests | Accept the fixed depth; document it as the ceiling for non-tail recursion. The deadline stops runaway tail recursion | L2 |
| Parse cost per VM | Parse once with `ParseUnboundScript` or `ParseUnboundModule`, then `BindScript` or `BindModule` into each VM | L1 |

The upgrade path for the JSON bridge is a small Ekuma patch adding `OwnKeys` and `DefineAccessor` to the public API; the engine already has both internally. The plan does not depend on that patch.

## Layered architecture and package layout

The library has three layers on stock Ekuma, and each depends only on the ones below it. Everything above L2 (object models, mailboxes, storage, schedulers, request routing) belongs to the consumer, who composes these packages as needed.

```text
 Built by library consumers (not part of the library): actors, handlers, hooks, tick loops
        |            |            |            |            |
 +------------+-----------+-----------+-----------+-----------+
 |  platform  |   host    |  gostd    |  source   |  limits   |   L2
 +------------+-----------+-----------+-----------+-----------+
        |            |            |            |            |
 +---------------------------------------------------------------+
 | sandbox: VM wrapper, event loop, timers, poison-and-replace   |   L1 (+ clock)
 +---------------------------------------------------------------+
                               |
 +---------------------------------------------------------------+
 | Ekuma, stock: pure-Go JavaScript engine, no patches           |   L0
 +---------------------------------------------------------------+
```

L2 packages are independent of each other except that `platform` and `gostd` are written as `host` modules, so a consumer can install any subset. What the library deliberately leaves out is as important as what it ships.

```text
ajar/
  sandbox/       L1  VM wrapper, event loop, timers heap, poison-and-replace, compile cache
  clock/         L1  real and fake clocks
  platform/      L2  console, timers, URL, TextEncoder, structuredClone, atob and btoa
  platform/intl/ L2  opt-in Intl: the only package that imports ekuma/intl
  host/          L2  module builder, typed Fn, JSON bridge, .d.ts generation
  gostd/         L2  slices, maps, channels, mutexes and semaphores for JavaScript
  source/        L2  code sources: dir, embed.FS, zip, S3, versions
  limits/        L2  deadlines, call and byte budgets, allocation quotas
  cli/               exported CLI entry point, so consumers can add their own host modules
  cmd/ajar/          the stock CLI
  examples/          not library code: actors, handlers, hooks, tick loop built on the above
```

## Core Go interfaces

These signatures are the contract a consumer builds against; bodies are omitted and names are placeholders.

### Sandbox (L1)

A `Sandbox` owns one Ekuma VM on one goroutine. Every call into JavaScript runs to completion, drains the jobs and timers due now, and returns. A cancelled or failed call poisons the VM; the sandbox reports that, and the consumer replaces it.

```go
package sandbox

type Config struct {
    Clock   clock.Clock   // real or fake
    Rand    io.Reader     // seeds Math.random and crypto
    Source  source.Source // resolves module imports
    Globals []Installer   // run in order; the sandbox installs nothing else (platform.Core() for console and timers)
    Limits  limits.Call
    Log     *slog.Logger  // console output
}

type Sandbox interface {
    // Load compiles (cached) and evaluates the entry module.
    Load(ctx context.Context, entry string) error
    // Call invokes an exported function and awaits its promise.
    Call(ctx context.Context, fn string, args ...json.RawMessage) (json.RawMessage, error)
    // Run drives the event loop until nothing is pending or ctx ends.
    Run(ctx context.Context) error
    // Poisoned reports that the VM can no longer run JavaScript.
    Poisoned() bool
    // Close cancels pending work and releases everything the sandbox owns.
    Close() error
}

// Installer adds globals or modules to a fresh sandbox. platform, host and
// gostd are all installers; the caller lists the ones it wants in Config.Globals.
type Installer interface{ Install(h Host) error }

// Host is the VM and its event loop, for use on the sandbox's goroutine only:
// during Install and inside host functions and callbacks.
type Host interface {
    VM() *ekuma.VM
    Clock() clock.Clock
    Rand() io.Reader
    Log() *slog.Logger
    SetTimer(fn ekuma.Value, delay time.Duration, repeat bool) int
    ClearTimer(id int)
    // DefineModule makes m importable under a bare specifier such as "app:geo";
    // defining a name twice is an error. Module looks one up, or returns nil.
    DefineModule(name string, m *ekuma.Module) error
    Module(name string) *ekuma.Module
    // Go runs work on a goroutine; the returned promise settles with its result
    // through the completions channel. work's ctx ends on Close or poisoning.
    // A panic in work poisons the sandbox, as a panic in a host function does.
    Go(work func(ctx context.Context) (any, error)) ekuma.Value
    // GoWait is Go for work that only this sandbox's JavaScript can let finish;
    // blocked reports whether it is stuck, so a self-deadlock is ErrStalled.
    GoWait(work func(ctx context.Context) (any, error), blocked func() bool) ekuma.Value
    // Cleanup runs f once on the owner goroutine when the sandbox is closed or
    // poisoned, before Close (or the poisoning call) returns, newest first.
    Cleanup(f func())
    // NextTimer reports when the earliest pending timer is due.
    NextTimer() (time.Time, bool)
    // Effect reports something the script did outside the VM, such as a console
    // line or a host call; a journal records it and Replay checks it repeats.
    Effect(name, data string)
    // Unreplayable, called from Install, makes a sandbox that records or
    // replays fail to start with reason (gostd calls it).
    Unreplayable(reason string)
}

func New(cfg Config) (Sandbox, error)
```

### Host bindings (L2)

A `host.Module` becomes an importable synthetic module. Arguments and results cross as JSON, so Go signatures use ordinary structs; the builder generates the `.d.ts` from the same types.

```go
package host

func Fn[A, R any](f func(ctx context.Context, a A) (R, error)) Binding

type Module struct{ /* name + bindings */ }

func NewModule(name string) *Module
func (m *Module) Func(name string, b Binding) *Module
func (m *Module) Const(name string, v any) *Module
func (m *Module) DTS() string // TypeScript declarations for editors and tests
```

### Go primitives for JavaScript (L2, `gostd`)

`gostd` installs a `ajar:go` module into one sandbox. JavaScript allocates slices, maps, channels, mutexes and semaphores through it and gets back opaque handle objects whose methods are host functions. Go code can also create the same primitives and grant them to a sandbox by name, which is how a consumer shares a channel or map between JS and its own goroutines.

```go
package gostd

func Install(opts Options) sandbox.Installer

type Options struct {
    Limits Limits
    Grant  map[string]any // Go-owned primitives visible to JS by name
}

type Limits struct {
    MaxHandles  int   // live slices, maps, channels and locks
    MaxElements int   // across all collections
    MaxBytes    int64 // estimated payload size
}

// Go-side constructors; all are safe to share across goroutines.
func NewSlice[T any]() *Slice[T]
func NewMap[K comparable, V any]() *Map[K, V]
func NewChan[T any](capacity int) *Chan[T]
func NewMutex() *Mutex
func NewSemaphore(n int) *Semaphore
func NewRWMutex() *RWMutex
func NewWaitGroup() *WaitGroup
func NewOnce() *Once
func NewContext(parent *Context) *Context
```

The JavaScript surface:

| Handle | Created with | Methods |
| --- | --- | --- |
| Slice | `go.slice(kind?)` | `push(v)`, `pop()`, `at(i)`, `set(i, v)`, `removeAt(i)`, `clear()`, `len`, `toArray()` |
| Map | `go.map(kind?)` | `get(k)`, `set(k, v)`, `delete(k)`, `has(k)`, `size`, `keys()`, `entries()` |
| Channel | `go.chan({ cap, kind? })` | `send(v)` and `recv()` return promises; `trySend(v)`, `tryRecv()`, `close()`, and `for await` over the handle |
| Select | `go.select([...])` | Cases `{ recv: ch }`, `{ send: ch, value }`, `{ after: ms }`; resolves to `{ index, value, ok }` |
| Mutex | `go.mutex()` | `lock()` returns a promise; `tryLock()`, `unlock()`, `with(fn)` |
| Semaphore | `go.semaphore(n)` | `acquire(k = 1)` returns a promise of a release function; `tryAcquire(k)`, `release(k)` |
| RWMutex | `go.rwmutex()` | `rLock()` and `lock()` return promises; `tryRLock()`, `tryLock()`, `rUnlock()`, `unlock()` |
| WaitGroup | `go.waitGroup()` | `add(n)`, `done()`, and `wait()` returns a promise |
| Once | `go.once()` | `do(fn)` runs `fn` a single time; every caller gets a promise of the same result |
| Context | `go.context(parent?)` | `cancel()`, `withTimeout(ms)` returns a child, `done` is a promise that resolves on cancellation |

The behaviour that makes this safe:

- **Elements are JSON values.** A JS object can’t be stored in a Go collection, because a `Value` can’t leave its VM; objects are converted on the way in and out.
- **Blocking is always a promise.** The VM goroutine can’t block without freezing its own event loop. A separate Go goroutine waits and posts the result through the sandbox’s completions channel.
- **Cleanup follows the sandbox.** Pending operations are cancelled when the sandbox closes or is poisoned, and locks and permits it holds are released.
- **`select` is one Go `select`.** Racing two `recv()` promises would let the loser still consume a message, so selecting is a single operation.
- **Handles are scoped.** A handle from another sandbox is rejected; sharing happens only through `Grant` on the Go side.
- **Everything is limited.** Handle count, element count and bytes of the primitives a sandbox allocates are charged against `Limits`, and exceeding them throws into JavaScript. Granted primitives are not charged, because Go owns their contents.
- **A self-deadlock is `ErrStalled`.** A `Call` that awaits a lock, permits, a `WaitGroup`, a `Once` or a context that only its own sandbox could release returns `ErrStalled` at once, and `Run` returns. Waits on granted primitives, or with a context Go or a timeout can cancel, are never counted. Waits on channels are not detected and wait until the deadline, because a goroutine that has just received from a Go channel cannot be told from one still blocked.
- **Un-awaited operations run concurrently.** Two `send` calls that are not awaited are two goroutines, so they may arrive in either order, as in Go. Awaiting each keeps the order.
- **Ended sandboxes give back WaitGroup adds.** A sandbox's unmatched `add` counts are taken off when it ends, and as many later `Done` calls pass without effect, so a Go worker that finishes the handed-off work does not panic.

### Source (L2)

```go
package source

type Source interface {
    // Open returns module code and a version (content hash or tag) for the compile cache.
    Open(ctx context.Context, name string) (code []byte, version string, err error)
}

func Dir(path string) Source
func FS(fsys fs.FS) Source // embed.FS, zip.Reader, any fs.FS
func S3(client S3Getter, bucket, prefix string) Source
```

`Load` fetches its entry module off the owner goroutine: `Open`, the read and the compile (or a compile-cache hit) run as Go work, so timers fire and Go work settles meanwhile, and only binding and evaluating run on the owner. A context, deadline or `Close` that ends the fetch ends `Load` without poisoning, because no JavaScript ran. Static imports below the entry and dynamic `import()` go through Ekuma's synchronous loader, so from a slow source they still block the owner goroutine until Ekuma exposes a parsed module's static imports (`docs/EKUMA-PATCHES.md`, item 3). Bundling to one file, with the esbuild flags under TypeScript support, avoids it.

### Limits (L2)

```go
package limits

type Call struct {
    Deadline       time.Duration // wall time per Call; on expiry the VM is poisoned
    MaxHostCalls   int           // host-function calls per Call
    MaxBridgeBytes int           // JSON bytes crossing in either direction per Call
}
```

## Contracts

The interfaces above leave these behaviours open. Each is a decision for v1, and the M0 spike should confirm the ones that depend on Ekuma.

| Area | Decision |
| --- | --- |
| Go errors in JS | A host function’s error rejects its promise with `HostError`, a subclass of `Error` exported by `ajar:host`, with `message` and `code`. If the Go error, or one it wraps (found with `errors.As`), has a `Code() string` method, `code` is that and `message` is the error’s full text. Otherwise `code` is `ERR_HOST` and `message` is “host function failed”, so internal details stay in Go. Go stack traces and cause objects never reach JavaScript. |
| JS errors in Go | `Call` returns `*sandbox.ScriptError` with `Name`, `Message` and `Stack`. `errors.Is` works for `ErrDeadline`, `ErrPoisoned`, `ErrClosed` and `ErrStalled`. `ErrStalled` means a `Call` or `Load` is awaiting a promise that nothing pending can settle: no timer, and no Go operation except `Host.GoWait` work that only the sandbox's own JavaScript could end, such as a wait on a lock it holds. The sandbox stays usable. |
| Numbers over the bridge | Numbers within 2^53 cross as JSON numbers. `BigInt` crosses as a decimal string and decodes into any Go integer field and `*big.Int`. Go encodes every 64-bit integer kind (`int`, `int64`, `uint`, `uint64`, `uintptr`) and `*big.Int` beyond ±(2^53−1) as a decimal string. |
| Other types over the bridge | `undefined` and functions are omitted inside objects and become `null` at the top level. `Date` is an RFC 3339 string and decodes into `time.Time`. `Map`, `Set`, symbols and cyclic values throw `TypeError`. `[]byte` is a base64 string in v1. |
| Return values | `Call` returns the JSON of the settled value, and `undefined` becomes `null`. A rejected promise returns a `ScriptError`. `sandbox.Args(v...)` marshals Go values into arguments. |
| Module names | Library modules live under `ajar:` (`ajar:go`, `ajar:test`). Consumer host modules use any other prefix, `app:` by convention. A clash is rejected when the module is installed. |
| Globals and imports | Platform APIs are globals: `console`, `setTimeout`, `setInterval`, `clearTimeout`, `clearInterval`, `queueMicrotask`, `URL`, `URLSearchParams`, `TextEncoder`, `TextDecoder`, `structuredClone`, `atob`, `btoa`, `performance.now`, `crypto.getRandomValues` and `crypto.randomUUID`. `gostd` and host modules are imports only. A sandbox gets only what its `Config.Globals` installs. `Intl` is opt-in: importing `platform/intl` enables it in every VM in the program, because Ekuma has no per-VM switch, and `intl.Install(locale)` sets a sandbox's locale. |
| Import resolution | Relative specifiers resolve against the importing file inside the `source`. Extensions are required. Bare specifiers resolve only to host modules. There is no `node_modules` and no directory index. A path that escapes the source root is an error. `.json` imports load as JSON modules. |
| Concurrency | Every `Sandbox` method is safe from any goroutine; one owner goroutine runs them in FIFO order. A `Call` made while `Run` is active is queued as an event. `Close` is idempotent. |
| Deadlines | `Limits.Deadline` starts when a call leaves the queue and runs until its promise settles. The effective deadline is the earlier of it and the `ctx` deadline. Timers that fire during a call count toward that call. `Run` is bounded only by its `ctx`. |
| Time and randomness | `Date.now`, `performance.now` and timers read the injected `Clock`. `Math.random` and `crypto` read the injected `Rand`. Defaults are real time and `crypto/rand`. |
| Console | `console.log` and `info` go to Info, `warn` to Warn, `error` to Error and `debug` to Debug on the configured `slog.Logger`, with a `sandbox` attribute. |
| Compile cache | Keyed by module name and source version; compiled unbound modules are shared by all sandboxes in a process, and `Config.Cache` overrides it. A new version is a cache miss. |
| `gostd` kinds | `json` (the default), `int64`, `float64`, `string`, `bool` and `bytes`. A value of the wrong kind throws `TypeError`. |
| `gostd` handles | `free()` and `[Symbol.dispose]` release a handle. A double free is a no-op, and use after free throws `TypeError`. |
| `gostd` blocking calls | Reject with `GoCancelled` when their handle is freed; when the sandbox closes or is poisoned they stop and release what they hold. Reject with `GoContextDone` when an optional `{ ctx }` argument is cancelled. |
| `gostd` method names | RWMutex: `rLock`, `rUnlock`, `lock`, `unlock`, `tryRLock`, `tryLock`. WaitGroup: `add`, `done`, `wait`. Once: `do(fn)`. Context: `cancel`, `withTimeout(ms)`, `done`. The `s[i]` and `m.key` sugar is `go.indexed(handle)`, added only if the M0 `Proxy` check passes. |
| Sandbox pool | Not in the library for v1. The example pool serves one entry module at one source version and recycles after 1,000 calls or on any error. |
| Repo, licence, tests | One Go module at the repo root with `examples/` inside it. SPDX header on every file, MIT licence unless the owner says otherwise. `go vet ./...` and `go test -race ./...` must pass, with Ekuma pinned to a commit in `go.mod`. |

## Sandbox lifecycle and failure

A sandbox holds no durable state, so replacing a poisoned VM costs a rebuild and nothing more. Anything that must survive lives outside the VM, in host modules the consumer writes.

### Event loop

Ekuma runs JavaScript and promise jobs, and nothing else; it has no notion of “later”. The sandbox adds that with a loop on the VM’s goroutine:

- **Timers heap:** `setTimeout` and `setInterval` store the JS callback and a due time, ordered by due time. The loop sleeps until the earliest, using the injected clock, then calls it.
- **Completions channel:** host functions that wait on Go work, such as `gostd` channel receives, do the waiting in a separate goroutine and post the result here. The loop resolves the matching promise. `Resolve` runs the promise jobs before it returns, which lets the `await` continue; no `AwaitJobs` call is needed. Installers reach this through `Host.Go`.
- **Drain:** after every callback the loop runs pending promise jobs before taking the next event.
- **Two ways to drive it:** `Call` runs one function and returns when its promise settles; `Run` keeps the loop going until nothing is pending, which is what `ajar run` uses.

Timers live in the VM, so they vanish with it. Durable timing is a consumer concern, built from a host module and a store.

### Failure

| Event | Result | VM afterwards |
| --- | --- | --- |
| JavaScript exception | Error with message and stack returned from `Call` | Usable |
| Deadline exceeded | `ErrDeadline`; pending operations cancelled | Poisoned |
| Host function returns an error | Its promise rejects with `HostError` | Usable |
| Host function, or its `Host.Go` work, panics | Recovered and returned as an error | Poisoned |
| Awaited promise can never settle | `ErrStalled` | Usable |
| Host-call, byte or `gostd` limit exceeded | Thrown into JavaScript as an exception | Usable |
| `Close` | Pending operations cancelled; locks, permits and handles released | Closed |

A poisoned sandbox returns `Poisoned() == true`, and every later call fails fast. The consumer builds a replacement from the same `Config`; the compile cache makes that cheap.

### State between calls

Module-level variables survive between calls on the same sandbox, so a long-lived sandbox keeps its globals from one call to the next. Treat them as a cache, never as storage: a poisoned, recycled or replaced sandbox starts with none of them. Two scripts must never share a sandbox, and a pool serves exactly one entry module at one source version.

## Examples of the finished system

The first three examples use the library directly; the last shows how a consumer assembles the primitives into a larger model.

### Go primitives from JavaScript: a worker pool

Eight workers pull URLs from a Go channel, and a semaphore lets only four fetch at once. Results go into a Go map. `fetchPage` is a host binding the consumer supplied.

```js
import * as go from "ajar:go";
import { fetchPage } from "app:pages";

export async function crawl(urls) {
  const jobs = go.chan({ cap: 16 });
  const results = go.map();
  const gate = go.semaphore(4);

  async function worker() {
    for await (const url of jobs) {
      const release = await gate.acquire();
      try { results.set(url, await fetchPage({ url })); }
      finally { release(); }
    }
  }

  const workers = Array.from({ length: 8 }, worker);
  for (const url of urls) await jobs.send(url);
  jobs.close();
  await Promise.all(workers);
  return results.size;
}
```

### Sharing a channel between JavaScript and Go

Go creates a typed channel and grants it to the sandbox by name. JavaScript sends into it, and a Go goroutine reads the other end. The channel is internally synchronized, so neither side needs its own lock.

```go
inbox := gostd.NewChan[Event](256)

sb, _ := sandbox.New(sandbox.Config{
    Source: source.Dir("./scripts"),
    Globals: []sandbox.Installer{
        platform.Core(),
        gostd.Install(gostd.Options{Grant: map[string]any{"inbox": inbox}}),
    },
})

go func() {
    for {
        ev, ok := inbox.Recv(ctx)
        if !ok { return }
        handle(ev)
    }
}()
```

```js
import { inbox } from "ajar:go/granted";

export async function onSave(doc) {
  await inbox.send({ kind: "saved", id: doc.id });
}
```

### Typed host binding

Go types describe the binding once. The same types produce the JSON bridge at runtime and the TypeScript declarations that editors and `ajar types` use.

```go
type Point struct {
    Lat float64 `json:"lat"`
    Lon float64 `json:"lon"`
}
type DistanceArgs struct{ A, B Point }

geo := host.NewModule("app:geo").Func("distance", host.Fn(
    func(ctx context.Context, a DistanceArgs) (float64, error) {
        return haversine(a.A, a.B), nil
    }))
```

```ts
// generated by geo.DTS()
declare module "app:geo" {
  export interface DistanceArgs { A: Point; B: Point; }
  export interface Point { lat: number; lon: number; }
  export function distance(args: DistanceArgs): Promise<number>;
}
```

### Deterministic tick loop

The sandbox, clock and host modules need nothing else. This runs a game-style simulation with a fake clock and a seeded random source, so the same seed and inputs always produce the same run.

```go
clk := clock.NewFake(time.Unix(0, 0))
sb, _ := sandbox.New(sandbox.Config{
    Clock:   clk,
    Rand:    rand.NewChaCha8([32]byte{1}), // fixed seed
    Source:  source.Dir("./game"),
    Globals: []sandbox.Installer{platform.Core(), world.Module()},
})
sb.Load(ctx, "main.js")

for tick := 0; tick < 600; tick++ {
    clk.Advance(16 * time.Millisecond)
    if _, err := sb.Call(ctx, "update", json.RawMessage(`{"dt":16}`)); err != nil {
        break
    }
}
```

```js
// game/main.js
import { spawn } from "game:world"; // spawn takes one argument, like every host function

let wave = 0;
export function update({ dt }) {
  if (performance.now() > (wave + 1) * 5000) spawn({ kind: "slime", x: Math.floor(Math.random() * 10), wave: ++wave });
}
```

### Larger models, built by the consumer

A Durable-Objects-style actor system, Workers-style handlers and tenant hooks need no library support beyond the primitives above. Each is a short program in `examples/`:

| Model | Assembled from |
| --- | --- |
| Actors | One sandbox per object id, a Go channel as the mailbox, a `storage` host module over the consumer’s database, and a ticker that calls `alarm` when a stored time passes |
| Request handlers | A pool of sandboxes in a Go channel, one `Call("fetch", ...)` per request through a `net/http` adapter, a sandbox recycled after N uses |
| Tenant hooks | A sandbox per tenant and code version from `source`, typed host functions for inputs, a `limits.Call` deadline, and Go-side validation of the output |
| Game or simulation | The tick loop above |

The core of the actor example shows how little glue it takes:

```go
// examples/actors/actor.go (sketch)
func (a *Actor) loop(ctx context.Context, newSandbox func() (sandbox.Sandbox, error)) {
    for c := range a.mail { // one message at a time
        out, err := a.sb.Call(ctx, c.method, c.args...)
        if a.sb.Poisoned() {
            a.sb.Close()
            a.sb, _ = newSandbox() // durable state is in the consumer's store, so this is a rebuild
        }
        c.reply <- result{out, err}
    }
}
```

## CLI and config

The `ajar` CLI runs, calls and tests scripts with the platform and `gostd` modules installed. It knows nothing about objects, stores or servers. A consumer who needs their own host modules in the CLI builds a custom binary with the exported `cli` package:

```go
func main() {
    cli.Main(cli.WithModules(geo, storage)) // same commands, plus the consumer's host modules
}
```

A project’s `ajar.json` sets the source, entry point and limits:

```json
{
  "source": { "dir": "./src" },
  "entry": "main.js",
  "limits": { "deadlineMs": 5000, "hostCalls": 10000, "bridgeBytes": 1048576 },
  "gostd": { "maxHandles": 1000, "maxElements": 100000, "maxBytes": 16777216 },
  "test": { "include": ["**/*.test.js"] }
}
```

| Command | What it does |
| --- | --- |
| `ajar init` | Scaffold `ajar.json`, a sample module and a sample test |
| `ajar run [entry]` | Load the entry module and run the event loop until nothing is pending; exit code 1 on an uncaught error |
| `ajar call <file> <fn> '<json args>'` | Load a module, call one exported function, print the JSON result |
| `ajar repl` | Interactive prompt with the platform and `gostd` modules available |
| `ajar check` | Parse every module and resolve imports without running anything |
| `ajar types` | Write `.d.ts` files for the platform, `gostd` and any host modules compiled into the binary |
| `ajar test` | Run `*.test.js` files with a fake clock, where `advance(ms)` fires due timers in order |

A short session:

```text
$ ajar run hello.js
hello after 100ms
exit 0 · idle · 104ms

$ ajar call jobs.js sumSquares '[[1,2,3,4]]'
30   9ms

$ ajar test
  timers.test.js
    interval fires every 10s        ok  (clock advanced 60s)
    channel send wakes receiver     ok
2 passed
```

Tests need no real waiting: the fake clock moves only when a test calls `advance`.

## TypeScript support

The library runs JavaScript only. TypeScript is compiled or stripped by the consumer’s build step, and the sandbox loads the output through `source`. Ekuma covers nearly all of ES2026, so the build should leave modern syntax alone and only remove types. These flags and feature lists are untested against Ekuma until the M0 spike runs them.

```bash
esbuild src/main.ts --bundle --format=esm --platform=neutral --target=esnext \
  --external:ajar:* --external:app:* --outfile=dist/main.js
```

- **`--format=esm`:** the sandbox loads entry points as modules.
- **`--platform=neutral`:** no Node built-ins or Node module resolution, because the sandbox has neither.
- **`--target=esnext`:** nothing is lowered. If the spike finds a syntax feature Ekuma lacks, pin a lower target such as `es2022`.
- **`--external`:** one flag per host module prefix, such as `ajar:*`. Host modules are resolved at run time and must not be bundled.
- **Bundling:** optional, and recommended for remote sources such as S3. Without `--bundle`, each file is compiled alone and `source` resolves the imports, which then need `.js` extensions; each import is read on the sandbox's owner goroutine, so a slow read stalls its timers. The entry module alone is fetched off it.

Supported, because esbuild strips or rewrites them to plain JavaScript:

- Type annotations, interfaces, type aliases, generics, `as`, `satisfies` and `import type`
- Enums and namespaces, which compile to ordinary JavaScript objects
- Class parameter properties and standard class fields

Not supported:

- **Type checking:** esbuild does not check types. Run `tsc --noEmit` separately, with the `.d.ts` files from `ajar types` included.
- **Per-file only features:** esbuild compiles each file alone, so use `isolatedModules` and `verbatimModuleSyntax` in `tsconfig.json` to catch code that needs whole-program type information.
- **Legacy forms:** `emitDecoratorMetadata` and `import x = require()`.

## Limits and isolation with stock Ekuma

Time, call counts, bytes and `gostd` allocations can be limited in-process; heap memory cannot. A hard memory ceiling needs a separate process, so a consumer who runs untrusted code starts sandboxes in a child process under `GOMEMLIMIT` or a cgroup. A helper for that is a later addition.

| Limit | Mechanism | In v1 |
| --- | --- | --- |
| Wall time per call | `context` deadline; Ekuma polls it and stops the VM, which is then poisoned | Yes |
| Call depth | Fixed 10,000 frames for non-tail calls; overflow throws a `RangeError`. Strict-mode tail calls are unbounded and are stopped only by the deadline | Yes, not configurable |
| Host-call count | Counter in the `host.Fn` wrapper; over budget, the call rejects with `HostError` | Yes |
| Bytes across the bridge | Cap on JSON arguments and results per call | Yes |
| `gostd` handles, elements and bytes | Charged on every allocation and insert; over budget throws into JavaScript | Yes |
| String and buffer size | Ekuma’s compile-time caps, about 1 GiB and 4 GiB on 64-bit; too high to protect a host | No |
| Heap memory | No accounting in stock Ekuma; needs a separate process | Consumer, later a helper |

Isolation rests on three rules:

- **No ambient authority.** A sandbox has only the globals and modules its config installs; there is no filesystem, network or process access unless a host binding provides it.
- **One VM per trust boundary.** Realms in one VM share jobs and heap, so tenants must not share a sandbox.
- **Any host panic or engine error poisons the VM.** The sandbox discards it, and the call returns an error.

In-process isolation is as strong as Ekuma’s correctness and the Go runtime’s, with no memory ceiling. A `gostd` primitive shared with Go also shares its contents with whoever else holds it, so grants should be deliberate.

## Milestones with demo criteria

Six milestones, each ending in something that runs. M0 comes first because it settles the open assumptions about Ekuma; no later milestone starts until its demo passes.

| Milestone | Builds | Demo criterion |
| --- | --- | --- |
| M0 Sandbox | `sandbox`, `clock`, event loop, timers heap, console, deadline then poison then replace | A script using `setTimeout` and promises runs; `while(true){}` is stopped at the deadline and a new sandbox runs the next call |
| M1 Platform and host | `platform`, `host` builder, JSON bridge, `.d.ts` output | A typed Go binding is called from JavaScript, and its generated `.d.ts` type-checks against a sample script |
| M2 gostd | Slices, maps, channels, mutexes, semaphores, RWMutex, WaitGroup, Once, context, typed kinds, `select`, limits and cleanup on close | The worker-pool example runs; a Go goroutine reads a granted channel that JS writes to; closing a sandbox releases a held lock and cancels a pending `recv()` |
| M3 Source, limits and CLI | `source` (dir, `embed.FS`, S3), `limits`, `ajar run`, `call`, `check`, `types`, `test` | `ajar test` advances a fake clock to fire a 10-second interval; `ajar types` output satisfies a TypeScript check of the examples |
| M4 Examples | `examples/` with actors, handlers, hooks and the tick loop, each built only on public packages; `.d.ts` for granted primitives typed by their Go element types | Each example runs from its own `go run`, imports nothing internal, and has a test |
| M5 Hardening | Child-process helper with memory limits, record and replay, optional Ekuma patches | A memory-hungry script is killed without affecting other sandboxes; a recorded run replays identically |

## Assumptions to verify and open questions

The statements about Ekuma here first came from reading its source and examples. The M0 spike built and measured each assumption below against Ekuma v0.6.0; `docs/M0-REPORT.md` has the numbers.

- [x] Idle memory of one VM, and the cost of a fresh VM plus first eval (12 KiB idle; 23 to 52 µs; M0-REPORT item 1)
- [x] `BindScript` cost against a full parse for a 25 KB script (7 to 9x cheaper for scripts, 16 to 19x for modules; M0-REPORT item 2)
- [x] Overhead of a Go-to-JS `Invoke` and a JS-to-Go host call over 200,000 calls (about 500 ns and 150 ns; M0-REPORT item 3)
- [x] Whether resolving a promise from our event loop runs continuations as expected (it does, inside `Resolve`; `AwaitJobs` is not needed; M0-REPORT item 4)
- [x] Whether a retained timer callback `Value` keeps its closure alive, and what that costs (it does; 586 B for a small closure, freed once released; M0-REPORT item 5)
- [x] That a cancelled call leaves the VM poisoned and nothing else, so replacement is safe (yes; M0-REPORT item 6)
- [x] That host functions can be attached to an object through `SetHostData`, so a `gostd` handle’s methods can find their Go value (yes; a `Proxy` hides it; M0-REPORT item 7)
- [x] Whether `for await` works over a host-provided async iterator, and that `using` calls `[Symbol.dispose]` on a handle wrapper (both work; M0-REPORT item 8)

Later enhancements, after M5: `ajar init` and `ajar repl`. After v1, decided by the owner: recording and replaying `gostd`, which needs journaling at gostd's own choke point because its synchronous natives read Go-side state; and a cgroup option for `proc` (`memory.max` through `SysProcAttr.UseCgroupFD`), for consumers with a delegated cgroup.

Open questions:

- **Element types in `gostd`:** untyped JSON values stay the default, and an optional kind is accepted, such as `go.slice("int64")` to catch mistakes early and cut conversion cost; the v1 kinds are json, int64, float64, string, bool and bytes (see Contracts).
- **Handle syntax:** `s.at(i)` and `m.get(k)` need nothing special; `s[i]` and `m.key` come from an opt-in JavaScript `Proxy` shim over the handle. Ekuma supports `Proxy`, but a Proxy around a handle hides its `HostData`, so the shim’s traps must call methods on the unwrapped handle; the M0 spike should confirm this.
- **Handle lifetime:** explicit `free()` and sandbox close are certain; `using` or `FinalizationRegistry` can release handles earlier. Both exist in Ekuma; only using is deterministic, and FinalizationRegistry follows Go’s garbage collector, so it is a backstop.
- **More Go primitives:** `RWMutex`, `WaitGroup`, `Once` and `context`-style cancellation are now in the JavaScript surface table above; their method names are fixed for v1 (see Contracts).
- **Sandbox pool:** a pool is the first thing every handler-style consumer writes; it may belong in the library, though the current plan keeps it in `examples/`. If it does, a pool is bound to one entry module and one source version and never shared across code, so nothing can leak between different scripts. Module-level state survives between calls on the same sandbox, so a pooled sandbox keeps its globals from one call to the next. Options: recycle after N uses or on any error, or reset by replacing the sandbox, and tell consumers to treat globals as a cache, not storage. Decision for v1: the pool stays in examples/, bound to one entry and source version, and recycles after 1,000 calls or on any error.
- **TypeScript:** proposed as the consumer’s build step, with no compiler in the library; the section below lists the supported features and esbuild flags. Still open: whether a later Go-side strip tool is worth adding.
- **Library name and module path:** `ajar` and `github.com/JayJamieson/ajar` are the chosen name and module path (ajar, short for “AJAR Just Adds Runtime”; checked against GitHub repo names only, so confirm pkg.go.dev and npm before the first release).
