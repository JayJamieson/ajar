# M3 report: source, limits and CLI

M3 is done. Both demo criteria pass under `go test -race -p 2 ./...`. After the owner's review, the stock CLI reads `"s3"` sources through the AWS SDK. Self-deadlocks on locks, semaphores, WaitGroups, Onces and contexts now fail fast with `ErrStalled`, and the accepted changes are written into `DESIGN.md`. The plan was `docs/M3.md`. Decisions are in `docs/DECISIONS.md`, marked "(M3)".

Built and tested with Ekuma v0.6.0 (commit `f1a8b4b`) and go1.27.5 linux/amd64, on branch `m3-source-cli`, which sits on `m2-gostd`.

## State at the end of M3

Read this first if you are starting M4.

- **Branches.** `m2-gostd` holds M2 and `m3-source-cli` holds M3 on top of it. Both are pushed, and neither is merged. M4 branches from `m3-source-cli`.
- **What works.**
  - Sandboxes with timers, poisoning and `ErrStalled` (M0).
  - The platform globals and typed host modules over the JSON bridge (M1).
  - Go primitives for JavaScript, with release on close, poisoning and `free()`, and self-deadlocks reported as `ErrStalled` (M2 and M3).
  - Directory, `fs.FS` and S3 sources.
  - The `ajar` CLI with `run`, `call`, `check`, `types` and `test`.
- **Green.**
  - `go build ./... && go vet ./... && go test -race -p 2 ./...` passes, with a goroutine-leak check in every test that starts a sandbox.
  - gostd and sandbox pass repeated runs at `-cpu 1,2,4`.
  - CI (`.github/workflows/ci.yml`) passes and requires the `tsc` checks.
- **Dependencies.** Ekuma v0.6.0, `golang.org/x/net` v0.65.0 (with `x/text`), and the AWS SDK for Go v2, which only `cli` imports. A test keeps the SDK out of every library package.
- **Not started.** M4 (examples) and M5 (hardening).

## What was built

| Package | What it is |
| --- | --- |
| `source` | `FS(fsys)` for `embed.FS`, `*zip.Reader` and any `fs.FS`. `S3(client S3Getter, bucket, prefix)` over a one-method interface, versioned by ETag. |
| `sandbox` | `Host.NextTimer()`, the due time of the earliest pending timer, which `ajar:test` uses to step the fake clock. `Host.GoWait(work, blocked)`, which lets a stall check see waits that only the sandbox's own JavaScript can end. |
| `platform` | `DTS()` declares the globals that `Core` installs. A test checks the declared names against what `Core` adds to a bare VM. |
| `gostd` | `GrantedDTS(grant)` declares `ajar:go/granted`. Waits on sandbox-allocated locks, semaphores, WaitGroups, Onces and contexts are `GoWait` work, so a self-deadlock is `ErrStalled`. |
| `cli` | `Main`, `Run`, `WithModules` and `WithGrants`, plus `ajar.json`, the commands `run`, `call`, `check`, `types` and `test`, and the library modules `ajar:test` and `ajar:test/runner`. An `"s3"` source reads through the AWS SDK. |
| `cmd/ajar` | The stock binary: `cli.Main()`. |
| `.github/workflows/ci.yml` | Build, vet and `go test -race -p 2 ./...` with the `tsc` checks required. Its first run, on the pushed branch, passed in 2m8s. Its actions now use the current major versions. |

## Demo criteria

```
=== RUN   TestDemo1TestFiresInterval
    demo_test.go:56: ajar test:
          timers.test.js
            interval fires every 10s     ok  (clock advanced 60s)
            channel send wakes receiver  ok
        2 passed
    demo_test.go:77: ajar test with a failing file:
          broken.test.js
            one is two  FAIL
              AssertionError: arithmetic: expected 2, got 1
                  at assertEqual (ajar:test:38:22)
                  at run (ajar:test:43:18)
          timers.test.js
            interval fires every 10s     ok  (clock advanced 60s)
            channel send wakes receiver  ok
        2 passed, 1 failed
--- PASS: TestDemo1TestFiresInterval
=== RUN   TestDemo2TypesCheckExamples
    demo_test.go:169: using Version 7.1.2
    demo_test.go:175: ajar types wrote:
        types/platform.d.ts
        types/ajar-host.d.ts
        types/ajar-go.d.ts
        types/ajar-test.d.ts
        types/ajar-go-granted.d.ts
        types/app-geo.d.ts
        types/game-world.d.ts
        types/app-pages.d.ts
--- PASS: TestDemo2TypesCheckExamples
ok  	github.com/JayJamieson/ajar/cli
```

