# M4 report: examples

M4 is done. Seven examples run as their own programs, import only the standard library and ajar's public packages, and have tests. Granted gostd primitives are now typed by their Go element types. The plan was `docs/M4.md`. Decisions are in `docs/DECISIONS.md`, marked "(M4)". M5 starts from here on `m5-hardening`.

Built and tested with Ekuma v0.6.0 (commit `f1a8b4b`) and go1.27.5 linux/amd64, on branch `m4-examples`, which sits on `m3-source-cli`.

## Demo criteria

```
$ go test -count=1 -v ./examples/
=== RUN   TestExamplesImportOnlyPublicPackages
--- PASS: TestExamplesImportOnlyPublicPackages
=== RUN   TestExamplesRunAsPrograms
    examples_test.go:101: actors: a kept its count of 3 through a poisoned call and its alarm reset it after 306ms; b kept 1
    examples_test.go:101: geo: london to paris is 343.6 km
    examples_test.go:101: handlers: 10 requests served by a pool of 2 sandboxes
    examples_test.go:101: hooks: 4 calls, 2 accepted, 2 rejected
    examples_test.go:101: sharedchan: 3 saves, 3 events received in Go
    examples_test.go:101: tickloop: 1200 ticks, 3 spawns, seed 1
    examples_test.go:101: workerpool: 50 pages crawled by 8 workers, at most 4 fetches at once
--- PASS: TestExamplesRunAsPrograms (3.36s)
ok  	github.com/JayJamieson/ajar/examples	3.444s
```

1. **Each example runs from its own `go run`.** `TestExamplesRunAsPrograms` builds every example with one `go build` and runs each binary. Each exits 0 and prints its summary line last.
2. **Each imports nothing internal.** `TestExamplesImportOnlyPublicPackages` lists the example programs, checks there are exactly the seven expected, and checks every package each one imports against the standard library and ajar's public packages. Adding `_ "github.com/JayJamieson/ajar/internal/bridge"` to `examples/geo` makes it fail. The plan's first wording asked `go list -deps` to show no internal package, which can never hold (see "Changes to the plan").
3. **Each has a test** of its own behaviour, with `leakcheck.Check(t)` first. They are listed per example below.
4. **Granted channels are typed.** `gostd.TestGrantedDTSTypeChecks` and the M3 `cli` demo now reject an `onSave` that sends `{ kind: 7 }` to a granted `Chan[Event]` with `Kind string`. Making the element type `any` again fails both.

`go build ./... && go vet ./... && AJAR_REQUIRE_TSC=1 go test -race -p 2 -count=1 ./...` passes at `cf24074`. `AJAR_REQUIRE_TSC=1 go test -race -p 2 -cpu 1,2,4 -count=3 ./examples/... ./gostd ./host ./cli` passes, which is 9 runs of each test. Each delegate also ran its example's tests at `-cpu 1,2,4 -count=5`.

## The examples

Every example is `examples/<name>/main.go`, with its scripts embedded and read through `source.FS`. `main` calls a function that the test also calls. Run one with `go run ./examples/<name>`.

### tickloop: a deterministic game loop

The design's tick loop. A fake clock, a seeded ChaCha8 source and a `game:world` module whose `spawn` takes `{ kind, x, wave }`. The same seed gives the same run.

```go
sb, err := sandbox.New(sandbox.Config{
    Clock:   clk,                              // clock.NewFake(time.Unix(0, 0))
    Rand:    rand.NewChaCha8([32]byte{seed}),
    Source:  source.FS(scripts),
    Globals: []sandbox.Installer{platform.Core(), w.module()},
})
for tick := 1; tick <= ticks; tick++ {
    clk.Advance(16 * time.Millisecond)
    sb.Call(ctx, "update", json.RawMessage(`{"dt":16}`))
}
```

```
tick  313  5.008s  spawn slime at x=3 (wave 1)
tick  626  10.016s  spawn slime at x=5 (wave 2)
tick  938  15.008s  spawn slime at x=2 (wave 3)
tickloop: 1200 ticks, 3 spawns, seed 1
```

Test: seed 1 spawns exactly that list twice, and seed 2 spawns something else. Flags: `-seed`, `-ticks`.

### actors: Durable-Objects-style actors

One sandbox per object id, a 16-slot Go channel as its mailbox, and one goroutine per object that runs messages one at a time. Each sandbox gets its own `app:storage` module bound to its id, over a `Store` interface (`MemStore` here; a database in real use). An alarm ticker waits on a clock timer for the earliest stored alarm and sends `alarm` to the object. A message that runs past `limits.Call.Deadline` poisons only that object's sandbox. The next message builds a new one, and the count survives because it lives in the store.

```go
out, err := a.sb.Call(a.sys.ctx, m.method, m.args...)
if a.sb.Poisoned() {
    // The object's durable state is in the store, so the next message
    // only has to rebuild the sandbox.
    a.closeSandbox()
}
```

```js
import * as storage from "app:storage";
export async function increment() {
  const n = ((await storage.get({ key: "count" })) ?? 0) + 1;
  await storage.put({ key: "count", value: n });
  return n;
}
```

