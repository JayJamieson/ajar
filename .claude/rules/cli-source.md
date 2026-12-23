---
paths:
  - "cli/**"
  - "cmd/**"
  - "source/**"
  - ".github/**"
---

# cli and source

## The AWS SDK and x/term stay in `cli`

- Only `cli` imports the AWS SDK for Go v2. `source.S3` takes `S3Getter`, a one-method interface, so the library needs no SDK.
- Only `cli` imports `golang.org/x/term`, for line editing and history in `ajar repl`. Its version is the one `golang.org/x/net` already requires, so adding it moved no other module.
- `source.TestLibraryGraphExcludesCLIDeps` checks that `sandbox`, `clock`, `platform`, `platform/intl`, `host`, `gostd`, `source` and `proc` stay free of both. Add any new library package to that list.
- `go.mod` lists the SDK for every consumer, but only programs that import `cli` download and compile it.

## Sources

- `Dir` opens files with `os.OpenInRoot`, so neither `..` nor a symbolic link can escape the root. A specifier without an extension is rejected before the source is read.
- An `S3Getter` must return an error that matches `fs.ErrNotExist` for a missing key. `S3`'s version is the ETag, or the content hash when there is none.
- Only `Load`'s entry module is fetched off the owner goroutine. Every import is fetched on it, so a slow source stalls the sandbox. Recommend bundling to one file for remote sources, and keep `source.Source`, `source.S3` and the CLI's S3 config saying so.
- An import that escapes the source root reaches Go as a `*sandbox.ScriptError` named `Error`. There is no sentinel for it yet.

## ajar.json and S3 in the CLI

- `ajar.json` is decoded with unknown fields disallowed. Without the file, the source is the directory, the entry is `main.js`, the entry function is `main`, and tests are `**/*.test.js`.
- The `"s3"` source takes `bucket`, `prefix`, `region`, `endpoint` and `pathStyle`. Credentials come from the standard AWS chain. The SDK's per-object debug line about missing checksums is turned off, because S3-compatible stores rarely send one.
- `ajar check` links only the entry for an S3 source. `ajar test` needs a directory source, because a bucket prefix is not listed.
- S3 tests use no network and no credentials. `cli/s3_test.go` runs against an `httptest` server through `offlineAWS(t)`, and the server checks that every request is SigV4-signed with the test key.

## Commands