1. **`ajar test` fires a 10-second interval** (`cli/demo_test.go`). `timers.test.js` sets a 10-second interval that records `performance.now()`, then calls `await advance(60_000)`. The test asserts six firings at 10 to 60 seconds, in order, and `ajar test` exits 0. Adding a file with a failing assertion makes it exit 1 and print the assertion's message.
2. **`ajar types` output type-checks the examples.** A consumer CLI built with `WithModules(app:geo, game:world, app:pages)` and `WithGrants(inbox)` writes eight `.d.ts` files. `tsc --strict --checkJs` accepts the design's worker pool, shared channel, typed binding, tick loop and the test file against them. It rejects a copy that passes a number where `spawn` wants a string. `TestExamplesRun` also runs the examples, through `ajar check` and through `ajar call crawl.js crawl`.

Demo 1 found a real bug on its first run. Every test file's generated runner entry had one name and an empty version. The process-wide compile cache keys on name and version, so the second file ran the first file's tests. The entry is now versioned by its contents.

Other tests cover:
- `run`, including the default entry, an uncaught timer error and a missing file;
- `call`, including bad arguments and a throwing function;
- `check`, with a missing import, a syntax error, an export that does not exist and an absent host module, all reported per file without running any code;
- `ajar.json` limits, `test.include`, unknown fields and an `"s3"` source;
- a test that poisons its sandbox, after which the file's remaining tests run in a fresh one;
- usage errors.

At `8a7aac1`, the whole module passes `AJAR_REQUIRE_TSC=1 go test -race -p 2 -cpu 1,2,4 -count=2 ./...` in a clean worktree.

## Using the CLI

```text
$ ajar run hello.js
hello after 100ms
exit 0 · idle · 108ms

$ ajar call jobs.js sumSquares '[[1,2,3,4]]'
30
8ms

$ ajar check
ok    main.js
FAIL  missing.test.js
      Error: sandbox: module "lib/nope.js": openat lib/nope.js: no such file or directory
1 of 2 modules failed

$ ajar types -o types
types/platform.d.ts
...
```

Console output from `console.log`, `info` and `debug` goes to stdout. `warn` and `error` go to stderr, as do the summary line and the timing. Exit codes are 0 on success, 1 for a failing script or test, and 2 for a usage error. `-C dir` reads `ajar.json` from `dir`. Without `ajar.json`, the source is the directory, the entry is `main.js`, and tests are `**/*.test.js`.

A consumer's binary adds its own modules and shared primitives:

```go
func main() {
	cli.Main(
		cli.WithModules(geo, storage),
		cli.WithGrants(map[string]any{"inbox": inbox}),
	)
}
```

Tests import `ajar:test`:

```js
import { test, advance, assert, assertEqual } from "ajar:test";

test("interval fires every 10s", async () => {
  /** @type {number[]} */
  const fired = [];
  const id = setInterval(() => fired.push(performance.now()), 10_000);
  await advance(60_000);
  clearInterval(id);
  assertEqual(fired, [10_000, 20_000, 30_000, 40_000, 50_000, 60_000]);
});
```

Each test file runs in its own sandbox, with a fake clock at the Unix epoch and a fixed random seed, so a run repeats exactly. `advance(ms)` moves the clock to each pending timer's due time in turn. At each step it yields with a zero-delay timer, which fires after the timers due at that time. So an interval fires once per period, unlike a single jump, which fires a late interval once. `assertEqual` compares JSON.

## How the `tsc` check runs in CI

CI fetches TypeScript 7.1.2 through `npx`, using the runner's network, and sets `AJAR_REQUIRE_TSC=1`. With that set, a missing `tsc` fails the four `tsc` tests instead of skipping them. Both paths were checked locally. With Node available the checks pass, and without Node on `PATH` they fail. The first CI run passed with the checks required, so they ran there. A runner without network sets `$AJAR_TSC` to a local compiler. I chose `npx` over a `package.json` so that the Go module carries no Node project, and the pinned version keeps runs repeatable.

## Changes accepted by the owner in this milestone

