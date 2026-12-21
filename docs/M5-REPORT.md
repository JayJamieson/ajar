# M5 report: hardening

M5 adds two things. `proc` runs a sandbox in a child process with a hard memory ceiling. Record and replay in `sandbox` records a run and repeats it exactly. Ekuma stays stock, so the patches the design lists are a proposal in `docs/EKUMA-PATCHES.md`, and none is applied. A separate reviewer tried to break each piece and committed a failing test per finding. A fixer took those tests as its gate. Eighteen findings were fixed in code and two were documented as limits. Five review tests were edited along the way (listed under Adversarial reviews).

Measurements are on linux/amd64, go1.27.5, 2 cores, Ekuma v0.6.0 at f1a8b4b.

## Demo criteria

Both pass under `-race`. `proc` tests ran inside `systemd-run --user --scope -p MemoryMax=4G`.

**1. A memory-hungry script is killed without affecting other sandboxes** (`proc/demo_test.go`, `TestDemoHungryChildIsKilled`). A child with a 256 MiB limit runs `for (;;) a.push(new Array(1e6).fill(1))`. A second child and an in-process sandbox serve calls in a loop the whole time.

Normal build:
```
hungry: sandbox: poisoned: proc: memory limit exceeded: child process exit status 2: fatal error: runtime: out of memory, after 298.501945ms
meanwhile the other child served 3185 calls (764 after the kill) and the in-process sandbox 28115 (6341 after); 0 and 0 failed; the parent's heap grew by 124 KiB
--- PASS: TestDemoHungryChildIsKilled (0.45s)
```

Race build:
```
hungry: sandbox: poisoned: proc: memory limit exceeded: child process exit status 66: ==2317976==ERROR: ThreadSanitizer failed to allocate 0x2000000 (33554432) bytes at address 306002000000 (errno: 12), after 416.100474ms
meanwhile the other child served 1017 calls (172 after the kill) and the in-process sandbox 3436 (548 after); 0 and 0 failed; the parent's heap grew by -54 KiB
--- PASS: TestDemoHungryChildIsKilled (0.95s)
```

The test also checks four more things:
- The hungry error matches `proc.ErrMemoryLimit`, `proc.ErrExited` and `sandbox.ErrPoisoned`.
- A later call returns the same error.
- A replacement child works.
- No goroutine or child process outlives `Close`.

**2. A recorded run replays identically** (`sandbox/replay_demo_test.go`, `TestDemoRecordedRunReplaysIdentically`).
- The run uses the real clock, `crypto/rand`, and a host function that returns a counter and `time.Now()` after a random delay of up to 2 ms.
- It includes a `Promise.race` between a timer and that host call.
- It includes a `Call` served while `Run` drives timers, and a call ended by its deadline.
- In the replay, tick's Go work fails the test if it runs. Replay still calls the host function itself, but never runs the work it passes to `Host.Go`.
```
journal: 102 lines, 6371 bytes; tick ran 11 times
log lines, identical in both runs (9)
replayed Call step -> {"label":"a","calls":1,...,"winner":"timer","n":2,"at":"2026-12-21T21:44:28.411454642+13:00"}
replayed Call step -> {"label":"during run","calls":4,...,"winner":"timer","n":10,...}
replayed Run  ->
replayed Call spin ->  sandbox: poisoned: sandbox: deadline exceeded
edited op at line 93: sandbox: replay diverged at journal line 94 (request 6): journal has {"k":"effect","name":"console.info","data":"bg 3 11 ..."}; replay reported effect console.info "bg 3 4242 ..."
--- PASS: TestDemoRecordedRunReplaysIdentically (0.14s)
```
Changing one host result in the journal, from 11 to 4242, is caught at the first effect that shows it.

## `proc`: a sandbox in a child process

`proc.New` re-runs the consumer's own binary. That binary must call `proc.Main` first in `main` or `TestMain`. In a child, Main builds the sandbox with the consumer's Builder and serves the parent. Anywhere else it returns at once. `New` returns a `sandbox.Sandbox`, so moving a sandbox into a child is one line.

```go
func main() {
	proc.Main(func(params json.RawMessage) (sandbox.Config, error) {
		var p struct{ Tenant, Version string }
		if err := json.Unmarshal(params, &p); err != nil {
			return sandbox.Config{}, err
		}
		return sandbox.Config{
			Source:  source.Dir(filepath.Join("hooks", p.Tenant, p.Version)),
			Globals: []sandbox.Installer{platform.Core(), inputs},
			Limits:  limits.Call{Deadline: time.Second},
		}, nil
	})
	sb, err := proc.New(ctx, proc.Options{
		Params:      json.RawMessage(`{"Tenant":"acme","Version":"v7"}`),
		MemoryLimit: 256 << 20,
	})
	// sb.Load, sb.Call and sb.Run as in-process.
}
```

