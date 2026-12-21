# M1 report: platform and host

M1 is done. Scripts get every platform global the design lists. Go exposes typed functions as importable host modules over a JSON bridge, and the same types generate TypeScript declarations. Both demo criteria pass under `go test -race -p 2 ./...`, with goroutine-leak checks. The plan was `docs/M1.md`; every decision taken along the way is in `docs/DECISIONS.md`, marked "(M1)".

Built and tested with Ekuma v0.6.0 (commit `f1a8b4b`) and go1.27.5 linux/amd64, on branch `m1-platform-host`.

## What was built

| Package | What it is |
| --- | --- |
| `host` | `NewModule`, `Func`, `Const`, `Fn[A, R]` and `DTS()`. A `*Module` is a `sandbox.Installer` that defines a synthetic module importable by its bare name. `LibDTS()` declares `ajar:host`. |
| `host` (bridge) | The JSON bridge: `encoding/json/v2` (standard library in Go 1.27) plus the Contracts' number, `Date`, bytes and error rules, and a JavaScript encoder shim. |
| `limits` | `Budget`, carried in each `Load` or `Call` context. Host calls and bridge bytes are charged to it, and a refused charge is not counted. |
| `sandbox` | `Host.DefineModule` and `Host.Module`; bare import specifiers resolve to defined modules. A panic in `Host.Go` work poisons the sandbox. `Call` charges its own JSON to the budget. |
| `platform` | Installers `Console`, `Timers`, `Encoding` (`TextEncoder`, `TextDecoder`, `atob`, `btoa`), `StructuredClone`, `Performance`, `Crypto` and `URL` (`URL`, `URLSearchParams`). `Core()` installs all of them. |
| `platform/internal/whatwg` | A Go port of the WHATWG URL parser (state machine, setters, form encoding), hostnames through `golang.org/x/net/idna`, the Encoding Standard's UTF-8 decoder, and the web-platform-tests URL data. |
| `internal/sbtest` | Test helpers for running scripts in a sandbox. |

## Demo criteria

```
=== RUN   TestDemo1TypedBindingFromJS
--- PASS: TestDemo1TypedBindingFromJS (0.01s)
=== RUN   TestDemo2DTSTypeChecks
    demo_test.go:77: using Version 7.1.2
=== RUN   TestDemo2DTSTypeChecks/sample_passes
=== RUN   TestDemo2DTSTypeChecks/wrong_argument_type_fails
--- PASS: TestDemo2DTSTypeChecks (1.75s)
    --- PASS: TestDemo2DTSTypeChecks/sample_passes (0.57s)
    --- PASS: TestDemo2DTSTypeChecks/wrong_argument_type_fails (0.60s)
ok  	github.com/JayJamieson/ajar/host
```

1. **A typed Go binding called from JavaScript** (`host/demo_test.go`). A `// @ts-check` script imports `app:geo`. `fromAuckland("wellington")` resolves through `locate` and `distance` to 494 km. `fromAuckland("atlantis")` catches the Go error, which has a `Code()`, as a `HostError` with code `ERR_NOT_FOUND`.
2. **The generated `.d.ts` type-checks against that same file** under `tsc --strict --allowJs --checkJs`. A copy that passes a string where a `Point` is required fails with "not assignable". The shapes module (`host/dts_test.go`) is checked by `tsc` too, so every construct the generator emits is valid TypeScript.

The rest of the plan's criteria are covered by these tests:
- the bridge contract (`TestBridgeContract`, `TestBridgeValueErrors`);
- limits (`host.TestLimits` and `sandbox.TestCallBridgeBytesLimit`);
- failures (`TestCallContextAndConcurrency`, `TestInstallTwiceFails`, `TestHostGoPanicPoisons`, `TestDefineModule`);
- one behaviour test file per platform installer.

## The `host` API

```go
type Point struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}
type DistanceArgs struct{ A, B Point }

geo := host.NewModule("app:geo").
	Func("distance", host.Fn(func(ctx context.Context, a DistanceArgs) (float64, error) {
		return haversine(a.A, a.B), nil
	})).
	Const("earthRadiusKm", 6371.0)

sb, err := sandbox.New(sandbox.Config{
	Source:  source.Dir("./scripts"),
	Globals: []sandbox.Installer{platform.Core(), geo},
	Limits:  limits.Call{Deadline: 5 * time.Second, MaxHostCalls: 1000, MaxBridgeBytes: 1 << 20},
})
dts := geo.DTS() + host.LibDTS() // write next to the scripts for editors and tsc
```

