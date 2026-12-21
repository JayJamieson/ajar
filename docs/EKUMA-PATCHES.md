# Ekuma patch proposal

The design lists "optional Ekuma patches" for M5. `CLAUDE.md` allows stock Ekuma only, so ajar applies none of them, and this document proposes them instead. Each item names an Ekuma change ajar would want, the problem it solves, the evidence, and what ajar does without it. The owner decides which ones to raise. Every item is a request to upstream Ekuma, because ajar never carries a patch.

Ekuma v0.6.0 (commit `f1a8b4b`), go1.27.5 linux/amd64, `GOMAXPROCS=2` on an 8-core machine. Source paths are relative to the root of the Ekuma module. The measurements ran in scratch modules under `/tmp/ekuma-patches`, which are not committed. "How the numbers were taken" lists them.

## Summary

| # | Change | What it fixes for ajar | Priority |
| --- | --- | --- | --- |
| 1 | Per-VM stack and size ceilings | One script can take 512 MiB of value stack, a 4 GiB buffer or a 1 GiB string before any ajar limit acts | High |
| 2 | Per-VM allocation accounting | No in-process memory limit. Ekuma's existing poll points see between 0 and 100% of what a script allocates | Medium |
| 3 | The static imports of a parsed module | A remote module fetch runs on the VM's goroutine and stalls its timers | Medium |
| 4 | A per-VM `Intl` switch | Importing `platform/intl` changes every sandbox's output and ties it to `LANG` | Low |
| 5 | Bulk conversion from JavaScript to Go | The JavaScript half of the bridge, about a tenth of a host call. `OwnKeys` alone would not make it cheaper | Low |
| 6 | Marking a promise handled from Go | The sandbox filters its own promises out of rejection reports | Low |
| 7 | Holding weak targets for replay | `WeakRef` and `FinalizationRegistry` follow Go's garbage collector, so a replay can diverge | Low |
| 8 | A stop that leaves the VM usable | A deadline costs a 1.4 ms rebuild and the module's state | Low |

Three candidates were dropped after reading the source and measuring. They are an interrupt API, `HostData` through a `Proxy`, and a deterministic step budget. "Considered and dropped" explains each.

Ekuma's own README lists the gaps behind items 1 and 2 and the `OwnKeys` part of item 5. Its "Missing" section names "property descriptors, and listing the keys of an object" and "limits on stack depth or memory, and statistics of the memory that a VM uses", some of which "the engine has and only the tests use" (README.md:218-224). The README also says "The Go API is unstable" (README.md:6), so additions before v1 are expected.

## 1. Per-VM stack and size ceilings

**Problem.** Ekuma's ceilings are compile-time constants or process-wide settings, and they are far above what a host can give one sandbox.

- The value stack grows to `limits.DefaultMaxStackSlots`, which is 2^25 slots on 64-bit (`internal/limits/limits.go:12-13`). A slot is a 16-byte `heap.Value` (`internal/runtime/internal/heap/value.go:61-73`), so one VM can hold 512 MiB of stack. Each VM already has its own `maxStackSlots` field (`internal/runtime/engine/agent.go:315-316`), but only a test helper sets it (`internal/runtime/engine/export_test.go:948-950`).
- Call depth is the constant `maxFrames = 10000` (`internal/runtime/engine/frame.go:111-112`).
- An `ArrayBuffer` can be 2^32−1 bytes and a string 2^30−1 bytes (`internal/limits/limits.go:15-19`). The dense-array limit is a process-wide atomic that only tests change (`internal/runtime/internal/heap/arraybuilder.go:67-76`, `export_test.go:428-432`).

Going past the stack, buffer or string ceiling throws a catchable `RangeError`, and the VM stays usable. A stock test (`TestCapsThrowAndKeepVM`) got `RangeError` from `new ArrayBuffer(2 ** 33)`, `"x".repeat(2 ** 30)` and unbounded recursion, then evaluated `1 + 1` in the same VM. That is the behaviour ajar wants, at a ceiling the host chooses.

