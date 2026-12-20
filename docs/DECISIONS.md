# Decisions and corrections

One line each, newest last. "API" lines correct the design's Ekuma claims. "Proposed" lines suggest contract changes; the existing decision still stands until the owner approves.

- API (M0): the original `spike/m0probe` compiled unchanged against Ekuma v0.6.0. Every signature it used exists as written.
- API (M0): `PromiseResolver.Resolve` and `Reject` run pending jobs before they return, unless called from a host callback. The event loop does not call `AwaitJobs`, which only waits for `Atomics.waitAsync`.
- API (M0): `VM.SetRandomSource` takes a `math/rand/v2` `rand.Source`, not an `io.Reader`. `Config.Rand` stays an `io.Reader`; the sandbox uses it directly if it also implements `rand.Source`, and otherwise reads 8 bytes per `Uint64`.
- API (M0): `VM.SetClock(func() time.Time)` exists, so `Date` reads `Config.Clock` with no JS shim.
- API (M0): once a VM is unusable, every `*ekuma.VM` method panics, `Global()` included. The sandbox keeps its own poisoned flag and never touches the VM after poisoning.
- API (M0): `Value.PromiseState` does not mark a rejection as handled. The sandbox filters the promises it awaits for `Call` and `Load` out of unhandled-rejection reports.
- API (M0): Ekuma returns `context.Cause(ctx)` when a context stops JavaScript, so a deadline set with `context.WithDeadlineCause(..., ErrDeadline)` surfaces as `ErrDeadline` directly.
- API (M0): `Intl` is absent unless `github.com/hajimehoshi/ekuma/intl` is imported. `Temporal` is always present.
- API (M0): `SetHostData` is hidden behind a `Proxy`, which confirms the design's note that `go.indexed` traps must call the unwrapped handle.
- Proposed (M0): add `ErrStalled`. `Call` and `Load` return it when their promise is pending and no timer or Go operation is left to settle it. The VM stays usable. This is implemented in M0, because the alternative is blocking until the deadline, or forever.
- Proposed (M0): change `Installer` from `Install(vm *ekuma.VM) error` to an interface that also reaches the sandbox's timers and completions channel. `platform` timers and `gostd` cannot be written against a bare VM. M0 keeps the existing signature, and the sandbox installs console and timers itself.