- **The tick-loop example now calls `spawn` with one argument.** The design called `spawn("slime", x, ++wave)`, but a host function takes one argument (M1). `DESIGN.md` now shows `spawn({ kind: "slime", x, wave: ++wave })`.
- **`Host.NextTimer`, `Host.Cleanup` and `Host.GoWait` are part of `Host`.** The first two are accepted and in `DESIGN.md`. `GoWait` is this round's addition for self-deadlock detection (below).
- **`ajar init` and `ajar repl` are a later enhancement**, listed in `DESIGN.md` after M5.
- **`ajar:test/runner` is importable.** The runner exports `count`, `name` and `run` from a library module so that `sandbox.Call` can reach a test file's tests without a new `Sandbox` method. A script can import it, which is harmless.

## The S3 client (owner's choice: AWS SDK for Go v2)

The owner chose the AWS SDK over hand-written request signing. The stock binary's `"s3"` source now uses `service/s3` and `config`, with the standard AWS credential chain: environment, shared config and credentials files, SSO, and instance or container roles.

```json
{ "source": { "s3": { "bucket": "code", "prefix": "v1", "region": "eu-west-1" } } }
```

`endpoint` and `pathStyle` point it at an S3-compatible store such as MinIO. `ajar check` links only the entry for an S3 source, and `ajar test` needs a directory, because a bucket prefix is not listed. The SDK's per-object debug line about missing checksums is turned off, because S3-compatible stores rarely send one.

**What it costs.** `go.mod` gains three direct requirements, `aws-sdk-go-v2` v1.51.1, `config` v1.34.2 and `service/s3` v1.119.2, plus 15 indirect modules. `cli` compiles 115 AWS and smithy packages, and the stock binary grows from 17.2 MB to 27.9 MB (linux/amd64).

**The library stays free of it.** Only `cli` imports the SDK. `go list -deps` shows no AWS package for `sandbox`, `clock`, `platform`, `platform/intl`, `host`, `gostd`, `source` or `limits`, and `source.TestLibraryGraphExcludesAWS` keeps it that way. Go's module graph does list the SDK in `go.mod` for every consumer of the module, but it is downloaded and compiled only by programs that import `cli`. `source.S3` stays on its one-method `S3Getter`.

**Tests use no network and no credentials.** `cli.TestS3Source` runs `call`, `check`, `run` and `test` against an `httptest` server that speaks path-style GetObject. It uses static test credentials from the environment and turns off config files, profiles and IMDS. The server checks that every request is SigV4-signed with the test key. A missing key becomes `fs.ErrNotExist`.

## Self-deadlock detection

The owner asked that a script awaiting something only its own sandbox could release fail fast rather than wait for its deadline.

```js
const m = go.mutex();
await m.lock();
await m.lock();   // Call returns ErrStalled at once; no deadline needed
```

**How it works.**
- **The sandbox.** `Host.GoWait(work, blocked)` is `Host.Go` with a probe. When no timer is pending and every pending Go operation is `GoWait` work whose probe reports blocked, the sandbox treats itself as idle. A waiting `Call` or `Load` returns `ErrStalled`, which was already in the Contracts, and `Run` returns. The sandbox stays usable, and the stalled wait stays pending. A later call that unlocks lets it finish.
- **Which gostd waits count.** A wait counts only if its handle is sandbox-allocated and its `{ ctx }`, if any, can be cancelled only by the sandbox. That means not granted, not from `withTimeout`, and with no such ancestor. A lock or semaphore wait records its grant under the semaphore's own mutex. The probe therefore reads the same state as the grant, and never sees a granted waiter as still queued.
- **Ending waits.** The probe also reports "not blocked" once the wait's handle or context has ended. A JavaScript `cancel()` or `free()` reaches the goroutine through `context.AfterFunc`, on another goroutine. Until then the waiter still looks queued.

**Covered.** `lock`, `rLock` and `acquire` on a `Mutex`, `RWMutex` or `Semaphore` the sandbox allocated. `wait` on its `WaitGroup`. A second `once.do` while the first is running. `ctx.done` of a context that only it can cancel.

**Never counted.** Granted primitives, since Go can release them. A `{ ctx }` that Go or a timeout can cancel. Any pending timer or ordinary `Host.Go` operation, since each could still run JavaScript.