Tests:
- two ids keep separate counts;
- 40 concurrent increments to one id return 1 to 40, each once;
- `spin()` fails with `ErrDeadline`, and the next message runs in a new sandbox with the count intact while the other id's sandbox is untouched;
- on a fake clock, an alarm set for 5 s has not fired at 4,999 ms and has fired at 5,000 ms;
- `Close` interrupts a spinning object and leaves no goroutines.

Departures from the design's sketch: the rebuild happens when the next message arrives, so a failed rebuild reaches that sender as an error instead of being dropped. The storage function is `remove`, not `delete`, because `host.Module.Func` rejects reserved words as export names. An alarm is taken out of the store before it is delivered, so one queued at `Close` is lost; the code says so.

### handlers: Workers-style request handlers with a pool

A `net/http` handler turns each request into `{ method, url, headers, body }`, calls the script's `fetch`, and writes its `{ status, headers, body }`. A pool of sandboxes in a Go channel serves the calls. The pool is part of the example, as the design's v1 decision says, bound to one `sandbox.Config` and entry, and it replaces a sandbox after `MaxUses` calls (1,000 by default) or any error. The channel holds slots, and an empty slot is rebuilt by the next call that takes it. Only `Pool.Call` is public, so a sandbox cannot be borrowed and not returned.

```go
out, err := s.sb.Call(ctx, fn, args...)
s.uses++
if err != nil || s.uses >= p.MaxUses {
    s.sb.Close()
    *s = slot{}
}
p.idle <- s
```

Tests: 64 concurrent requests on a pool of 4; with `MaxUses` 3 the module-level counter reads 1, 2, 3, 1, 2, 3, 1; a throwing route gets a 500 without the script's message and the next request runs in a fresh sandbox; an infinite loop gets a 500 in about the 200 ms deadline (measured about 220 ms) and later requests succeed; `Close` with requests waiting answers them with 503 and leaves no goroutines. `-listen addr` serves for real.

### hooks: tenant hooks

A `Hooks` registry holds one sandbox per tenant at that tenant's deployed code version. Each sandbox reads code only from `tenants/<tenant>/<version>/` through `source.FS(fs.Sub(...))`, and gets only `platform.Core()` and an `app:shop` module built for that tenant, whose `getOrder` and `getCustomer` see only that tenant's data. Every call has a `limits.Call` deadline. Go decodes the hook's `{ percent, reason }` strictly and validates it before any order gets a discount.

```go
out, err := s.sb.Call(ctx, "discount", args)
if s.sb.Poisoned() {
    s.discard() // the next call builds a fresh sandbox
}
if err != nil {
    return Discount{}, fmt.Errorf("hooks: %s@%s: %w", t, s.version, err)
}
d, err := parseDiscount(out) // DisallowUnknownFields; 0 <= percent <= 50; a reason
```

```
acme@v1     order a-1  $120.00 -> $108.00  10% off: gold customer Ada
globex@v1   order g-1  $50.00, no discount: hooks: globex@v1: sandbox: poisoned: sandbox: deadline exceeded
initech@v1  order i-1  $75.00, no discount: hooks: initech@v1: invalid hook output: percent 80 is outside 0 to 50
acme@v2     order a-1  $120.00 -> $102.00  15% off: gold customer Ada, order over $100
hooks: 4 calls, 2 accepted, 2 rejected
```

Tests: a valid hook uses the host inputs; a looping hook fails with `ErrDeadline` and the next call runs in a new sandbox; a looping tenant does not delay another; 13 bad outputs are rejected and the edge values 0 and 50 accepted; deploying v2 runs new code without touching other tenants, a missing version is refused, and rolling back works; a tenant cannot read another tenant's order through `app:shop` or import its files (`escapes the source root`); `Close` releases everything.

### workerpool, sharedchan and geo: the design's first three examples

- **workerpool.** The design's `crawl` script, byte for byte apart from the SPDX and `@ts-check` lines. Eight JavaScript workers read a `go.chan`, a `go.semaphore(4)` limits fetches, and results go into a `go.map`. Test: 50 URLs, each fetched once, with a peak of 2 to 4 fetches at once. Changing the script to `semaphore(8)` fails it.
- **sharedchan.** Go grants `gostd.NewChan[Event](256)` as `inbox`, the script's `onSave` sends to it, and a Go goroutine reads it with `Recv`. `main` prints the typed declarations, now `Chan<EventInput, Event>`. Tests: 20 awaited saves arrive in order, decoded into `Event`; an `id` that does not decode rejects with `TypeError` and the sandbox stays usable.
- **geo.** The typed `app:geo` binding with a real haversine. `main` prints `geo.DTS()` and a distance. Tests: equator to pole is 10,007.5 km, London to Paris 343.6 km, and the `.d.ts` declares `DistanceArgs`, `Point` and `distance`.

