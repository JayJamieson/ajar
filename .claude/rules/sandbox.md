---
paths:
  - "sandbox/**"
  - "clock/**"
---

# sandbox

`ARCHITECTURE.md` describes the owner goroutine, the event loop and the lifecycle. These are the rules to keep when you change them.

## The owner goroutine

- Only the owner goroutine touches the VM or `Host`. Never block it on I/O, a lock or a channel that can wait. Hand the wait to `goAsync` (`Host.Go` and `Host.GoWait`) and settle the promise from the completion.
- Once the sandbox is poisoned, never touch the VM again, not even in `Close` or `release`. Every VM method panics by then. The sandbox keeps its own flag in `poisonErr`. The first cause wins, and every later error matches both `ErrPoisoned` and that cause.
- A `Load` or `Call` ended by its context poisons the sandbox, even when it was only waiting, because its promise is left half-finished in the VM. A `Run` ended by its own context while it waits does not. A `Run` stopped while JavaScript runs, such as inside a timer callback, is poisoned like any stop inside JavaScript (`TestStoppedWhileReportingARejection`). A `Load` ended while it fetches its entry module does not, because no JavaScript ran.
- A context stop while the sandbox reports an unhandled rejection must poison the sandbox and fail the request. If it does not, the next property read panics.
- Go work's context is derived from the context its caller passed to `Host.Go` or `Host.GoWait`, so it has the caller's values. When the caller's context ends, it ends with the same `Err` and cause, so a host function still sees `context.DeadlineExceeded` for a deadline. A completion from work that only its caller's context ended still settles the promise. Only the sandbox's end drops completions.
- `endLife` cancels every live Go work context through `workContexts` before it returns, so a `Host.Cleanup` always sees them done. Do not merge `s.life` into them with `context.AfterFunc`. It cancels on a goroutine of its own, and `TestHostCleanup` caught cleanups that ran first.
- `Config.Log` goes through `internal/safelog`, so a panicking handler drops its record instead of crashing the program or poisoning the sandbox.

## The event loop

- `step` takes at most one of each kind of ready work per turn: due timers, one completion, one queued request. Taking several of one kind lets always-due timers starve the others.
- `fireDue` fires only timers that were due and scheduled before the pass began. A late interval fires once and skips what it missed. `ajar:test` gets one firing per period by stepping the fake clock with `Host.NextTimer`, so keep that behaviour.
- The sandbox filters the promises it awaits for `Call` and `Load` (`s.awaiting`) out of unhandled-rejection reports, because `PromiseState` does not mark them handled.
- `stalled` reports true only when no timer is pending and every pending Go operation is a `GoWait` whose `blocked` returns true. Any timer or plain `Host.Go` operation could still run JavaScript, so it keeps the call waiting. A `blocked` probe runs while no JavaScript runs. It must be quick, and it must report false once its work has finished or is about to. `goAsync` counts a `GoWait` whose caller's context has ended as not blocked without asking its probe, because its work is about to return.
- The entry module is fetched as Go work, so timers keep firing during a slow `Source.Open`. Imports below it still block the owner, because Ekuma's loader is synchronous. In a measurement, a 5 ms interval fired 13 times during a 60 ms entry fetch, and 0 times during a 60 ms static import.
- A step whose context ends just as it takes a Go completion keeps the completion in `s.held` for the next step, which settles it first. Without that, a `Run` or a fetching `Load`, neither of which poisons, would leave the promise unsettled forever (`TestGoResultOutlivesARunEndedAsItArrives`). The kept completion has no op line until a later step settles it. Its end is journaled at `op` if the step took it without waiting, or at `wait` if after, because that is where a replay looks.

## Journal and replay

- The journal records the owner goroutine's decisions. Any new decision the owner makes, such as an order between events or a read of outside state, must be journaled, and the replay must take it from the journal instead of making it again.
- In a journaled sandbox, Go work must not read `Host.Clock` or `Host.Rand`. Only the owner goroutine may. Nothing enforces this. A read from Go work lands in the journal at a point that depends on timing.
- What a `GoWait` probe does is not journaled. The recorder is muted while `stalled` asks, and the replay takes the answer from the journal's idle line.
- Cleanups run, and are journaled, before the close line.
- The header records the host's time zone and default locale. They are read once per `time.Local`, in a separate VM, because reading them in every recorded VM made a journaled `New` 9 times slower.
- A v0.1.0 journal has an op line followed by an `end` at `op` where that version dropped a Go result. `complete` still observes `atOp` in a replay, so those journals replay as recorded. Keep it while journal version 1 is accepted.
- A v0.2.0 header also carries `limits`. `Replay` ignores it unless it set `MaxHostCalls` or `MaxBridgeBytes`, and then refuses the journal, because a budget's refusals cannot be repeated without the budget.
- A replay calls host functions and skips only the work they pass to `Host.Go`. A native that acts synchronously repeats its action in a replay.
- A replayed request gets `2*dl + 250ms` of real time, where `dl` is the time it had left when recorded, before it is a `Divergence`.
- `Host.Unreplayable` is checked after each top-level installer in `Config.Globals` returns, so an installer nested inside another is still caught.
- A goroutine of the sandbox's own writes the journal, in writes of at most 64 KiB. A writer 64 MiB behind fails the journal. At `Close`, a `Write` that has not returned for 500 ms marks the journal incomplete. The sandbox then sets a past write deadline, or closes the journal if it cannot, and waits up to 500 ms more. `Replay` does the same with a past read deadline when a `Read` is still in progress 50 ms after it returns. These limits are fixed on purpose. Make them configurable only when a consumer needs it.
- A bare `io.Writer` or `io.Reader` with neither a deadline method nor `Close` keeps its stalled goroutine after `Close` or `Replay` returns. That is the one accepted exception to the no-leaked-goroutines rule.

## Testing

- After touching the loop, stall detection or the journal, run `go test -race -p 2 -cpu 1,2,4 -count=20 -timeout 30m ./gostd ./sandbox`. It takes about 13 minutes, because `sandbox` alone took 743 s in December 2026, so the default 10-minute timeout kills it. Past false stalls and races showed up only in repeated runs.
- Run stress tests in a clean worktree (`git worktree add --detach /tmp/x HEAD`) when anything else may be writing scratch tests into the packages.