**Calls.** Every exported function returns a `Promise`. Its Go function runs on its own goroutine (through `Host.Go`) with the context of the JavaScript call that made it. That call's deadline and values apply, and the context ends when the `Call` or `Run` ends. A function takes one argument and passing more rejects with `TypeError`. An `A` of `struct{}` means no argument, and an `R` of `struct{}` resolves to `undefined`.

**Errors.**

| Case | JavaScript sees |
| --- | --- |
| Go error with a `Code()` (`errors.As`) | `HostError` with that code and the error's full text |
| Any other Go error | `HostError` with code `ERR_HOST` and message "host function failed" |
| Over a limit | `HostError` with code `ERR_LIMIT_HOST_CALLS` or `ERR_LIMIT_BRIDGE_BYTES` |
| Argument that does not decode | `TypeError`, for example `invalid argument at /A/lat: expected Go float64, got JSON string` |
| `Map`, `Set`, symbol or cyclic value | `TypeError` |
| Panic in the Go function | The sandbox is poisoned |

`HostError` is exported by `ajar:host`. No error throws synchronously; every one rejects the promise.

**Bridge.**

| Value | Crosses as |
| --- | --- |
| Numbers within ±(2^53−1) | JSON numbers |
| Go 64-bit integers (`int`, `int64`, `uint`, `uint64`, `uintptr`) and `*big.Int` beyond that | Decimal strings |
| JavaScript `BigInt` | A decimal string, which decodes into any Go integer or `*big.Int` |
| `Date` | RFC 3339, into `time.Time` |
| `time.Duration` | Go's string form, such as `"1.5s"` |
| `[]byte`, typed arrays and `ArrayBuffer` | Base64 |
| `undefined` and functions | Dropped inside objects; `null` at the top level |

Map keys are sorted, so output is deterministic.

## Generated `.d.ts`

```ts
// Code generated by host.DTS for "app:geo". DO NOT EDIT.

declare module "app:geo" {
  export interface DistanceArgs {
    A: Point;
    B: Point;
  }
  export interface Point {
    lat: number;
    lon: number;
  }
  export function distance(args: DistanceArgs): Promise<number>;
  export function locate(args: string): Promise<Point>;
  export function plain(): Promise<void>;
  export const earthRadiusKm: number;
}
```

**Rendering rules:**
- Named structs become interfaces; anonymous structs are written inline.
- `omitempty` and `omitzero` members are optional.
- Pointers are `T | null`, slices `T[]`, maps `Record<string, T>`.
- `[]byte` and `time.Duration` are `string`.
- Interfaces are `unknown`, and types with their own JSON encoding are `unknown`.

**Arguments versus results.** 64-bit integers and `*big.Int` are `number | bigint | string` in arguments and `number | string` in results. `time.Time` is `string | Date` in and `string` out. A struct containing any of these gets a second `NameInput` interface for argument positions. For example, `Pair[int]` as an argument is `Pair_intInput { First: number | bigint | string; ... }`.

## WPT results

`platform/internal/whatwg/testdata` holds the web-platform-tests URL data at upstream commit `d581171f` (BSD-3-Clause; see the README there). `TestWPT` runs every case. Cases ajar fails are listed in `testdata/known_failures.json` and skipped. A listed case that passes, or one missing from the data, fails the test. To regenerate the list, run `go test ./platform/internal/whatwg -run WPT -update-known-failures`.

| Suite | Cases | Pass | Known failures |
| --- | --- | --- | --- |
| `urltestdata` | 987 | 979 | 8 |
| origin | 468 | 461 | 7 |
| setters | 284 | 282 | 2 |
| `IdnaTestV2` | 2,675 | 1,907 | 768 |
| Total | 4,414 | 3,629 | 785 |

Every failure is a hostname that `x/net/idna` rejects but WPT expects accepted. None comes from the state machine. The owner accepted `x/net/idna`'s stricter behaviour, so these stay as known failures.

