# M3 report: source, limits and CLI

M3 is done except one piece. The CLI cannot read an `"s3"` source from `ajar.json` yet, because that needs an S3 client and so a dependency decision. Both demo criteria pass under `go test -race -p 2 ./...`, and the library's `source.S3` is built, with no dependency. The plan was `docs/M3.md`. Decisions are in `docs/DECISIONS.md`, marked "(M3)".

Built and tested with Ekuma v0.6.0 (commit `f1a8b4b`) and go1.27.5 linux/amd64, on branch `m3-source-cli`, which sits on `m2-gostd`.

## What was built

| Package | What it is |
| --- | --- |
| `source` | `FS(fsys)` for `embed.FS`, `*zip.Reader` and any `fs.FS`. `S3(client S3Getter, bucket, prefix)` over a one-method interface, versioned by ETag. |
| `sandbox` | `Host.NextTimer()`, the due time of the earliest pending timer. `ajar:test` uses it to step the fake clock. |
| `platform` | `DTS()` declares the globals that `Core` installs. A test checks the declared names against what `Core` adds to a bare VM. |
| `gostd` | `GrantedDTS(grant)` declares `ajar:go/granted`. |
| `cli` | `Main`, `Run`, `WithModules` and `WithGrants`, plus `ajar.json`, the commands `run`, `call`, `check`, `types` and `test`, and the library modules `ajar:test` and `ajar:test/runner`. |
| `cmd/ajar` | The stock binary: `cli.Main()`. |
| `.github/workflows/ci.yml` | Build, vet and `go test -race -p 2 ./...` with the `tsc` checks required. It has not been run. |

## Demo criteria

```
=== RUN   TestDemo1TestFiresInterval
    demo_test.go:56: ajar test:
          timers.test.js
            interval fires every 10s     ok  (clock advanced 60s)
            channel send wakes receiver  ok
        2 passed
    demo_test.go:77: ajar test with a failing file:
          broken.test.js
            one is two  FAIL
              AssertionError: arithmetic: expected 2, got 1
                  at assertEqual (ajar:test:38:22)
                  at run (ajar:test:43:18)
          timers.test.js
            interval fires every 10s     ok  (clock advanced 60s)
            channel send wakes receiver  ok
        2 passed, 1 failed
--- PASS: TestDemo1TestFiresInterval
=== RUN   TestDemo2TypesCheckExamples
    demo_test.go:169: using Version 7.1.2
    demo_test.go:175: ajar types wrote:
        types/platform.d.ts
        types/ajar-host.d.ts
        types/ajar-go.d.ts
        types/ajar-test.d.ts
        types/ajar-go-granted.d.ts
        types/app-geo.d.ts
        types/game-world.d.ts
        types/app-pages.d.ts
--- PASS: TestDemo2TypesCheckExamples
ok  	github.com/JayJamieson/ajar/cli
```

1. **`ajar test` fires a 10-second interval** (`cli/demo_test.go`). `timers.test.js` sets a 10-second interval that records `performance.now()`, then calls `await advance(60_000)`. The test asserts six firings at 10 to 60 seconds, in order, and `ajar test` exits 0. Adding a file with a failing assertion makes it exit 1 and print the assertion's message.
2. **`ajar types` output type-checks the examples.** A consumer CLI built with `WithModules(app:geo, game:world, app:pages)` and `WithGrants(inbox)` writes eight `.d.ts` files. `tsc --strict --checkJs` accepts the design's worker pool, shared channel, typed binding, tick loop and the test file against them. It rejects a copy that passes a number where `spawn` wants a string. `TestExamplesRun` also runs the examples, through `ajar check` and through `ajar call crawl.js crawl`.

Demo 1 found a real bug on its first run. Every test file's generated runner entry had one name and an empty version. The process-wide compile cache keys on name and version, so the second file ran the first file's tests. The entry is now versioned by its contents.

Other tests cover:
- `run`, including the default entry, an uncaught timer error and a missing file;
- `call`, including bad arguments and a throwing function;
- `check`, with a missing import, a syntax error, an export that does not exist and an absent host module, all reported per file without running any code;
- `ajar.json` limits, `test.include`, unknown fields and an `"s3"` source;
- a test that poisons its sandbox, after which the file's remaining tests run in a fresh one;
- usage errors.

The whole module passes `go test -race -p 2 -cpu 1,2,4 -count=2 ./...`.

## Using the CLI

```text
$ ajar run hello.js
hello after 100ms
exit 0 · idle · 108ms

$ ajar call jobs.js sumSquares '[[1,2,3,4]]'
30
8ms

$ ajar check
ok    main.js
FAIL  missing.test.js
      Error: sandbox: module "lib/nope.js": openat lib/nope.js: no such file or directory
1 of 2 modules failed

$ ajar types -o types
types/platform.d.ts
...
```

Console output from `console.log`, `info` and `debug` goes to stdout. `warn` and `error` go to stderr, as do the summary line and the timing. Exit codes are 0 on success, 1 for a failing script or test, and 2 for a usage error. `-C dir` reads `ajar.json` from `dir`. Without `ajar.json`, the source is the directory, the entry is `main.js`, and tests are `**/*.test.js`.

A consumer's binary adds its own modules and shared primitives:

```go
func main() {
	cli.Main(
		cli.WithModules(geo, storage),
		cli.WithGrants(map[string]any{"inbox": inbox}),
	)
}
```

Tests import `ajar:test`:

```js
import { test, advance, assert, assertEqual } from "ajar:test";

test("interval fires every 10s", async () => {
  /** @type {number[]} */
  const fired = [];
  const id = setInterval(() => fired.push(performance.now()), 10_000);
  await advance(60_000);
  clearInterval(id);
  assertEqual(fired, [10_000, 20_000, 30_000, 40_000, 50_000, 60_000]);
});
```

Each test file runs in its own sandbox, with a fake clock at the Unix epoch and a fixed random seed, so a run repeats exactly. `advance(ms)` moves the clock to each pending timer's due time in turn. At each step it yields with a zero-delay timer, which fires after the timers due at that time. So an interval fires once per period, unlike a single jump, which fires a late interval once. `assertEqual` compares JSON.

## How the `tsc` check runs in CI

CI fetches TypeScript 7.1.2 through `npx`, using the runner's network, and sets `AJAR_REQUIRE_TSC=1`. With that set, a missing `tsc` fails the four `tsc` tests instead of skipping them. Both paths were checked locally. With Node available the checks pass, and without Node on `PATH` they fail. A runner without network sets `$AJAR_TSC` to a local compiler. I chose `npx` over a `package.json` so that the Go module carries no Node project, and the pinned version keeps runs repeatable.

## Contradictions and proposed changes

- **The tick-loop example calls `spawn` with three arguments.** The design's `game/main.js` calls `spawn("slime", x, ++wave)`. M1 decided that a host function takes one argument, and passing more rejects with `TypeError`. As written, the example fails at run time and under `tsc`. *Proposed change:* write it as `spawn({ kind: "slime", x, wave: ++wave })` with a `SpawnArgs` struct in Go. The M3 type check uses that form.
- **`Host.NextTimer` is new.** It settles the M0 open question about `advance` firing every occurrence, with no change to how the sandbox fires late intervals. It is marked for review, like M2's `Host.Cleanup`.
- **`ajar init` and `ajar repl` are not built.** The design's CLI table lists them. The M3 milestone row does not, so they were left out.
- **`ajar:test/runner` is importable.** The runner exports `count`, `name` and `run` from a library module so that `sandbox.Call` can reach a test file's tests without a new `Sandbox` method. A script can import it, which is harmless.

## Dependency proposal: an S3 client for the CLI

`source.S3` needs only an `S3Getter`, so the library has no new dependency. The question is what the stock `ajar` binary uses when `ajar.json` says `"source": { "s3": { ... } }`. Today it rejects that with "needs an S3 client, which this binary does not include". A consumer's own binary can already wrap any client in `S3Getter`.

I measured each option in a scratch module:

| Option | Adds to `go.mod` | Non-standard packages compiled | Credentials |
| --- | --- | --- | --- |
| A. Standard library only: GetObject with SigV4 signing, written in ajar (about 150 lines) | nothing | 0 | Environment variables only (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_REGION`), plus an optional endpoint for S3-compatible stores |
| B. `github.com/aws/aws-sdk-go-v2/service/s3` plus `.../config` | 18 modules: `aws-sdk-go-v2` core, `credentials`, `imds`, `sso`, `ssooidc`, `sts`, `signin`, `v4a`, `eventstream`, four internal modules, and `smithy-go` | 132 | The full AWS chain: profiles, SSO, IMDS and STS roles |
| C. `github.com/minio/minio-go/v7` | 18 modules, most from other authors: `klauspost/compress`, `cpuid`, `crc32`, `tinylib/msgp`, `google/uuid`, `rs/xid`, `zeebo/xxh3`, `go-humanize`, `gopkg.in/ini.v1`, `yaml`, and newer `golang.org/x/crypto`, `x/sys`, `x/net`, `x/text` | 59 | Environment variables and files, plus IAM |

**Recommendation: A.** A GET of one object needs only SigV4 for one request type. That is HMAC-SHA256 over a canonical request, well specified, with published test vectors. It keeps the "standard library plus Ekuma" rule. B gives the real AWS credential chain at the cost of 132 packages. C pulls in many unrelated authors and would also move the approved `x/net` and `x/text` versions. If the owner wants profile and SSO credentials in the stock binary, choose B. Otherwise A covers CI and container use, where credentials come from the environment.

Nothing is built for this yet. I'm waiting for the owner's choice.

## Open questions

- **The S3 client** (above).
- **Granted element types in `.d.ts`.** `GrantedDTS` types elements by kind, so a `Chan[Event]` is `Chan<any>`. Reusing `host`'s interface generator would give `Chan<Event>`. That generator lives in `host` and would move into `internal/bridge`.
- **Timers that gostd waits on are not stepped by `advance`.** `{ after }` in `select` and `withTimeout` wait on the fake clock directly, not on the sandbox's timer heap. `advance` passes their due times in one jump, and their promises settle once the goroutine reports back. A test that awaits the promise sees the right result.

## Environment notes for the next agent

- **Go and Node.** `export PATH=$HOME/.local/go/bin:$HOME/.nvm/versions/node/v24.18.0/bin:$PATH`.
- **Running the CLI.** `go run ./cmd/ajar -C <dir> <command>`. Tests drive it through `cli.Run` with buffers. See `ajar(t, dir, opts, args...)` in `cli/demo_test.go`.
- **Requiring `tsc` locally.** `AJAR_REQUIRE_TSC=1 go test ./...` makes the `tsc` checks fail instead of skip when TypeScript is unavailable.
- **M4 starting point.** `cli/demo_test.go`'s `examples` map and `exampleCLI()` hold the design's examples in their checked form, with fake host modules. M4's `examples/` can grow from them into runnable programs.
