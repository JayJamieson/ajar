# M2 report: gostd

M2 is done. JavaScript allocates Go slices, maps, channels and sync primitives through `ajar:go`. Go shares its own primitives with a sandbox through `Grant`, and they appear in `ajar:go/granted`. When a sandbox closes, is poisoned, or frees a handle, everything it holds is released before the call returns. All four demo criteria pass under `go test -race -p 2 ./...`, and every test runs a goroutine-leak check. The plan was `docs/M2.md`. Every decision taken along the way is in `docs/DECISIONS.md`, marked "(M2)".

Built and tested with Ekuma v0.6.0 (commit `f1a8b4b`) and go1.27.5 linux/amd64, on branch `m2-gostd`.

## What was built

| Package | What it is |
| --- | --- |
| `gostd` (Go types) | `Chan[T]`, `Slice[T]`, `Map[K, V]`, `Mutex`, `RWMutex`, `Semaphore`, `WaitGroup`, `Once` and `Context`. All are safe to share between goroutines and sandboxes, and every blocking call takes a `context.Context`. |
| `gostd` (JavaScript) | `Install(Options)` defines `ajar:go` and `ajar:go/granted`. `shim.js` is the JavaScript half. It checks kinds and argument types, then calls Go natives. `DTS()` declares `ajar:go`. |
| `sandbox` | `Host.Cleanup(f)` runs `f` on the owner goroutine when the sandbox closes or is poisoned, before `Close` (or the poisoning call) returns. |
| `internal/bridge` | The JSON bridge, the JavaScript encoder and the `ajar:host` module, moved out of `host` so that `gostd` uses the same rules. `host`'s API is unchanged. |
| `internal/tsctest` | The `tsc` runner from M1's host test, shared with gostd and with M3's examples check. |

## Demo criteria

```
=== RUN   TestDemo1WorkerPool
    demo_test.go:94: 50 pages crawled by 8 workers, at most 4 fetches at once
--- PASS: TestDemo1WorkerPool
=== RUN   TestDemo2GoReadsGrantedChannel
--- PASS: TestDemo2GoReadsGrantedChannel
=== RUN   TestDemo3CloseReleasesAndCancels
--- PASS: TestDemo3CloseReleasesAndCancels
=== RUN   TestDemo4PoisonReleasesAndCancels
--- PASS: TestDemo4PoisonReleasesAndCancels
=== RUN   TestPendingRecvReceivesWhileAlive
--- PASS: TestPendingRecvReceivesWhileAlive
=== RUN   TestDTSTypeChecks
    dts_test.go:74: using Version 7.1.2
--- PASS: TestDTSTypeChecks
ok  	github.com/JayJamieson/ajar/gostd
```

1. **Worker pool** (`gostd/demo_test.go`). The design's `crawl` example runs unchanged against an `app:pages` host module. All 50 URLs are fetched, `crawl` returns 50, and `fetchPage` records at most 4 calls running at once. `TestDTSTypeChecks` also type-checks the example against `gostd.DTS()` with `tsc --strict --checkJs`.
2. **Go reads a granted channel.** Go grants `gostd.NewChan[Event](256)` as `inbox`. A goroutine reads it with `inbox.Recv(ctx)` while the design's `onSave` runs 10 times. It receives 10 typed `Event` values in order.
3. **Close releases and cancels.** A script holds a granted `Mutex` and leaves a `recv()` pending on a granted unbuffered channel. Right after `Close` returns, Go's `TryLock` succeeds, and Go's `TrySend` fails because no receiver is left. `TestPendingRecvReceivesWhileAlive` is the control: while the sandbox lives, the same pending `recv()` takes Go's value.
4. **Poisoning releases.** The same checks pass when a deadline poisons the sandbox. The release has already happened when the poisoning `Call` returns.

The tests were checked against broken code as well as the real one:
- Removing the release loop from the sandbox cleanup makes demos 3 and 4 fail with "the mutex is still held".
- Removing the sender's read lock from `Chan.Send` makes `TestGoChanCloseRace` panic with "send on closed channel".
- Disabling the limit check makes `TestLimits` fail.

**Repeat runs.** `go test -race -p 2 -cpu 1,2,4 -count=30 ./gostd` passed, which is 90 runs of the suite, both before and after the review fixes below. `go test -race -p 2 -cpu 1,2,4 -count=3 ./...` passed for the whole module.