1. **`xn--` labels that are not valid Punycode (25).** WPT expects them accepted unchanged:
   - `http://a.b.c.xn--pokxncvks` and `http://10.0.0.xn--pokxncvks`, in four letter-case spellings, `https://xn--/` and `file://xn--/p` (8 `urltestdata` and 7 origin cases);
   - `host` and `hostname` set to `xn--` (2 setters);
   - 8 IDNA inputs: `xn--`, `xn---`, `xn--ASCII-`, `xn--unicode-.org` and `xn--0.pt` (P4); `xn--xn--a--gua.pt` and `xn--xn---epa` (V4); `xn--u-ccb` (V1).
2. **`xn--` labels whose decoded form breaks a UTS #46 validity rule (744 IDNA cases).** WPT expects the label passed through, while `x/net/idna` decodes and rejects it. By WPT's comment: V7 292; V6 and V7 120; V6 95; C1 and V7 50; C2 and V7 46; C2 32; C1 31; others 78. Example: `xn--ab-j1t`.
3. **Characters `x/net/idna` treats as invalid but WPT accepts (16 IDNA cases).** These are plane-3 code points (U+3E8AC, U+3F8CD), seven as Unicode input and nine in `xn--` form, for example `xn--t92s.xn--znb.xn--5-y88f`. The cause is probably a Unicode version difference between the two sets of tables; it was not confirmed.

One bug in ajar was fixed while running the data. `parseIPv4Number` took a long label ending in a letter for a number, because `strconv.ParseUint` reports overflow before it sees the non-digit.

## Owner decisions after review

- `x/net/idna`'s stricter hostname handling is accepted, and the 785 known failures stay.
- `golang.org/x/net` (v0.65.0, direct) and `golang.org/x/text` (v0.45.0, indirect) are approved dependencies.
- `HostError.message` carries the Go error's text only when the error has a `Code()`. Otherwise it is "host function failed", with code `ERR_HOST`.
- Go `int` and `uint` follow the `int64` and `uint64` rule, in the bridge and in the `.d.ts`.
- `TextDecoder` stays UTF-8 only for v1.
- The `tsc` check may download TypeScript at test time. CI handling is deferred to M3.
- Accepted and written into `DESIGN.md`:
  - the example module is `app:geo` (with the named `DistanceArgs`);
  - host errors and limits "reject" rather than "throw";
  - `Host.DefineModule` and `Host.Module`;
  - panics in `Host.Go` work poison the sandbox.

## Environment notes for the next agent

- **Go:** go1.27.5 is installed at `~/.local/go/bin` and is not on PATH. Run `export PATH=$HOME/.local/go/bin:$PATH` first. Other toolchains live under `~/go/pkg/mod/golang.org/toolchain@*`.
- **Commands:** `go build ./... && go vet ./... && go test -race -p 2 ./...`. CLAUDE.md asks for low parallelism with Ekuma.
- **Repeat runs** are worth doing for concurrency changes: `go test -race -p 2 -cpu 1,2,4 -count=3 ./...`. M0 found a race this way that a single run missed.
- **`tsc`:** `host.TestDemo2DTSTypeChecks` runs `npx --yes --package=typescript@7.1.2 -- tsc`, which downloads TypeScript on first use. Set `AJAR_TSC=/path/to/tsc` to use a local compiler. The test skips without Node or when npx cannot fetch TypeScript, and fails if `AJAR_TSC` is set but cannot run. Node v24 is at `~/.nvm/versions/node/v24.18.0/bin`.
- **esbuild (M0 spike only):** `go run ./spike/m0probe -esbuild=<path>` bundles a TypeScript sample with the design's flags. esbuild 0.28.2 was taken from the local npx cache (`~/.npm/_npx/*/node_modules/esbuild/bin/esbuild`); it is not a project dependency.
- **Leak checks:** call `internal/leakcheck.Check(t)` first in a test, before registering the cleanups that close sandboxes. Tests that use it must not run in parallel.
- **Pitfall: escapes.** Writing files with `\u` escapes through some editors turns them into literal characters, including byte-order marks. Check the Go and JSON test data byte-for-byte after editing.
- **Pitfall: error wording.** `json/v2` error wording varies between runs; never assert on it.
- **Out of scope for M1, still open:** the `.d.ts` for platform globals is M3's `ajar types`.