API:
- `func Main(build Builder)`
- `type Builder func(params json.RawMessage) (sandbox.Config, error)`
- `func New(ctx context.Context, opts Options) (sandbox.Sandbox, error)`
- `type Options struct { Params json.RawMessage; Name string; MemoryLimit int64; Grace time.Duration; Log *slog.Logger; Stderr io.Writer; Path string }`
- `ErrExited` and `ErrMemoryLimit`

How it works:
- **The hard limit.** It is `RLIMIT_DATA` at the child's start-up VmData plus `MemoryLimit`. The child sets it on itself before it reads Params or runs the Builder. `debug.SetMemoryLimit` only paces the GC. Alone, at 256 MiB, it let the heap pass 1 GiB in 1.5 s (measured).
- **The wire.** Requests and replies use fds 3 and 4, both close-on-exec. A frame is two lengths, then JSON, then a raw payload, capped at 64 MiB. Arguments and results cross byte for byte, and a result costs the parent one copy.
- **Classifying a death.** Only fd 2 decides how a child died. `Main` sends `os.Stderr` and `log` to a dup of stdout and leaves fd 2 to the runtime, so a script reaching the console or a logger can neither forge a fatal line nor hide one. Go code that kept `os.Stderr` from before `Main`, such as a logger built at package init, still can; `Options.Stderr` says so.
- **Kills.** A `Load` or `Call` left unanswered `Grace` after its context or `Limits.Deadline` ends is killed. `Run` is never killed. A call made while `Run` is in flight is killed only for its context.
- **Detecting death.** The parent learns of a child's death from wait(2), not from end of file. A child that sends no hello within 3 s is killed. A child ends when its parent dies, even while its Builder hangs.

Costs, measured:
- Start takes 9 to 17 ms.
- A child holds about 16 MiB.
- A `Call` takes 134 to 182 µs, against 22 to 26 µs in-process.
- Under `-race`, ThreadSanitizer's shadow memory counts against the limit. Start-up VmData is 426 MiB, so a script gets about a third of `MemoryLimit` as heap.

## Record and replay

```go
var journal bytes.Buffer
sb, err := sandbox.New(sandbox.Config{Source: src, Globals: gs, Journal: &journal})
// sb.Load, sb.Call, sb.Run as usual.
if err := sb.Close(); err != nil { /* the journal is incomplete, or its writer failed */ }

outcomes, err := sandbox.Replay(ctx, sandbox.Config{Source: src, Globals: gs}, &journal)
var d *sandbox.Divergence
if errors.As(err, &d) { /* d.Line, d.Request, d.Want, d.Got */ }
```

API:
- `Config.Journal io.Writer`
- `func Replay(ctx, cfg, journal io.Reader) ([]Outcome, error)`
- `type Outcome struct { Method, Name string; Args []json.RawMessage; Result json.RawMessage; Err error }`
- `type Divergence struct { Line, Request int; Want, Got string }`
- `Host.Effect(name, data string)`
- `Host.Unreplayable(reason string)`

How it works:
- **What is recorded.** The owner goroutine is the only place that sees which of the timers, Go completions and queued requests runs next. So the journal records that goroutine's decisions:
  - every clock and random read
  - every Go result, and when it settled
  - idles and wakes
  - how each request ended
  - effects
- **Replay.** It repeats the run on a new sandbox's owner goroutine and never runs Go work. Host functions are called, but the work they pass to `Host.Go` is not, and the recorded results settle their promises where they settled when recorded. A native that acts synchronously, without `Host.Go`, repeats its action in a replay. The journal is read on a goroutine of its own, so a reader that blocks cannot hold the VM.
- **Effects.** `platform.Console` reports console lines as effects, `host` reports each host call and its argument, and uncaught errors are reported too. A replay that logs or calls something different diverges.
- **The journal writer.** A goroutine of its own writes the journal, so a slow writer never blocks the VM. It falls back to marking the journal incomplete: past a 64 MiB backlog, or after 500 ms without progress at `Close`. A writer `Close` gives up on is then unblocked with a past write deadline or `Close` if it has either, so its goroutine ends before `Close` returns.
- **Zone and locale.** The header records the host's time zone and locale, and the replay sets both on its VM.
- **Unreplayable installers.** gostd calls `Host.Unreplayable`, because its synchronous natives read Go-side state its goroutines change. A journaled sandbox refuses it, however deeply it is nested.

