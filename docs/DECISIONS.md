# Decisions and corrections

One line each, newest last. "API" lines correct the design's Ekuma claims. "Proposed" lines suggest contract changes; the existing decision stands until the owner approves. "Accepted" lines are approved by the owner and written into `DESIGN.md` where they touch it.

- API (M0): the original `spike/m0probe` compiled unchanged against Ekuma v0.6.0. Every signature it used exists as written.
- API (M0): `PromiseResolver.Resolve` and `Reject` run pending jobs before they return, unless called from a host callback. The event loop does not call `AwaitJobs`, which only waits for `Atomics.waitAsync`.
- API (M0): `VM.SetRandomSource` takes a `math/rand/v2` `rand.Source`, not an `io.Reader`. `Config.Rand` stays an `io.Reader`; the sandbox uses it directly if it also implements `rand.Source`, and otherwise reads 8 bytes per `Uint64`.
- API (M0): `VM.SetClock(func() time.Time)` exists, so `Date` reads `Config.Clock` with no JS shim.
- API (M0): once a VM is unusable, every `*ekuma.VM` method panics, `Global()` included. The sandbox keeps its own poisoned flag and never touches the VM after poisoning.
- API (M0): `Value.PromiseState` does not mark a rejection as handled. The sandbox filters the promises it awaits for `Call` and `Load` out of unhandled-rejection reports.
- API (M0): Ekuma returns `context.Cause(ctx)` when a context stops JavaScript, so a deadline set with `context.WithDeadlineCause(..., ErrDeadline)` surfaces as `ErrDeadline` directly.
- API (M0): `Intl` is absent unless `github.com/hajimehoshi/ekuma/intl` is imported. `Temporal` is always present.
- API (M0): `SetHostData` is hidden behind a `Proxy`, which confirms the design's note that `go.indexed` traps must call the unwrapped handle.
- Accepted (M0): add `ErrStalled`. `Call` and `Load` return it when their promise is pending and no timer or Go operation is left to settle it. The VM stays usable. This is implemented in M0, because the alternative is blocking until the deadline, or forever.
- Accepted (M0): `Installer` is now `Install(h Host) error`. `Host` gives the VM, clock, rand, logger, `SetTimer` and `ClearTimer`, and `Go`, which settles a promise from a Go goroutine. `Config.Globals` still lists the installers, so the caller chooses what is installed. Console and timers moved to `platform.Console`, `platform.Timers` and `platform.Core`, and the sandbox installs nothing itself.
- API (M0): Ekuma implements proper tail calls in strict code, including all module code. The 10,000-frame limit (measured: 9,999) applies only to non-tail calls, and a frame that makes a tail call is missing from stack traces.
- Accepted (M0): timers fire only while a `Load`, `Call` or `Run` is active. A `Call` fires the due timers before invoking its function and again after its result settles. An idle sandbox runs no JavaScript.
- Accepted (M0): each timer pass fires only timers that were due and scheduled before the pass began, so zero-delay chains cannot spin forever on a fake clock. An interval that falls behind fires once and skips the occurrences it missed.
- Accepted (M0): `setInterval` delays are at least 1 ms. All delays are capped at 2^31−1 ms. A non-function callback throws `TypeError`; there is no string eval.
- Accepted (M0): a `Load` or `Call` ended by its context or deadline poisons the sandbox, even when it was only waiting, because its promise is left half-finished in the VM. A `Run` ended by its own context while waiting does not poison the sandbox.
- Accepted (M0): the error from the call that poisons the sandbox matches both `ErrPoisoned` and its cause (for example `ErrDeadline`). Later calls return the same error.
- Accepted (M0): an uncaught timer exception or an unhandled rejection is logged at Error level. While `Run` is active, the first one ends `Run` with that `*ScriptError`. It never fails a `Call`, and it never poisons the sandbox.
- Accepted (M0): `Limits.Deadline` also bounds `Load`, which runs module code.
- Accepted (M0): a parse failure comes back as a `*ScriptError` with `Name` set to "SyntaxError" and `Stack` set to Ekuma's `file:line:col` message.
- Accepted (M0): `Config` gained `Name` (the console's `sandbox` attribute, an assigned id by default) and `Cache` (named in the Contracts but missing from the sketch). `InstallerFunc` adapts a function to `Installer`.
- Accepted (M0): in M0, `Call` arguments go through the VM's original `JSON.parse` and results through `JSON.stringify`. The full JSON bridge contract (BigInt, Date, Map, Set) is M1.
- Accepted (M0): the goroutine-leak check is a small `internal/leakcheck` helper, so the tests do not depend on `go.uber.org/goleak`.
- Accepted (M0): `source.Dir` opens files with `os.OpenInRoot`, so neither `..` nor a symbolic link can escape the root. A specifier without an extension is rejected before the source is read.
- Accepted (M0): `Intl` is opt-in through `platform/intl`. Importing that package enables `Intl` for every VM in the program, because Ekuma has no per-VM switch, and `intl.Install(locale)` sets a sandbox's default locale. No other package imports it, and a test checks that.
- Accepted (M0): `go.mod` lists Ekuma's `github.com/ebitengine/purego` as `// indirect`, because `platform/intl` imports `ekuma/intl`. It is compiled only into darwin and android programs that import `platform/intl`. Keeping it out of `go.mod` would need a second Go module, against the "one Go module" contract.
- Accepted (M1): the owner accepts `Intl` being on program-wide once `platform/intl` is imported, and the `github.com/ebitengine/purego // indirect` line in `go.mod`.