- Exit codes are 0 on success, 1 for a failing script or test or a child that died, 137 for a child the kernel killed for its memory, 2 for a usage error, and 128 plus the signal's number when SIGINT, SIGTERM or SIGHUP stopped the command. `ajar repl` exits 0 at the end of its input, whatever its entries did. `console.log`, `info` and `debug` go to stdout, and `warn` and `error` to stderr. The summaries of `ajar test` and `ajar check` go to stdout. `run`'s exit line and `call`'s timing go to stderr.
- `ajar run` loads `ajar-run.js`, a generated module that imports the entry and calls the entry function once `Run` starts. Make no `Load` or `Call` between that `Load` and `Run`. Both fire due timers, and a timer that throws outside `Run` is only logged, so the command exited 0 for a script that fails today (`TestRun`'s `throws.js`).
- Under `ajar run`, the entry is an import of `ajar-run.js`, so it is fetched on the owner goroutine. Nothing has run yet then, so no timer waits on the fetch.
- The entry function waits on a `Host.GoWait` promise that settles once the context of the `Load` that called `begin` ends, which is when `Load` returns. Ekuma gives a native the context of the active `Evaluate`, which is `Load`'s. Without the gate, a step inside `Load`, after an entry's top-level await, could start the function under `Load`'s deadline. A mutation without the gate did not fail in 60 runs, so the gate rests on that reasoning, not on a failing test. `blocked` reports true until `Load` returns, so a stalled top-level await still returns `ErrStalled`. The gate needs nothing from Go, so it works the same in a child process.
- Only an integer from 0 to 255 returned by the entry function becomes the exit status. Any other value is ignored. `ajar-run.js` re-exports `status` from `ajar:run`, and the CLI reads it with one `Call` after `Run` returns, when no timer is pending. That is how the status crosses from a child.
- A named `-export` or `run.export` that is not an exported function makes `ajar-run.js` throw a `TypeError` with a fixed message, which the CLI turns into a usage error. That works in a child too.
- Every test file runs in its own sandbox with a fake clock at the Unix epoch and a fixed random seed. A test that poisons its sandbox gets the file's remaining tests run in a fresh one.
- `advance(ms)` moves the fake clock to each pending timer's due time in turn, using `Host.NextTimer`, and yields with a zero-delay timer at each step. `{ after }` and `withTimeout` in `gostd` wait on the clock directly, so `advance` passes them in one jump.
- The generated runner entry for a test file is versioned by its contents. The compile cache keys on name and version, so an unversioned entry once made the second file run the first file's tests.
- `ajar:test/runner` is importable, so `Sandbox.Call` reaches a file's tests without a new `Sandbox` method.
- Drive the CLI in tests through `cli.Run` with buffers. `cli/examples_test.go` has an `ajar(t, dir, opts, args...)` helper.

## init, version and repl

- `ajar init` creates each file with `O_CREATE|O_EXCL` and never overwrites one. A kept `ajar.json` whose entry is not `main.js` gets a note. The scaffold's `main.js` exports `main(args)` and does nothing at import, so `ajar run -- name` shows the entry function and a test may import it. Its file list for `types/` is `options.typeFiles`, shared with `ajar types`. `TestInitThenTestAndRun` keeps `init` then `test` passing, and `TestInitTypeChecks` runs `tsc -p jsconfig.json` on the scaffold.
- `ajar init -go` (`cli/initgo.go`) adds `goScaffold`, `go.mod` and `types/app-text.d.ts`. The generated `main.go` calls `cli.Main` first, for `ajar run`'s limit flags. `textDTS` is a fixed copy, because the ajar binary lacks `app:text`. `TestInitGoProject` builds the scaffold against this checkout through a `replace`, with `GOPROXY=off`. It copies the checkout's requirements and `go.sum` instead of running `go mod tidy`, which needs test dependencies of dependencies that a cold module cache, as in CI, lacks. It runs `test`, `run` and `version`, and compares `textDTS` with the project's own `types` output. Under `scripts/cgroup-test.sh` it also runs `run -memory 256M`, which checks that `app:text` reaches the child. `TestInitGoTypeChecks` runs `tsc` on the scaffold.
- `requiredAjar` pins `go.mod` to the binary's own ajar only when a proxy can serve it: a release from `go install`, or an embedding program's unreplaced dependency. For a build without a version, from an untagged commit, or with changes, `goMod` writes no `require` line, because `go.mod` rejects `latest`, and `go mod tidy` adds the latest release. Init runs `go mod tidy` only on a `go.mod` it created, so plain `ajar init` never uses the network. `options.noTidy` turns it off for tests.
- `go run . run -memory ...` cannot use a `systemd-run --scope`, because the `go` command stays in the scope, so ajar is not alone there. Build the program and start the binary in the scope.
- `ajar version` and `-version` (`cli/version.go`) run before `loadConfig`, so a broken `ajar.json` does not stop them. They read only `debug.ReadBuildInfo`, with no linker flags. Go records a directory replacement's version as `(devel)`, which `ajarDependency` leaves out. `TestVersionText` uses fake `BuildInfo` values.
- `ajar repl` runs each entry as a sloppy direct `eval` inside the continuation the previous entry left (`replCode` in `cli/repl.go`). The root comes from an indirect `eval`, because module code is strict. The names `__ajar_keep` and `__ajar_src` are visible to user code. Every entry's first line starts with `replPrefix`, so `printError` subtracts its length from `<eval>:1:` columns. Eval code is a Script, so top-level `await` cannot work, and a `SyntaxError` in an entry that uses `await` gets a hint saying so.
- At most one background `Run` is active. It starts after each entry, and again after it ends with an uncaught error, which the sandbox has already logged.
- `Main` passes SIGINT to `Run` as a channel (`withInterrupts`), and SIGTERM and SIGHUP as the cause of `Run`'s context (`signalContext`). Every command but `repl` ends at the first interrupt, with a `signalError` cause, and then calls `options.release`, so a second Ctrl-C kills the program at once. `repl` takes each interrupt: during an evaluation it cancels the `Call` and the background `Run`, and at the prompt it clears the pending input. SIGTERM or SIGHUP ends `repl` like any other command. `Run` turns status 1 from a command whose context ended with a `signalError` into 128 plus the signal's number. `TestInterruptCancelsRun` and `TestReplKeepsInterruptsAndEndsOnSIGTERM` pin this.
- On a terminal, `repl` reads through `x/term`'s `Terminal`, raw only while a line is read, so Ctrl-C during an evaluation raises SIGINT. `ReadLine` returns `io.EOF` for both Ctrl-C and Ctrl-D, and a count of the Ctrl-C bytes read tells them apart. Output goes through the `Terminal`, which redraws the prompt.
- Prompts and the banner appear only on a terminal. Piped input is read as plain lines, so tests drive `repl` through `withStdin` from package `cli`.
- The goroutine that reads stdin may stay blocked on `os.Stdin` after the command ends, until the process exits. Tests use readers that reach EOF.

## ajar run in a child

- `-memory`, `-cpus`, `-pids` and `-cgroup-parent` run the script through `proc` with `Options.Cgroup`. Any one turns it on, and the rest take their defaults: 512M, 2 CPUs and 128 pids. A 1000-actor script peaked at 51 MiB and 14 threads and used 1.3 CPUs, and an allocation-heavy one ran 29% slower under 1 CPU but no slower under 2 (measured).
- `Main` calls `proc.Main` first, so the child is the same binary with the same `WithModules` and `WithGrants`. A program that embeds the CLI must call `cli.Main` as the first thing in `main`. One that calls `Run` itself cannot use the flags, because its child never reaches `proc.Main`. `Run` sees proc's `AJAR_PROC_CHILD` mark and fails at once with a line naming `cli.Main`, so the parent does not wait out `StartTimeout`. Keep that check and the README's embedding section saying this. The cli tests' `TestMain` calls `ServeChild` from `export_test.go`.
- The child reads `ajar.json` itself from the absolute directory in its params, and its console records cross to the parent's `consoleHandler`. Its params also carry the entry, the entry function and the arguments (`childParams.Run`), so it loads the same `ajar-run.js` as an in-process run. `TestRunInAChildCallsTheEntryFunction` checks the arguments, the exit status and a missing `-export`.
- Without `-cgroup-parent` or `$AJAR_CGROUP_PARENT`, ajar first looks for a unit with `Delegate=yes` and `DelegateSubgroup=main`: if its cgroup is named `main` and the parent holds no processes and is writable, it uses `<parent>/sandboxes` without moving. Otherwise it uses its own cgroup if it is the only process there and may write to it, as under `systemd-run --scope -p Delegate=yes -- ajar run`. It moves itself into `<cgroup>/main` and makes children under `<cgroup>/sandboxes`. `systemd-run --wait` is no substitute for a scope at a terminal: on Ctrl-C it exits and leaves the service running (measured). Under `scripts/cgroup-test.sh` the tests run in such a unit, so `TestRunWithoutDelegation` skips there and `TestRunInAChildFindsItsUnit` runs. Otherwise it fails with the `systemd-run` line to use. It never starts systemd itself.
- A parent killed with SIGKILL takes the child with it: the child sees its request pipe end and exits within `Grace` (200 ms measured).
- The cgroup tests skip unless `$AJAR_CGROUP_PARENT` is set. `scripts/cgroup-test.sh ./cli` sets it.

## tsc in CI

- CI sets `AJAR_REQUIRE_TSC=1` and fetches TypeScript 7.1.2 through `npx`, so a missing `tsc` fails the type-check tests instead of skipping them. Locally they skip without Node.
- `$AJAR_TSC` points the tests at a local `tsc`, for a machine without network. A set but broken `$AJAR_TSC` always fails.
- The module has no `package.json` on purpose. Pinning through `npx` keeps a Node project out of the Go module.