**Proposed API.**

```go
// Limits lowers a VM's ceilings. A zero field keeps the default.
type Limits struct {
	StackSlots  int   // value-stack slots of 16 bytes
	BufferBytes int64 // largest ArrayBuffer or SharedArrayBuffer
	StringBytes int   // largest string
	ArrayLength int64 // largest dense array
}

// SetLimits sets vm's ceilings. A value above the default is an error.
// Going past a ceiling throws RangeError, as the defaults do.
func (vm *VM) SetLimits(l Limits) error
```

`StackSlots` and `BufferBytes` are small changes. The stack field exists, and the buffer limit is read in 3 places, one of them `checkBufferLength` (`internal/runtime/engine/binary.go:151-156`). `StringBytes` is larger, because `MaxStringLength` is read on 169 lines in 34 files. A first pull request could leave it out.

**Evidence.** In a stock test (`TestStackMemory`), a non-tail recursion whose frame has 4,000 `let` bindings reached depth 8,000 and threw `RangeError` at 9,000. On the way it allocated 1,035 MiB, and the Go heap reserved 512 to 768 MiB more than before. With 1,000 bindings per frame, depth 9,000 allocated 516 MiB. The stack is freed when the call returns (1 MiB live afterwards), so this is a peak that every other sandbox in the process has to absorb. A single `new Uint8Array(2 ** 28)` allocated 256 MiB after one poll (item 2's table). `docs/M5.md` records that a heap watchdog inside the child misses single large allocations like this one.

**Upstream or patch.** Upstream. The README's "Missing" list names "limits on stack depth or memory" (README.md:224), and the per-VM stack field is already there. A ceiling that throws `RangeError` needs no new polling, which matters to Ekuma's rules on polling (AGENTS.md:36-39).

**Without it.** `limits.Call` bounds time, host calls and bridge bytes, and `gostd.Limits` bounds Go handles. Nothing bounds the stack or a single allocation in-process. The M5 `proc` helper gives a child process a hard ceiling with `RLIMIT_DATA`, and the whole child dies when a script crosses it. ajar cannot emulate these ceilings in JavaScript, because the allocation happens inside the built-in.

**Priority.** High. It is the smallest change on this list that removes an in-process failure mode, and Ekuma's README already asks for it.

## 2. Per-VM allocation accounting

**Problem.** In one process, ajar cannot tell how much memory a sandbox uses, or stop one sandbox from using too much. Go has no per-VM heap. The M5 plan answers with one child process per sandbox. Its measurements put a child at 6 ms to start and 11 MiB, and a `Call` at 86 µs against 19 µs in-process (`docs/M5.md`).

Ekuma already sees large allocations before they happen. `poll.MakeSlice`, `MakeSliceCap` and `MakeMap` poll before they reserve more than 64 KiB (`internal/poll/poll.go:49-111`). `NewArrayBufferObject` polls before a buffer larger than 1 MiB (`internal/runtime/engine/binary.go:162-167`). `poll.Poller.Poll` takes no size, so a host cannot use these points to account for memory.

**Proposed API.** Two steps. The first is much smaller than the second.

```go
// SetAllocationHook calls f before each allocation of more than 64 KiB that
// JavaScript in vm makes, with its size in bytes. If f returns an error, the
// allocation throws RangeError where Ekuma already throws one for a size
// limit, and otherwise stops the call as a cancelled context does.
func (vm *VM) SetAllocationHook(f func(bytes int64) error)

// MemoryStats reports what vm has allocated, by kind, since it was created.
func (vm *VM) MemoryStats() MemoryStats
```

**Evidence.** A scratch copy of Ekuma (`/tmp/ekuma-patches/ekuma`) counts the bytes that pass through those points, to show what the hook would see. Measured with `TestProtoAllocCoverage`, one run per script.

| Script | Allocated | Seen at the large-allocation points | Polls | Largest allocation between two polls |
| --- | --- | --- | --- | --- |
| `a.push({ i })`, 2,000,000 times | 253 MiB | 156 MiB (62%) | 40 | 32 MiB |
| `a.push(new Array(100).fill(i))`, 20,000 times | 54 MiB | none | 0 | 54 MiB |
| `m.set(i, { i })` on a `Map`, 1,000,000 times | 114 MiB | none in bytes, and `BeforeAlloc` was told of 4,063,232 entries | 36 | 39 MiB |
| `s += "ab" + i`, 1,000,000 times | 68 MiB | none | 17 | 12 MiB |
| A string doubled 27 times | 256 MiB | none | 374 | 128 MiB |
| `JSON.parse(JSON.stringify(...))` of 200,000 objects | 88 MiB | 35 MiB (41%) | 201,095 | 6 MiB |
| `new Array(1e7).fill(0)` | 101 MiB | 101 MiB (100%) | 172 | 38 MiB |
| `new Uint8Array(2 ** 28)` | 256 MiB | 256 MiB (100%) | 1 | 256 MiB |

A hook at today's points catches the single large allocations that a watchdog misses. It sees nothing of small objects and strings. An exact budget needs counting in the object, string and shape allocators. Go's garbage collector does not say which VM owned what it frees, so live bytes per VM are out of reach. Bytes allocated per VM are not.

**Upstream or patch.** Upstream, as a feature request first. The README's "Missing" list names "statistics of the memory that a VM uses" (README.md:224). The README also says to run untrusted scripts "in a separate process with operating-system resource limits" (README.md:167-168), which is what `proc` does. Counting every allocation touches the interpreter's hot path, so Ekuma would want its own benchmarks first. The hook alone touches only paths that already poll.

**Without it.** The M5 child process is the hard ceiling. In-process sandboxes have none.

**Priority.** Medium. The child process covers untrusted code. The hook would let an in-process sandbox refuse the largest allocations, and let a child fail one call with an error before the kernel kills it.

## 3. The static imports of a parsed module

**Problem.** `VM.SetModuleLoader` is synchronous (`module.go:86-107`, README.md:125). ajar's loader calls `Source.Open` on the sandbox's owner goroutine (`sandbox/modules.go:64-95`). For `source.S3` that is a network round trip, and while it runs no timer fires and no queued call is served. `CLAUDE.md` says never to block the VM goroutine, and a remote source breaks that rule today.

`TestSlowImportBlocksTimers` (`/tmp/ekuma-patches/ajarx`, 3 runs) shows it. A 5 ms `setInterval` fired at about 5, 11, 16 and 20 ms. Then `import("./slow.js")`, from a source whose `Open` takes 60 ms, ran from about 22 to 83 ms. The interval did not fire again until 83 ms. All 3 runs had the same 63 ms gap.

ajar could fetch and parse the whole static import graph on other goroutines before it binds the modules, because `ParseUnboundModule` needs no VM. It cannot find the graph without a JavaScript parser, because Ekuma does not expose a module's imports. The engine keeps them as `bytecode.Module.Requests`, the module's [[RequestedModules]] in source order (`internal/bytecode/bytecode.go:480-481`).

**Proposed API.**

```go
// ImportRequest is one static import or re-export of a parsed module.
type ImportRequest struct {
	Specifier  string
	Attributes map[string]string
}

// Requests returns u's [[RequestedModules]] in source order, without duplicates.
func (u *UnboundModule) Requests() []ImportRequest
```

An asynchronous loader, which lets the host finish a load later as the specification's `FinishLoadingImportedModule` does, would also cover dynamic `import()`. It is a larger change, and the README presents the synchronous loader as the design (README.md:125).

**Upstream or patch.** Upstream. It exposes data the parser already keeps, with no new behaviour.

**Without it.** A remote source blocks the owner goroutine for each fetch. The consumer can bundle with the design's esbuild flags, so only one module is fetched, and wrap the source in a cache. ajar could move the entry module's fetch and parse off the owner goroutine now, before `Load` binds it. Imports and dynamic `import()` would still block.

**Priority.** Medium. The change is small, and it is the only item here that bears on one of ajar's own rules.

## 4. A per-VM `Intl` switch

**Problem.** Importing `ekuma/intl` enables `Intl` and the locale-aware methods in every VM in the program (README.md:143-144). The owner accepted that in M1 for `Intl` itself. The effect is wider than that. A VM that never installs `platform/intl` also changes its output, and the output then follows the host's `LANG`.

Two programs that differ only in the import (`/tmp/ekuma-patches/stock/cmd`) printed these results. The columns are `typeof Intl`, `(1234567.891).toLocaleString()`, a sort of `["z", "ä", "a"]` by `localeCompare`, and `"I".toLocaleLowerCase()`.

| Program | `LANG` | Output |
| --- | --- | --- |
| Without the import | any of `C`, `en_US`, `de_DE`, `tr_TR` | `undefined`, `1234567.891`, `azä`, `i` |
| With the import | `C` or `en_US.UTF-8` | `object`, `1,234,567.891`, `aäz`, `i` |
| With the import | `de_DE.UTF-8` | `object`, `1.234.567,891`, `aäz`, `i` |
| With the import | `tr_TR.UTF-8` | `object`, `1.234.567,891`, `aäz`, `ı` |

The binary grows from 13.8 MB to 22.9 MB. An idle VM costs the same in both programs, about 13.7 KB, because `Intl` is built lazily.

The switch is small in the source. The hooks are process-wide (`internal/builtin/builtin.go:172-178`), but each VM copies them when it installs its built-ins (`internal/builtin/builtin.go:280-283`, `internal/runtime/engine/agent.go:450-453`). A VM that copied empty hooks would have no `Intl`.

**Proposed API.**

```go
// DisableIntl makes vm behave as if package intl were not imported.
// Call it before any other method of vm.
func (vm *VM) DisableIntl()
```

**Upstream or patch.** Upstream. It is additive, and the per-VM copy is already in place.

**Without it.** ajar can remove the `LANG` dependence with no Ekuma change. The sandbox can call `VM.SetLocale` with a fixed locale on every VM (`vm.go:902-919`), which has no effect when `Intl` is absent. Doing the same with `VM.SetTimeZone` would also remove a cause of replay divergence that the M5 design lists, `Date`'s local time on a machine in another time zone. What ajar cannot do is hide `Intl` and the locale-aware methods from one sandbox while another uses them.

**Priority.** Low. The owner has accepted the program-wide switch, and the `LANG` dependence has a fix inside ajar.

## 5. Bulk conversion from JavaScript to Go

**Problem.** The design calls a patch that makes `OwnKeys` and `DefineAccessor` public "the upgrade path for the JSON bridge", and says the engine has both. It does, as `ExecutionContext.OwnKeys` (`internal/runtime/engine/props.go:1144`), `DefineOwnProperty` (`props.go:1374`) and `RealmPart.DefineAccessor` (`internal/runtime/internal/heap/property.go:142`). The premise of the upgrade is that walking a value from Go costs less than JSON. Measured, it does not.

**Evidence.** A host function receives an object from a JavaScript loop and decodes it in Go (`/tmp/ekuma-patches/bridge`). The scratch Ekuma copy adds two methods for measurement only, `Value.OwnKeys` and `Value.Export`. `TestSameResult` checks that every path produces the same Go value. The table gives the median of 6 runs and the range, per call.

| Path | Small, 69 bytes of JSON | Medium, 1,101 bytes |
| --- | --- | --- |
| Host call with no decoding | 0.11 µs | 0.11 µs |
| ajar's encoder, then `json/v2` into a struct (today) | 6.8 µs (6.2 to 7.3) | 83 µs (81 to 89) |
| Plain `JSON.stringify`, then `json/v2` into a struct | 4.2 µs (3.9 to 4.6) | 49 µs (44 to 51) |
| `Value.Get` for each known field (stock) | 2.1 µs (2.0 to 2.2) | 51 µs (48 to 55) |
| A walk with `Object.keys` and `Value.Get` (stock) | 9.5 µs (9.0 to 10.5) | 139 µs (127 to 206) |
| A walk with the `OwnKeys` prototype and `Value.Get` | 6.5 µs (6.0 to 6.8) | 107 µs (101 to 110) |
| The `Export` prototype, one call into the engine | 2.1 µs (2.1 to 2.3) | 31 µs (29 to 33) |

Each `Value.Get` costs 310 to 340 ns. A CPU profile puts 85% of the time in `Value.Get`. About half of that is entering and leaving the engine (`VM.run`, `checkInterrupt`, `protect`). The other half is the lookup, in which interning the Go string as a property key (`QueryKey`) takes 19% of the total. A walk built on `OwnKeys` still pays all of that for every property, so it is no faster than JSON. Converting the whole value inside one call, as the `Export` prototype does, is about 3 times faster. For the small value it takes 2.1 µs against 6.8 µs for ajar's path. For the medium value it takes 31 µs against 108 µs (94 to 199) for ajar's encoder decoded into `any`, which is the same Go result. Decoding the exported tree into a struct is extra, and going through `json/v2` for it gave 6.9 µs and 80 µs, an upper bound.

That gain is small next to a whole host call. In ajar (`BenchmarkHostCall`, 5 runs), an awaited host call costs 47 µs (46 to 50), against 0.6 µs for the same loop awaiting a resolved promise. The JavaScript half of the bridge is about 5 µs of that, which is the table's 6.8 µs less 1.7 µs of Go decoding. A profile of the host call puts 27% of its CPU in ajar's own `bridge.Unmarshal` ("Changes ajar can make itself" has the breakdown).

**Proposed API.**

```go
// Export converts v to Go values in one call into the engine. An object
// becomes a map[string]any of its own enumerable string keys, an array a
// []any, a number a float64, and null and undefined nil. Strings and
// booleans keep their Go types. It is the inverse of ValueOf for the types
// ValueOf accepts.
func (v Value) Export(ctx context.Context) (any, error)
```

The bridge's rules for `BigInt`, `Date`, typed arrays, `Map` and `Set` would need options on `Export` or a pass over its result in Go. A public `OwnKeys` and a property-descriptor API still belong upstream as the README's own "Missing" item. ajar has no measured need for them, though. Its global shims run once per sandbox, inside the 1.4 ms rebuild that item 8 measures.

**Upstream or patch.** Upstream, if ajar ever needs it.

**Without it.** The JSON bridge stays. It is simple, it has one encoding contract for both directions, and its JavaScript half costs about a tenth of a host call.

**Priority.** Low.

## 6. Marking a promise handled from Go

**Problem.** `Value.PromiseState` "does not mark a rejected promise as handled" (`value.go:492-495`). Ekuma reports each unhandled rejection once, at the end of the outermost call, and a handler added later does not withdraw the report (`vm.go:1003-1008`). So when ajar awaits a `Call`'s promise from Go, Ekuma reports the rejection as unhandled. In a stock test (`TestUnhandledRejectionOfAwaitedPromise`), a rejected async function's promise read with `PromiseState` was reported once. Attaching a `catch` handler from Go afterwards left the count at 1.

**Proposed API.**

```go
// MarkHandled marks the promise v as handled, as attaching a rejection
// handler does, without running JavaScript.
func (v Value) MarkHandled()
```

**Upstream or patch.** Upstream. The engine keeps the flag already (`isHandled`, `internal/runtime/engine/promise.go:26`).

**Without it.** The sandbox keeps the promises it awaits in `s.awaiting` and drops their reports (`sandbox/eventloop.go:295-300` and `341-366`). This works, and it costs a short list compare per report.

**Priority.** Low.

## 7. Holding weak targets for replay

**Problem.** `WeakRef.prototype.deref` reads a Go `weak.Pointer` (`internal/runtime/internal/heap/weakref.go:25-35`), and `FinalizationRegistry` uses `runtime.AddCleanup` (`internal/runtime/engine/weak.go:280-331`). Both follow Go's garbage collector. Record and replay cannot journal them, so the M5 design lists them as a source of divergence. In a stock test (`TestWeakRefFollowsGoGC`), the same two calls logged `[alive]` with no collection between them, and `[collected, finalized o]` after `runtime.GC()`.

**Proposed API.**

```go
// SetHoldWeakTargets keeps the targets of WeakRef and FinalizationRegistry
// alive for as long as vm, so no WeakRef empties and no cleanup callback runs.
func (vm *VM) SetHoldWeakTargets(hold bool)
```

ECMA-262 does not require an engine ever to collect a weak target, so the setting keeps Ekuma conformant.

**Upstream or patch.** Upstream, as a determinism setting next to `SetClock` and `SetRandomSource`.

**Without it.** A journaled sandbox can replace `WeakRef` and `FinalizationRegistry` with JavaScript classes that hold their targets and never call back. That is an ajar change, and its cost is memory a script meant to release.

**Priority.** Low.

## 8. A stop that leaves the VM usable

**Problem.** A context that stops JavaScript makes the VM unusable (`vm.go:827-838`). That is one of Ekuma's core rules (AGENTS.md:40-41). ajar poisons the sandbox, and the consumer rebuilds it and loses module-level state. In ajar (`BenchmarkRebuild`, 5 runs), a new sandbox with `platform.Core` and one host module, its `Load`, one `Call` and `Close` take 1.39 ms (1.28 to 1.64) and allocate 623 KB. A `Call` on a warm sandbox takes 12.2 µs (11.7 to 12.5).

Ekuma stops a call at an arbitrary poll, which can be inside a built-in that is halfway through changing an object. A recoverable stop would have to unwind only where the heap is consistent, as V8's `TerminateExecution` does.

**Proposed API.** None. This is a question to ask upstream, not a method to propose.

**Upstream or patch.** Upstream only, and unlikely, because it reverses a stated core rule.

**Without it.** Poison and replace, as the design decided. A deadline is already a failure, and 1.4 ms is small next to most deadlines.

**Priority.** Low.

## Considered and dropped

- **An interrupt API.** Ekuma already turns a cancelled context into an interrupt from any goroutine, with the context's cause as the error. It arms `context.AfterFunc` for each call (`vm.go:740-754`), and `interruptRequests.request` "may be called from any goroutine" (`vm.go:95-108`). After every host callback, the clock and the random source included, it checks every active context (`vm.go:791-800` and `848-859`). In a stock test (`TestStopAfterHostCallback`), cancelling the call's context inside a `Func`, the clock or the random source let no more JavaScript run. No host call followed the cancel in any of the three. From another goroutine (`TestStopLatencyFromAnotherGoroutine`, 20 runs each), a `for (;;) {}` loop stopped a median 33 µs after the cancel, 46 µs at most. An allocating loop stopped in 53 µs, 0.94 ms at most. Sorting 10 million elements with a JavaScript comparator stopped in 0.52 ms, 13.6 ms at most. The M5 design names a risk of a window between a cancel and the stop. The window does not arise when replay cancels inside the callback that reads the journal, so `VM.Interrupt` adds nothing ajar needs.
- **`SetHostData` through a `Proxy`.** Host data lives on the object (`value.go:279-301`), and a `Proxy` is another object, as it is for the internal slots of built-ins such as `Map`. gostd's `indexed` shim binds methods to the target and works on stock Ekuma (`gostd/shim.js:236-265`).
- **A deterministic step budget.** The test-only `MeasureVMPoll` stops a VM on its nth poll (`export_test.go:363-368`). Interpreted code does not poll, though. A backward jump only reads the interrupt flag (`internal/runtime/engine/interp.go:923-927`). In the scratch copy (`TestProtoPollBudgetDeterministic`), a `for (;;)` loop and an allocating loop each counted 1 poll in 2 s, and a budget of 300 polls never fired. A loop of built-ins stopped at the same point in 6 of 6 runs, across `GOMAXPROCS` 1, 2 and 4 and with garbage-collector noise, but the VM was unusable afterwards. A real budget needs a new counter on the interpreter's hot path, and replay already ends a deadline-stopped call without one.

## Changes ajar can make itself

These came out of the measurements, and none needs Ekuma.

- Fetch and parse the entry module off the owner goroutine before `Load` binds it (item 3).
- Set a fixed locale and time zone on every VM, so that output does not follow `LANG` or `time.Local` (item 4).
- Make the Go half of the bridge cheaper, because inside a host call it costs more than the JavaScript half. Decoding the small argument with `json/v2` takes 1.7 µs (1.3 to 2.0). A catch-all unmarshaler like `bridge.Unmarshal`'s raises that to 3.7 µs (3.2 to 3.9). On a new goroutine, which is where a host call decodes its argument, it takes 15.5 µs (13.8 to 16.1), against 7.7 µs (7.1 to 8.5) without the unmarshaler. The host-call profile shows goroutine stack growth there.
- In a journaled sandbox, replace `WeakRef` and `FinalizationRegistry` (item 7).

## Recommendation

Raise item 1 first, starting with `StackSlots` and `BufferBytes`. It is the smallest change on the list, Ekuma's README already asks for it, and it closes the largest in-process exposure measured here, 512 MiB of stack from one recursion. Raise item 3 next. It exposes data the parser already keeps, and it lets ajar stop blocking the VM goroutine on remote sources. Open item 2 as a discussion issue with the allocation table above, and let Ekuma choose between a hook and full accounting. Hold items 4 to 8 until a consumer needs them.

## How the numbers were taken

The scratch modules are in `/tmp/ekuma-patches`, outside the repository.

- `stock` uses stock Ekuma v0.6.0. It holds `TestStopAfterHostCallback`, `TestStopLatencyFromAnotherGoroutine`, `TestStackMemory`, `TestWeakRefFollowsGoGC`, `TestUnhandledRejectionOfAwaitedPromise`, `TestCapsThrowAndKeepVM`, and the `cmd/nointl` and `cmd/withintl` programs.
- `ekuma` is a copy of Ekuma v0.6.0 with measurement code only. `zz_proto_ownkeys.go` adds the `Value.OwnKeys` and `Value.Export` prototypes. Counters in `internal/poll/poll.go` and `internal/runtime/engine/binary.go` record large allocations. `zz_proto_measure_test.go` holds `TestProtoAllocCoverage`, `TestProtoPollRate` and `TestProtoPollBudgetDeterministic`, which use Ekuma's test-only helpers.
- `bridge` uses the copy through a `replace` directive. `BenchmarkSmall` and `BenchmarkMedium` compare the decoding paths, and `BenchmarkGoDecodeOnly` and `BenchmarkGoDecodeCatchAll` time the Go half alone.
- `ajarx` uses this repository through a `replace` directive. It holds `BenchmarkRebuild`, `BenchmarkWarmCall`, `BenchmarkHostCall`, `BenchmarkAwaitOnly` and `TestSlowImportBlocksTimers`.

Every run used `GOMAXPROCS=2`, with a load average between 0.7 and 1.5 on 8 cores. Benchmarks ran 5 or 6 times, and the tables give the median and range. The variants of one benchmark ran in sequence, not interleaved. The limiter named for the bridge comes from a CPU profile of `BenchmarkSmall/get-known-fields`, and the host-call breakdown from a profile of `BenchmarkHostCall`. The allocation table is one run per script, and its byte counts come from Go's `runtime/metrics`, which count the whole process.
