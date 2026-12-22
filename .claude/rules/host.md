---
paths:
  - "host/**"
  - "internal/bridge/**"
  - "limits/**"
---

# host, the JSON bridge and limits

`internal/bridge` holds the Go encoding rules, the JavaScript encoder, the `ajar:host` module and the `.d.ts` generator, for both `host` and `gostd`. A rule changed here changes both.

## Numbers and other values

- The bound is the safe-integer limit, ±(2^53−1). Beyond it, every 64-bit integer kind crosses as a decimal string: `int`, `int64`, `uint`, `uint64` and `uintptr`, named types included, and `*big.Int`. Every integer kind accepts a decimal string from JavaScript, so a `BigInt` decodes into any of them. A `json:",string"` field keeps its own encoding.
- Map keys are sorted, so the same value always encodes the same way.
- The bridge uses `encoding/json/v2`, which is standard library in Go 1.27. A per-type marshaler returns `errors.ErrUnsupported` to fall back to the default encoding, which is how the integer and `BigInt` rules are added. Nil slices and maps encode as `[]` and `{}`. `json/v2` has no default for `time.Duration`, so the bridge sends Go's string form, such as `"1.5s"`, both ways.
- `json/v2`'s error wording varies between runs. Never assert on it. An argument that does not decode rejects with a `TypeError` whose message the bridge writes itself, from the JSON path and the Go type, such as `invalid argument at /A/lat: expected Go float64, got JSON string`.

## Host functions

- A function takes one argument, and passing more rejects with `TypeError`. An `A` of `struct{}` means no argument, and an `R` of `struct{}` resolves to `undefined`.
- Every error rejects the promise. None throws synchronously.
- A Go error becomes a `HostError` with its own message only if the error, or one it wraps, has a `Code() string`. Otherwise the message is "host function failed" with code `ERR_HOST`. This keeps paths and other internal details in Go. Cause objects and Go stacks never cross.
- The native passes the JavaScript call's context to `Host.Go`, and the Go function runs with the context `Host.Go` derives from it. That context ends when the `Call` or `Run` ends, so a host call that was not awaited is cancelled then, and its side effect can land after `Call` returns (`TestUnawaitedCallEndsWithItsCall`). It also ends when the function returns.
- Each call reports a `Host.Effect` named `module.function` with the argument's JSON, so a replay that calls something different diverges.
- `Module.Func` rejects reserved words as export names, so `delete` is not allowed.

## Charging limits

- The native charges one host call and the argument's bytes on the owner goroutine, before it starts the Go work. A refused charge is not counted.
- The result's bytes are charged by `received`, on the owner goroutine as the result reaches JavaScript, to the request running then. Charging inside Go work made live runs depend on goroutine timing and let a replay skip the charge.
- `Call`'s own arguments and result are charged to the same budget. `Run` has no budget.
- An over-limit error is `*limits.Error`. It reaches JavaScript as `HostError` with code `ERR_LIMIT_HOST_CALLS` or `ERR_LIMIT_BRIDGE_BYTES`.

## TypeScript declarations

- 64-bit integers and `*big.Int` are `number | bigint | string` in arguments and `number | string` in results. `time.Time` is `string | Date` in and `string` out. A struct containing any of these gets a second `NameInput` interface for argument positions.
- Named structs become interfaces, and anonymous ones are written inline. `omitempty` and `omitzero` members are optional. Pointers are `T | null`, and interfaces are `unknown`.
- `host/dts_test.go` compares the generated text. `host/sample_test.go` type-checks it with `tsc`, as do tests in `gostd`, `platform` and `cli`. Keep every construct the generator emits valid TypeScript.

## Open question

`sandbox` cannot offer an argument helper that uses the bridge's encoder, because `internal/bridge` imports `sandbox`. A `host.Args(v ...any) ([]json.RawMessage, error)` with the bridge's rules has been proposed and not built. Until then, callers marshal each argument with `encoding/json`.
