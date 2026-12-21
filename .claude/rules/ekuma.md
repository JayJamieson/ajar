---
paths:
  - "**/*.go"
---

# Ekuma

ajar uses stock Ekuma through its public API only. Never fork it, patch it, vendor a modified copy, or import its `internal/` packages. When ajar needs something Ekuma lacks, work around it in ajar and raise the request upstream.

## The pin

| Field | Value |
| --- | --- |
| Module | `github.com/hajimehoshi/ekuma` |
| Version | `v0.6.0` |
| Commit | `f1a8b4b8873e17caba8e8cf27f3c1f7623800505`, tagged 2026-12-20 |
| Go | Ekuma requires Go 1.27 |

To move the pin:

1. Change the version in `go.mod` with `go get github.com/hajimehoshi/ekuma@<version>`, then run `go mod tidy`.
2. Run the full suite, `AJAR_REQUIRE_TSC=1 go test -race -p 2 ./...`.
3. Update the version and commit in the table above, and fix any fact below that changed.

Ekuma's README says its Go API is unstable before v1, so expect signature changes on a move.

Ekuma's `go.mod` requires `github.com/ebitengine/purego`. Only `ekuma/intl` uses it, for locale detection on darwin and android, which is why `go.mod` lists it as `// indirect`. `platform/intl` is the only ajar package that imports `ekuma/intl`. `TestDefaultGraphExcludesIntl` fails if `sandbox`, `platform`, `clock`, `source` or `limits` depends on it or on purego, for linux, darwin, android and windows. It does not check `host`, `gostd`, `proc` or `cli`.

## Behaviour ajar relies on

- `PromiseResolver.Resolve` and `Reject` run pending promise jobs before they return. Called from inside a host callback, they defer the jobs to the end of the outermost call. The event loop never calls `AwaitJobs`, which only waits for `Atomics.waitAsync` and returns `ErrRunning` inside a host function.
- A context that stops JavaScript makes the VM unusable. After that, every `*ekuma.VM` method panics with "ekuma: VM is unusable", `Global()` included. Only context-free `Value` methods still work.
- Ekuma returns `context.Cause(ctx)` when a context stops JavaScript. A deadline set with `context.WithDeadlineCause(..., ErrDeadline)` surfaces as `ErrDeadline`.
- Ekuma checks every active context after each host callback, including clock and random reads. Cancelling a context inside a callback lets no more JavaScript run.
- A Go panic in a host function propagates unchanged out of `Evaluate` and leaves the VM unusable.
- `Value.PromiseState` does not mark a rejection as handled. Ekuma reports each unhandled rejection once, at the end of the outermost call, and a handler added later does not withdraw the report.
- A host function throws a chosen JavaScript value by returning `&ekuma.ScriptError{Value: v}`. `PromiseResolver.Reject` turns any other Go error into a plain `Error`.
- `SetHostData` data is invisible through a `Proxy`. A method called on a proxy sees `HostData()` as nil, because `this` is the proxy. Proxy traps must call methods on the unwrapped target.
- Strict code, which includes all module code, has proper tail calls. A tail call reuses its frame, so tail recursion is unbounded and the calling frame is missing from stack traces. Non-tail calls stop at 9,999 frames with a catchable `RangeError`.
- The size ceilings are compile-time constants. They are about 1 GiB per string, 4 GiB per `ArrayBuffer`, and 2^25 16-byte value-stack slots (512 MiB) per VM. Going past one throws a catchable `RangeError`. These are far too high to protect a host.
- `VM.SetClock(func() time.Time)` makes `Date` read an injected clock. `VM.SetRandomSource` takes a `math/rand/v2` `rand.Source`, not an `io.Reader`.
- `VM.SetModuleLoader` is synchronous, so imports load on the VM's goroutine. Ekuma does not expose a parsed module's static imports, so ajar cannot prefetch them. [hajimehoshi/ekuma#38](https://github.com/hajimehoshi/ekuma/issues/38) asks for that. Until it lands, only `Load`'s entry module is fetched off the owner goroutine.
- `ParseUnboundModule` needs no VM, and `BindModule` into a VM is 16 to 19 times cheaper than a full parse (measured on a 22 KB module). `Module.Link` resolves imports without evaluating anything. `ajar check` uses it.
- A parse failure is `*ekuma.SyntaxError` with `File`, `Line`, `Column` and `Message`, not a `*ScriptError`. `*ekuma.ScriptError.Error()` returns the stack.
- `ajar repl` reads another line when a parse fails with the message `unexpected end of input`, or one that starts with `unterminated template` or `unterminated comment`. An unclosed string gives `unterminated string literal`, which stays an error. `cli.TestIncompleteInput` pins this wording, so check it after moving the pin.
- A script that declares a top-level `let`, `const` or `class` again throws a `SyntaxError`, as the spec says. `ajar repl` avoids it by running each entry as a direct `eval` nested in the previous entry's scope.
- `Intl` exists only when the program imports `ekuma/intl`. The import enables `Intl` and the locale-aware methods (`toLocaleString`, `localeCompare`, `toLocaleLowerCase`) in every VM in the program, and their output then follows the host's `LANG`. There is no per-VM switch. `Temporal` is always present.
- A bare VM has none of the web globals, such as `setTimeout`, `console`, `URL`, `TextEncoder`, `structuredClone`, `fetch`, `atob` or `crypto`. There is no `DOMException`. `Uint8Array.prototype.toBase64`, `Uint8Array.fromBase64` and `JSON.rawJSON` exist.
- `WeakRef` reads a Go `weak.Pointer`, and `FinalizationRegistry` uses `runtime.AddCleanup`. Both follow Go's garbage collector, so neither is deterministic.