```go
inbox := gostd.NewChan[Event](256)
sb, _ := sandbox.New(sandbox.Config{
    Source:  source.FS(sub),
    Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{Grant: map[string]any{"inbox": inbox}})},
})
go func() {
    for {
        ev, ok := inbox.Recv(context.Background())
        if !ok { break }
        handle(ev)
    }
}()
```

## Granted primitives typed by their Go types

`host`'s `.d.ts` generator moved to `internal/bridge` unchanged (`host`'s output is byte-for-byte the same, checked with `cmp`), and `gostd.GrantedDTS` uses it. An element that crosses as JSON is typed from its Go type, and each named struct is declared once inside `ajar:go/granted`:

```ts
declare module "ajar:go/granted" {
  export interface EventInput { kind: string; id: number | bigint | string; }
  export interface Event { kind: string; id: number | string; }
  export const inbox: import("ajar:go").Chan<EventInput, Event>;
  export const labels: import("ajar:go").Slice<Label>;
  export const byID: import("ajar:go").GoMap<number, EventInput, Event>;
  export const ids: import("ajar:go").Chan<import("ajar:go").In<"int64">, import("ajar:go").Out<"int64">>;
}
```

Elements of the other kinds keep their kind types, and map keys keep the M3 rule. A granted `Chan[any]` is now `Chan<unknown>`, as `host` types `any`, so a script that reads `.value.foo` from one must narrow it first.

## Changes to the plan, and proposals

- **"Imports nothing internal" means direct imports** (Decision (M4)). `go list -deps` of any example lists `internal/bridge`, through `host`, and Ekuma's own internal packages. Three delegates measured this independently. `docs/M4.md` now says what the test checks.
- **`sandbox.Args` does not exist** (Proposed (M4)). The Contracts' "Return values" row promises it. It cannot live in `sandbox` and use the bridge's encoder, because `internal/bridge` imports `sandbox`. The proposal is `host.Args(v ...any) ([]json.RawMessage, error)` with the bridge's number and `Date` rules, and a Contracts row that points at it. Until the owner decides, the examples marshal each argument with `encoding/json`.
- **The tick loop awaits `spawn`** (Decision (M4)). A host call that is not awaited has its context cancelled when the `Call` ends, and its Go side effect can land after `Call` returns. The design's sketch is still valid JavaScript.

## Known gaps found along the way

- **No sentinel for an import that escapes the source root.** It reaches Go as a `ScriptError` named `Error`, so a consumer cannot tell it from other script errors with `errors.Is`.
- **`host.Module.Func` rejects reserved words as export names**, so a `storage.delete` in the Durable Objects style is not possible. A namespace import would allow it in plain ES.
- **A poisoned sandbox logs a warning through `slog.Default()`** when `Config.Log` is nil. That is the documented default, and it shows up on the examples' stderr.
- **The design's `crawl` script fails `tsc --strict`** because `urls` is implicitly `any`. The M3 check adds a JSDoc type to its copy. The example keeps the design's text.
- **`GrantedDTS` panics on a typed nil sync primitive.** This was there before M4. `Install` rejects nil grants, but `GrantedDTS` does not check for them.
- **Two example tests order requests with short sleeps** (handlers' `Close` test and hooks' "does not delay others" test), because no public API reports that a call is running. They passed every repeated run. The hooks test passes without proving anything, rather than failing, if the sleep is too short.

## Commits on `m4-examples`

```
92c2dc5 docs: M4 plan
02b51d8 docs: M4 plan says the examples' tests may use the leak check
a2cf7d7 examples: tickloop, a deterministic game loop on a fake clock and a seeded random source
ea06bea bridge: host's .d.ts type generator moves here so gostd can use it
ec35936 gostd: GrantedDTS types JSON elements from their Go types
25d223c docs: decision on typing granted elements by their Go types
7a32fd7 examples: workerpool, the design's crawler with eight JS workers and a semaphore of four
176bcb3 examples: sharedchan, a Go-owned channel granted to a sandbox and read by a Go goroutine
aae9372 examples: geo, a typed host binding and the .d.ts generated from its Go types
015799c examples: actors, one sandbox per object id with a mailbox, a storage module over the consumer's store and an alarm ticker
f3534e1 examples: handlers, Workers-style fetch handlers served by a sandbox pool that replaces a sandbox after N calls or any error
c3ccd60 examples: handlers tests for concurrent requests, replacement after the call limit, an error and a deadline, and Close with waiting requests
ca9b8a6 examples: hooks, a sandbox per tenant code version with a deadline and Go-side validation of the result
061b4e5 docs: M4 decisions on example imports, sandbox.Args and the awaited spawn
cf24074 examples: one test builds and runs every example and checks it imports only public packages
0a92bf4 docs: M4 report
```

## Open questions for the owner

- Accept `host.Args` in place of `sandbox.Args`, or drop the helper from the Contracts?
- Should the import-escape error get a sentinel, such as `source.ErrEscapes`, so hooks-style consumers can tell it apart?
- Should `crawl.js` gain `/** @param {string[]} urls */` so it passes strict `tsc`, at the cost of differing from the design's text?