Costs, measured with `BenchmarkCall` at `-cpu 2` (median ns):

| Case | No journal | Journal |
|---|---|---|
| pure function | 18,125 | 23,140 |
| clock and random reads | 22,925 | 32,357 |
| host call | 50,746 | 68,547 |

`New` plus `Close` with a journal takes 85 µs, against about 50 µs without one. Most of the difference is starting the writer goroutine.

Limits, documented on `Replay`:
- Only effects and results are compared, not `Host.Log` output.
- Runs that depend on the garbage collector (`WeakRef`, `FinalizationRegistry`) do not replay. They give a `Divergence`, never a silent nil.
- A request recorded without any deadline is bounded only by Replay's `ctx`.
- gostd cannot be recorded.
- In a journaled sandbox, Go work must not read `Host.Clock` or `Host.Rand`. Nothing enforces this; a read from Go work lands in the journal at a timing-dependent point.

## Adversarial reviews

Each review ran as a fresh agent with only the code. It committed one failing test per finding. A separate fixer then took those tests as its gate, and every fix landed as its own commit naming its finding.

**`proc`: 10 findings, all fixed.**

| # | Finding | Fix |
|---|---|---|
| 1 | fds 3 and 4 leaked into anything the child started, so a helper holding the reply pipe hid the child's death and `Close` hung | close-on-exec, and death from wait(2) |
| 2 | a call made during `Run` was killed for `Limits.Deadline` while it waited for Run's event | only its context kills it |
| 3 | death classification scanned 1 MiB, could be forged or buried by a script, and missed `pthread_create` failures | fd 2 is the runtime's alone; anchored patterns |
| 4 | a 32 MiB console line cost the parent 176 MiB | raw payload framing; child text cut to 64 KiB (0 MiB growth after) |
| 5 | Ctrl-C to the group killed children before the parent could shut down | the child catches SIGINT, SIGTERM and SIGHUP |
| 6 | a binary replaced on disk was what new children ran | `/proc/self/exe` on Linux |
| 7 | a program that never calls Main held `New` forever | start bound, `Options.StartTimeout`, 3 s by default |
| 8 | results were HTML-escaped on the way back | raw payload |
| 9 | a huge `Limits.Deadline` overflowed and killed every call | saturating add |
| 10 | a big exception lost its `*ScriptError` type | cut Message and Stack, keep the type |

The fixer also fixed five of the six lower items:
- a `Call` during `Close` returned (nil, nil)
- the child's log named the wrong cause
- Params were read before the limit was set
- a child whose Builder hung was orphaned
- a Builder could start a chain of children

The sixth, a panicking `Options.Log` handler crashing the parent, was left for the owner, because the same panic crashed the program in-process too. The owner decided to recover it in both modes, and it is fixed (cedc85d).

**After the merge I found and fixed one more case myself.** Without `-race`, a memory death at 64 MiB sometimes came back as SIGSEGV instead of "out of memory". That happened once in 48 deaths. The cause is in Go 1.27 itself. `newSpanSPMC` in `runtime/mgcmark_greenteagc.go:724` stores a nil ring when `sysAlloc` fails, and `tryDrain` writes through it at line 520. I read the source and captured the trace. A SIGSEGV whose faulting function is `runtime.(*spanQueue).tryDrain` now counts as memory for a child with a `MemoryLimit` (d4650dc). Only the runtime writes fd 2 from a script's reach, so a script cannot fake this. The match is on the exact function name, so a Go upgrade can stop it matching (the death then reads as `ErrExited` only), and a real fault in that function under a `MemoryLimit` would read as memory. Since then, 15 normal and 4 race repeats of the memory tests all pass. Plain Go reproduces it without Ekuma: 12 of 300 children at 64 MiB, and 0 of 300 with `GOEXPERIMENT=nogreenteagc` (`spike/gcspanqueue`). It is tracked upstream as golang/go#82667, and CL 867802, milestoned Go 1.29, makes the runtime throw `fatal error: out of memory allocating GC span queue` instead. The existing rule already counts that line as memory, and a test case holds it; the `tryDrain` case can go once ajar's minimum Go has the fix.

**I also fixed a flake in the demo.** It failed once in 15 repeats, because garbage from earlier tests counted against its 16 MiB heap bound. It now measures after a collection (1355ab3).

**Record and replay: 10 findings, all fixed or documented.**