## Adversarial review

A separate reviewer (Claude Opus, told only to break the release and concurrency claims) read the code and wrote scratch tests under `-race`. It confirmed that the core claims hold: recording holds under `state.mu`, the channel close protocol and lock order, the weighted semaphore under random cancellation, and limits accounting. It also found four bugs and two hazards. Each is now a test in `gostd/release_test.go` that failed on the old code, and all are fixed in one commit:

1. A `select` on `{ after }` alone held `Close` and the poisoning call until its timer fired, forever under a fake clock. Every operation's context now ends with the sandbox.
2. A `once.do` function that threw a value whose name or message cannot be read, such as `Object.create(null)`, left the Once running forever.
3. A script that replaced `Number` or `Array.prototype.push` could hand a native the wrong type and poison its own sandbox.
4. By the same means, `select` could refund a channel's bytes twice.
5. When a sandbox ended with `WaitGroup.add` counts that a Go worker would later `Done`, the worker panicked. Those adds are now forgiven.
6. `Once.Do` from Go sent broken JSON for a nil result and hung other callers if its function panicked.

## The JavaScript side

```js
import * as go from "ajar:go";
import { inbox } from "ajar:go/granted";   // Go's gostd.NewChan[Event](256)

const jobs = go.chan({ cap: 16, kind: "string" });
await jobs.send("a");
const { value, ok } = await jobs.recv();   // ok is false once closed and drained
for await (const v of jobs) {}              // ends when the channel closes

const sel = await go.select([{ recv: jobs }, { send: inbox, value: { kind: "x", id: 1 } }, { after: 100 }]);
// { index, value, ok }

const gate = go.semaphore(4);
const release = await gate.acquire();       // a release function that works once
release();

const mu = go.mutex();
await mu.with(async () => { /* holds the lock */ });

const ctx = go.context().withTimeout(5_000);
await jobs.recv({ ctx });                   // rejects with go.GoContextDone after 5s

using s = go.slice("int64");                // freed at the end of the block
s.push(2n ** 60n);                          // a BigInt fits an int64 kind
s.at(-1);                                   // "1152921504606846976", a string beyond 2^53
const m = go.indexed(go.map());             // m.key sugar over get and set
```

| Handle | Methods |
| --- | --- |
| Slice | `push`, `pop`, `at` (negative counts from the end), `set`, `removeAt`, `clear`, `len`, `toArray` |
| Map | `get`, `set`, `delete`, `has`, `size`, `keys`, `entries`. Keys are strings, finite numbers or booleans, and `keys` and `entries` are sorted by the key's JSON |
| Chan | `send`, `recv`, `trySend`, `tryRecv`, `close`, `len`, `cap`, `for await` |
| Mutex, RWMutex | `lock`, `tryLock`, `unlock`, `with`, and `rLock`, `tryRLock`, `rUnlock` on RWMutex |
| Semaphore | `acquire(k)` resolves to a release function, `tryAcquire(k)`, `release(k)` |
| WaitGroup | `add(n)`, `done()`, `wait()` |
| Once | `do(fn)`: every caller gets the JSON of the first `fn`'s result |
| Context | `cancel()`, `withTimeout(ms)`, `done` |
| Every handle | `free()` and `[Symbol.dispose]` |

**Errors.**

| Case | JavaScript sees |
| --- | --- |
| A value of the wrong kind, or a granted value that does not decode into `T` | `TypeError` |
| Use after free, or a handle method called on the wrong kind of handle | `TypeError` |
| Send on a closed channel, closing twice, unlocking a lock the sandbox does not hold, a negative `WaitGroup` counter | `TypeError`, where Go would panic |
| An index out of range in `set` or `removeAt`, `acquire(k)` beyond the semaphore's size, a channel capacity outside 0 to 2^24 | `RangeError` |
| Over `gostd.Limits` | `HostError` with `ERR_LIMIT_GO_HANDLES`, `ERR_LIMIT_GO_ELEMENTS` or `ERR_LIMIT_GO_BYTES` |
| `free()` while operations on the handle are pending | Those operations reject with `GoCancelled` |
| `{ ctx }` cancelled | `GoContextDone` |

Synchronous methods throw. Methods that return promises reject.

## How release works

This is the part a newcomer most needs to understand before changing gostd.