**Not detected: channels.** A `send`, `recv` or `select` on a sandbox-allocated channel waits until the deadline, as before. Those channels are real Go channels, so that one Go `select` can mix them with granted ones. A goroutine that has just completed a receive looks the same as one still blocked until it reports back, so a stall check could report a false stall in that window. Detecting them soundly would need gostd's own channel implementation for sandbox-allocated channels, which one Go `select` could not combine with granted channels. This is written into `DESIGN.md` and `DECISIONS.md`.

**Tests** (`gostd/stall_test.go`, and `sandbox/host_test.go` `TestHostGoWaitStalls`):
- **Stalls promptly, with no deadline set:**
  - a lock held by the sandbox itself, with the stalled waiter getting the lock once a later call unlocks;
  - a semaphore whose permits the sandbox holds;
  - an RWMutex read lock upgraded to a write lock;
  - a WaitGroup add that is never matched;
  - a Once waiting on itself;
  - `ctx.done` of a context that is never cancelled.
- **Does not stall:**
  - a granted lock that a Go goroutine holds and then releases;
  - a self-held lock that a timer releases;
  - a wait with a context that Go cancels;
  - a just-cancelled context, or a just-freed handle, run 300 times each.
- **Under a fake clock,** a pending timer, or a `withTimeout` context, keeps the call waiting until the test advances the clock. Without either, the call stalls.
- **`Run`** returns with only a self-deadlocked wait left.
- **A channel `recv`** that nothing sends to still waits until its deadline.

**Mutation checks.** Without gostd's probes, the self-deadlock test waits out its deadline and fails. Without the granted-handle exclusion, the Go-held lock is wrongly reported as stalled. Without the sandbox's probe check, `TestHostGoWaitStalls` fails.

**Adversarial review.** A separate reviewer (Claude Opus) tried to break the detector. It found one false stall, and a stress run found another. Both are fixed, and each has a test that failed before its fix:
1. **A just-cancelled `{ ctx }` or a just-freed handle** (found by the stress run, in 14 of 60 runs of `TestLocks`). The probe saw the waiter still queued because the cancellation had not reached its goroutine yet. Fixed in `5958daa`.
2. **A WaitGroup reused in one turn** (found by the reviewer). `done(); add(1)` released a pending `wait()` but left the probe reading a non-zero counter. A JavaScript `wait()` now takes the zero channel when it is called and waits on that channel. Fixed in `8a7aac1`.

The reviewer found the rest sound:
- the grant record under the semaphore's mutex;
- a cancelled waiter at the head of a queue;
- `free()`;
- how a context becomes external;
- Once and `ctx.done`;
- granted primitives, two sandboxes, and mixed operations;
- lock order.

It also noted something that was there before this change. When `Run`'s own context ends at the moment a Go completion arrives, the completion is dropped and its promise never settles (`sandbox/eventloop.go`, `complete`). That is listed under the known gaps.

**Repeat runs.** After both fixes, `go test -race -p 2 -cpu 1,2,4 -count=20 ./gostd ./sandbox` passed, which is 60 runs of each, at `8a7aac1`.

## Accepted decisions, and where they are recorded

`docs/DESIGN.md` is the plan with every accepted decision written in. `docs/DECISIONS.md` has one line per decision, newest last. Lines are marked "API" for a correction to the design's Ekuma claims, "Accepted", "Decision", "Superseded", or "Proposed" for a change not yet accepted. Each line names its milestone. Taken together, the decisions a newcomer will meet in M4 are these:

| Area | Decision | Where |
| --- | --- | --- |
| Sandbox | `Installer` and `Host`. `Host` now has `Go`, `GoWait`, `Cleanup`, `NextTimer`, `DefineModule` and timers | DESIGN "Core Go interfaces"; DECISIONS M0, M1, M2, M3 |
| Sandbox | `ErrStalled` covers a self-deadlock as well as a promise nothing can settle | DESIGN Contracts "JS errors in Go"; DECISIONS M0, M3 |
| Sandbox | Timers fire only while a call or `Run` is active, and a late interval fires once | DECISIONS M0 |
| Host bindings | One argument per host function. `HostError` carries its message only for errors with a `Code()`. Integers beyond 2^53 cross as strings | DESIGN Contracts; DECISIONS M1 |
| gostd | Release on close, poisoning and `free()`. `GoCancelled` comes from `free()` | DESIGN gostd section and Contracts; DECISIONS M2 |
| gostd | Limits cover sandbox-allocated primitives only | DESIGN gostd section; DECISIONS M2 |
| gostd | Un-awaited operations run concurrently, as in Go | DESIGN gostd section; DECISIONS M2 |
| gostd | A sandbox that ends forgives its unmatched WaitGroup adds | DESIGN gostd section; DECISIONS M2 |
| gostd | Self-deadlocks on locks, semaphores, WaitGroups, Onces and contexts are `ErrStalled`. Channel waits are not detected | DESIGN gostd section; DECISIONS M3 |
| Examples | The tick loop's `spawn` takes one object | DESIGN "Deterministic tick loop"; DECISIONS M3 |
| Source | `source.FS`, and `source.S3` over a one-method `S3Getter` | DESIGN "Source"; DECISIONS M3 |
| CLI | The `"s3"` source uses the AWS SDK v2, and only `cli` imports it | DECISIONS M3; this report |
| CLI | `ajar:test`'s `advance` steps the fake clock with `Host.NextTimer` | DECISIONS M3 |
| CI | `tsc` runs through `npx` and is required in CI | DECISIONS M3; this report |
| Dependencies | `x/net`, `x/text`, the AWS SDK, and Ekuma's `purego` (indirect) | DECISIONS M0, M1, M3; `docs/ekuma-pin.md` |

## Known gaps and deferred items

- **Channel waits are not detected as self-deadlocks.** A `send`, `recv` or `select` on a sandbox-allocated channel that nothing will complete waits until the call's deadline, or forever under `Run` with no deadline. The reason is under "Self-deadlock detection" above. A script that forgets to `close()` a channel inside a worker pool is the common case.
- **Granted element types in `.d.ts` are deferred to M4.** `GrantedDTS` types elements by kind, so a `Chan[Event]` is `Chan<any>`. Reusing `host`'s interface generator would give `Chan<Event>`. That generator lives in `host/dts.go` and would move into `internal/bridge`. The M4 row in `DESIGN.md` lists it.
- **`ajar init` and `ajar repl` are a later enhancement**, after M5, as `DESIGN.md` says.
- **`Run`'s context can drop a completion.** This was there before M3. If `Run`'s own context ends just as a Go completion arrives, the completion is dropped and its promise never settles. The sandbox is not poisoned. A fix would keep the completion for the next step.
- **Timers that gostd waits on are not stepped by `advance`.** `{ after }` in `select` and `withTimeout` wait on the fake clock directly, not on the sandbox's timer heap. `advance` passes their due times in one jump, and their promises settle once the goroutine reports back. A test that awaits the promise sees the right result.
- **A value received as a sandbox ends is lost**, as with a Go goroutine that exits after receiving (M2).
- **No memory ceiling.** This is M5's child-process helper, as the design says.

## Environment notes for the next agent

- **Go and Node.** `export PATH=$HOME/.local/go/bin:$HOME/.nvm/versions/node/v24.18.0/bin:$PATH`. Go 1.27.5 is not on `PATH` by default. Keep test parallelism at `-p 2`.
- **Commands.** `go build ./... && go vet ./... && go test -race -p 2 ./...`. After touching gostd's waits or the sandbox loop, also run `go test -race -p 2 -cpu 1,2,4 -count=20 ./gostd ./sandbox`, which takes about 5 minutes. Both false stalls in this milestone showed up only in repeated runs.
- **Run stress tests in a clean worktree** (`git worktree add --detach /tmp/x HEAD`) when anything else may be writing scratch tests into the packages.
- **Leak checks.** Call `internal/leakcheck.Check(t)` first in a test, before cleanups that close sandboxes. Such tests must not run in parallel.
- **No network or credentials in tests.** The S3 tests use `httptest` and the `offlineAWS(t)` helper in `cli/s3_test.go`.
- **Running the CLI.** `go run ./cmd/ajar -C <dir> <command>`. Tests drive it through `cli.Run` with buffers. See `ajar(t, dir, opts, args...)` in `cli/demo_test.go`.
- **Requiring `tsc` locally.** `AJAR_REQUIRE_TSC=1 go test ./...` makes the `tsc` checks fail instead of skip when TypeScript is unavailable.
- **M4 starting point.** `cli/demo_test.go`'s `examples` map and `exampleCLI()` hold the design's examples in their checked form, with fake host modules. M4's `examples/` can grow from them into runnable programs. Read `docs/M2-REPORT.md` "How release works" before changing gostd.