| # | Finding | Fix |
|---|---|---|
| 1 | gostd wrapped in another installer slipped past the refusal, and the replay ran a real channel send | `Host.Unreplayable`, checked after each top-level installer |
| 2 | a stalled journal writer blocked the owner goroutine, so deadlines and `Close` stopped working | writer goroutine, bounded backlog, 500 ms stall bound |
| 3 | host result bytes were charged in Go work, so replay skipped them and live runs depended on timing | charged on the owner goroutine as the result reaches JavaScript |
| 4 | replay had no bound of its own and hung | each request records its deadline; `2*dl + 250ms` backstop gives a Divergence |
| 5 | cleanups ran after the close line, so their effects were lost | cleanups first |
| 6 | a `GoWait` probe that read the clock broke replay | probes are not journaled |
| 7 | a journal recorded in one time zone diverged in another | zone and locale in the header |
| 8 | GC-dependent runs do not replay | documented; asserts a Divergence, never a silent nil |
| 9 | logs without an effect could be dropped | documented: only effects and results are compared |
| 10 | the demo's edit helper flaked 1 in 120 | matches by counter and time |

Review tests edited by the fixers:
- proc finding 3's `pthread_create` test also accepts a memory death during `Load` (eb1ee33). Under `-race` at 64 MiB, `Load` itself died of memory in 1 run of 15.
- Replay findings 8 and 9 now assert the documented limit instead of exact replay (24155ed, 7005953).
- Replay finding 2's test hung on a double channel read and now also asserts that `Close` fails (5ffc7f1). Finding 7's test also checks clock readings in the recorded zone (5f9758f).

The fixer found two more problems while gating:
- **An older race in `Close`.** A `Host.Cleanup` could see a `Host.Go` context that was not yet cancelled. It failed `TestHostCleanup` once in a `-count=10` run, and now the context is cancelled before cleanups (c138a1d).
- **A cost its own finding 7 fix added.** Reading the zone in every recorded VM made journaled `New` 9 times slower. It is now read once per `time.Local` (b0d1ecb).

A final review of this trail found one more. `Replay` read its journal on the owner goroutine, so a journal reader that blocks, such as a stalled pipe, held the VM and `Replay` ignored its context. The new test waited 5 s with a 200 ms context. The journal is now read on a goroutine of its own (24fd917).

## Gates on the final commit

All passed.
- `go build ./... && go vet ./...`. `proc` also cross-builds for js/wasm, plan9, darwin and windows.
- `AJAR_REQUIRE_TSC=1 go test -race -p 2 -count=1 ./...` across every package. proc took 35.6 s and sandbox 10.8 s.
- `AJAR_REQUIRE_TSC=1 go test -race -p 2 -cpu 1,2,4 -count=3` on proc, sandbox, gostd, host, platform and every example. proc took 309 s and sandbox 84 s.
- The fixers' own repeats on their branches:
  - proc at `-cpu 1,2,4 -count=10`: 30 of 30 runs passed.
  - sandbox at `-cpu 1,2,4 -count=10`.
  - The stall and replay tests at `-cpu 1,2,4 -count=20`.
  - The replay demo 20 times in a row.

## Contradictions of the design, and proposals

All are in `docs/DECISIONS.md`.
- **The memory limit.** The design's Limits section says untrusted code runs "under `GOMEMLIMIT` or a cgroup". `GOMEMLIMIT` alone stops nothing (measured). `proc` uses `RLIMIT_DATA` relative to start-up VmData, with `debug.SetMemoryLimit` as pacing. A cgroup works too, but needs a delegated cgroup, so it is a follow-up option. Proposed: change the Limits text.
- **The child path.** The M5 plan said children run `os.Executable()`. On Linux they now run `/proc/self/exe`, so a deploy that replaces the file does not change what new children run.
- **The `Host` interface.** The design calls `Host` a contract. M5 adds two methods, `Effect` and `Unreplayable`. The owner accepted both on `Host`, and `DESIGN.md` lists them. `Unreplayable` replaced the plan's `sandbox.Unreplayable` interface, which a wrapping installer hid. Adding a method breaks implementations outside ajar; the repo has none. An optional interface found by type assertion would avoid that break.
- **Replay calls host functions.** The plan said a replay calls none. It calls them and skips only their `Host.Go` work.
- **Goroutines that outlive `Close`.** Decided by the owner after the report. A journal `Write` that `Close` gives up on, or a `Read` still in progress when `Replay` returns, is unblocked with a past deadline (`SetWriteDeadline` or `SetReadDeadline`) or else `Close`, so its goroutine ends first (27d8a48, 9a11403). Only a bare `io.Writer` or `io.Reader` with neither method keeps its goroutine. `Config.Journal` and `Replay` document that ajar touches the caller's journal only after giving up on it.
- **DECISIONS lines rewritten in place.** The M5 lines for `proc`, the journal, `Replay` and `Unreplayable` were rewritten after the reviews instead of corrected by new lines (be659c1, e178d51). They were written in this milestone and never reviewed. The earlier text is in `git show 6632308:docs/DECISIONS.md`.
- **Slow module reads on the owner goroutine.** Decided by the owner after the report. Before M5, `Source.Open` ran on the owner goroutine, against CLAUDE.md's "never block the VM goroutine": a 60 ms import stalled a 5 ms interval by 63 ms. `Load` now fetches its entry module off the owner goroutine (f71aa78). A 5 ms interval fired 13 times during a 60 ms entry fetch (measured). A deadline or `Close` during the fetch ends `Load` without poisoning, and record and replay cover it. Static imports below the entry and dynamic `import()` still block: the control test measured 0 ticks during a 60 ms static import. That lasts until Ekuma exposes a parsed module's static imports (`docs/EKUMA-PATCHES.md` item 3, which the owner will raise upstream). Bundling to one file avoids it, and `DESIGN.md`, `source.Source`, `source.S3` and the CLI's S3 config say so.
- **`host.Args`.** Carried over from M4. Use `host.Args` instead of the `sandbox.Args` that was never built.