- **Every wait is a goroutine.** A blocking method first tries the operation on the VM goroutine (`TrySend`, `tryAcquire` and so on). If that would block, it starts a goroutine through `Host.Go`. The goroutine waits on a context that ends when the handle is freed, when the sandbox ends, or when `{ ctx }` is cancelled.
- **Holds are recorded under one mutex.** When a goroutine gets a lock or permits, it records the hold in the handle's view under `state.mu`, but only while the handle's context is live (`handle.keep`). If the handle has ended, it gives the hold back at once. `free()` and the sandbox cleanup end the context and release recorded holds under the same mutex. So a hold is released exactly once, even when it is acquired at the moment the sandbox dies and its promise is dropped.
- **Cleanup waits for goroutines.** The `Host.Cleanup` hook cancels every handle, releases holds, and waits for gostd's goroutines. `Close` therefore returns only after no pending `recv()` can take a value. A value that a goroutine has already received at that moment is lost, as it would be if a Go goroutine exited after receiving.
- **One weighted semaphore.** `Mutex` (1 unit), `RWMutex` (a read lock is 1 of 2^30 units, a write lock takes all of them) and `Semaphore` share one FIFO weighted semaphore with cancellable waits. A sandbox's view of any of them is one `lockView` that counts the write locks and units it holds.
- **Channels never panic.** `Chan.Send` holds a read lock. `Close` first closes a `closing` signal, which every blocked sender selects on, then takes the write lock and closes the Go channel. `select` takes the send locks of its channels in channel-id order, so two selects cannot deadlock.

## Contradictions and proposed changes

- **`GoCancelled` on close is never observed.** The Contracts say blocking calls "reject with `GoCancelled` when the sandbox closes or is poisoned". No JavaScript runs after either, so nothing can see that rejection. In ajar, `GoCancelled` is what `free()` causes. *Proposed wording:* "reject with `GoCancelled` when their handle is freed; when the sandbox closes or is poisoned they stop and release what they hold." This is in `DECISIONS.md` as a proposal. The code already behaves this way.
- **`Host.Cleanup` is new.** It is an addition to `Host`, like M1's `DefineModule`. gostd needs a synchronous release point that also covers `tryLock`, which never sees a `Host.Go` context. It is marked for review in `DECISIONS.md`.
- **Limits cover only what the sandbox allocates.** The design says handle count, elements and bytes "are charged". ajar charges only sandbox-allocated primitives, because Go owns what is in a granted one. gostd calls are not charged to `limits.Call`, so a worker pool doesn't use up `MaxHostCalls`.

## Open questions

- **Deadlock detection.** A `Call` that awaits a lock its own sandbox holds waits until its deadline. Any pending gostd wait also keeps `Run` from going idle, as any `Host.Go` operation does. The sandbox could report `ErrStalled` when every pending wait is on a sandbox-allocated primitive that only that sandbox's JavaScript can wake. That needs a way for `Host.Go` work to say it can only be woken from inside the sandbox. It is not built.
- **Order of un-awaited operations.** Two `send` calls that are not awaited run as two goroutines, so they may arrive in either order. Awaiting each keeps the order.
- **Declarations for granted primitives.** `gostd.DTS()` declares `ajar:go` only. Declaring `ajar:go/granted` with each grant's element type is left to M3's `ajar types`. The stock CLI grants nothing.

## Environment notes for the next agent

- **Go and Node.** `export PATH=$HOME/.local/go/bin:$HOME/.nvm/versions/node/v24.18.0/bin:$PATH`. Node is needed only for the `tsc` checks.
- **`tsc`.** `internal/tsctest.Find` and `Check` run `npx --yes --package=typescript@7.1.2 -- tsc`, or `$AJAR_TSC`. Both the host demo and gostd's `TestDTSTypeChecks` use them.
- **Repeat runs.** Run `go test -race -p 2 -cpu 1,2,4 -count=30 ./gostd` after any change to gostd's waits or release paths. It takes about 90 seconds.
- **The shim checks, Go trusts.** `shim.js` checks every argument before calling a native. A native that gets the wrong type calls `Value.Int()` or `String()` on it, which can panic and poison the sandbox. Keep the checks in the shim when adding a method.
- **Test helpers.** `gostd/js_test.go` has `newGo(t, opts, script)`, which loads a script with a `prelude.js` that gives `go`, `name(f)` (the class of what `f` throws, or `"ok"`) and `tick()`. `expect` compares each exported function's JSON result.
