---
paths:
  - "examples/**"
---

# examples

The examples show consumers how to build larger models from ajar's public packages. They are not library code, and the library does not grow a pool, actor system or server because an example has one.

## Rules every example keeps

- Each example is `examples/<name>/main.go`, with its scripts embedded and read through `source.FS`. `main` calls a function that the example's test also calls.
- An example program imports only the standard library and ajar's public packages. `TestExamplesImportOnlyPublicPackages` checks each program's direct imports, and that the programs are exactly the ones in its `want` list. Add a new example to that list. The check is on direct imports because `go list -deps` always shows `internal/bridge`, through `host`, and Ekuma's own internal packages.
- Tests may use `internal/leakcheck`, which a consumer who copies an example can drop. They must not import `internal/tsctest`.
- `TestExamplesRunAsPrograms` builds every example with one `go build`, runs each binary, and expects exit 0 with the summary line printed last.
- Each example has a behaviour test with `leakcheck.Check(t)` first.

## Patterns worth keeping

- The `handlers` pool is bound to one `sandbox.Config` and entry module, and replaces a sandbox after `MaxUses` calls (1,000 by default) or after any error. Never share a pool across scripts or source versions. Module-level variables survive between calls on one sandbox, so treat them as a cache.
- `Pool` exposes `Call` and `Close`, never a sandbox, so a sandbox cannot be borrowed and not returned.
- `actors` rebuilds a poisoned sandbox when the next message arrives, so a failed rebuild reaches that sender as an error. Its storage function is `remove`, because `host.Module.Func` rejects reserved words such as `delete`.
- `tickloop` awaits `spawn`. A host call that is not awaited has its context cancelled when the `Call` ends, and its side effect can land after `Call` returns.
- Examples marshal `Call` arguments with `encoding/json`, because no bridge-aware argument helper exists.
- With `Config.Log` nil, a poisoned sandbox logs a warning through `slog.Default()`, which shows on an example's stderr.

## Known weak spots

The `handlers` `Close` test and the `hooks` "does not delay others" test order requests with short sleeps, because no public API reports that a call is running. The hooks test passes without proving anything, instead of failing, if the sleep is too short.