## Ekuma patches

`docs/EKUMA-PATCHES.md` proposes eight patches. For each it gives the problem, the evidence, whether it could go upstream, and what ajar does without it. None is applied. It recommends raising per-VM stack and size ceilings first, then exposing a parsed module's static imports. Measurement dropped one candidate. Stock Ekuma already stops on a cancelled context from any goroutine, so an interrupt API is not needed.

## Dependencies

None added. `go.mod` is unchanged in M5. `source/deps_test.go` keeps `proc` free of the AWS SDK.

## Open questions

The owner decided each question after this report was first written.

1. **A Go runtime bug.** Decided: already tracked upstream as golang/go#82667, fixed by CL 867802 for Go 1.29 (a backport to 1.27 is uncertain), so no duplicate report. The `tryDrain` rule stays until ajar's minimum Go has the fix, and the fixed runtime's throw is already classified as memory.
2. **The start bound.** Decided: configurable, as `proc.Options.StartTimeout`, 3 s when zero (97de02a).
3. **A panicking log handler.** Decided: recovered in both modes. The record is dropped and the first panic is reported once on standard error (cedc85d).
4. **Fixed journal constants.** Decided: they stay fixed (64 MiB backlog, 64 KiB writes, 500 ms stall), configurable if a consumer needs it.
5. **Goroutines that outlive `Close`.** Decided: unblock with a deadline or `Close` where the journal allows; the exception covers only bare readers and writers.
6. **Recording gostd.** Decided: deferred until after v1, noted in `DESIGN.md`.
7. **`Options.Cgroup`.** Decided: deferred until after v1, noted in `DESIGN.md`.
8. **Children of a child.** Not a question for the owner: processes a host function starts inherit the child's `RLIMIT_DATA` (inferred, not measured). It stays a known behaviour.
9. **Slow imports.** Decided: the entry module is fetched off the owner goroutine; unbundled imports still block until Ekuma patch 3.
10. **The `Host` additions.** Decided: `Effect` and `Unreplayable` stay on `Host`.

## Commits on `m5-hardening`

The branch starts from `m4-examples` at ff1ec61. Its 86 commits, this report included, are listed by `git log --oneline ff1ec61..m5-hardening`:
- 2 for the plan and the Ekuma patch proposal
- 9 that build `proc`, and 1 that keeps it out of the AWS SDK's graph
- 8 that build record and replay
- 1 for the M5 decisions
- 27 from the `proc` review (5), its fixes (20) and my two follow-ups
- 21 from the record and replay review (5) and its fixes (16)
- 1 that makes `Replay` read its journal off the owner goroutine
- 4 docs commits after the reviews, this report and its corrections included
- 3 for the owner's decision on journal goroutines: unblocking a given-up `Write`, a given-up `Read`, and these docs
- 3 for the owner's decision on slow imports: the entry prefetch, its docs, and a fix to its control test
- 6 for the owner's remaining decisions: the plain Go reproduction of the runtime bug, the docs, `StartTimeout`, the upstream issue in the `tryDrain` rule, recovering a panicking log handler, and this report's update

The delegates' own branches are not needed, because everything on them is already on `m5-hardening`:
- `m5-proc`, `m5-replay` and `m5-ekuma-patches` (the builders)
- `m5-proc-review` and `m5-replay-review` (the reviewers)
- `m5-proc-fixes` and `m5-replay-fixes` (the fixers)
