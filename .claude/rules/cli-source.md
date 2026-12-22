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
- `source.TestLibraryGraphExcludesCLIDeps` checks that `sandbox`, `clock`, `platform`, `platform/intl`, `host`, `gostd`, `source`, `limits` and `proc` stay free of both. Add any new library package to that list.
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

- Exit codes are 0 on success, 1 for a failing script or test, and 2 for a usage error. `ajar repl` exits 0 at the end of its input, whatever its entries did. `console.log`, `info` and `debug` go to stdout, and `warn` and `error` to stderr. The summaries of `ajar test` and `ajar check` go to stdout. `run`'s exit line and `call`'s timing go to stderr.
- `ajar run` loads `ajar-run.js`, a generated module that imports the entry and calls the entry function once `Run` starts. Make no `Load` or `Call` between that `Load` and `Run`. Both fire due timers, and a timer that throws outside `Run` is only logged, so the command exited 0 for a script that fails today (`TestRun`'s `throws.js`).
- Under `ajar run`, the entry is an import of `ajar-run.js`, so it is fetched on the owner goroutine. Nothing has run yet then, so no timer waits on the fetch.
- The entry function waits on a `Host.GoWait` promise that the CLI releases after `Load`. Without it, a step inside `Load`, after an entry's top-level await, could start the function under `Load`'s deadline. A mutation without the gate did not fail in 60 runs, so the gate rests on that reasoning, not on a failing test. `blocked` reports true until the release, so a stalled top-level await still returns `ErrStalled`.
- Only an integer from 0 to 255 returned by the entry function becomes the exit status. Any other value is ignored.
- Every test file runs in its own sandbox with a fake clock at the Unix epoch and a fixed random seed. A test that poisons its sandbox gets the file's remaining tests run in a fresh one.
- `advance(ms)` moves the fake clock to each pending timer's due time in turn, using `Host.NextTimer`, and yields with a zero-delay timer at each step. `{ after }` and `withTimeout` in `gostd` wait on the clock directly, so `advance` passes them in one jump.
- The generated runner entry for a test file is versioned by its contents. The compile cache keys on name and version, so an unversioned entry once made the second file run the first file's tests.
- `ajar:test/runner` is importable, so `Sandbox.Call` reaches a file's tests without a new `Sandbox` method.
- Drive the CLI in tests through `cli.Run` with buffers. `cli/examples_test.go` has an `ajar(t, dir, opts, args...)` helper.

## init and repl

- `ajar init` creates each file with `O_CREATE|O_EXCL` and never overwrites one. A kept `ajar.json` whose entry is not `main.js` gets a note. The scaffold's `main.js` exports `main(args)` and does nothing at import, so `ajar run -- name` shows the entry function and a test may import it. Its file list for `types/` is `options.typeFiles`, shared with `ajar types`. `TestInitThenTestAndRun` keeps `init` then `test` passing, and `TestInitTypeChecks` runs `tsc -p jsconfig.json` on the scaffold.
- `ajar repl` runs each entry as a sloppy direct `eval` inside the continuation the previous entry left (`replCode` in `cli/repl.go`). The root comes from an indirect `eval`, because module code is strict. The names `__ajar_keep` and `__ajar_src` are visible to user code. Every entry's first line starts with `replPrefix`, so `printError` subtracts its length from `<eval>:1:` columns. Eval code is a Script, so top-level `await` cannot work, and a `SyntaxError` in an entry that uses `await` gets a hint saying so.
- At most one background `Run` is active. It starts after each entry, and again after it ends with an uncaught error, which the sandbox has already logged.
- `Main` passes interrupts to `Run` as a channel (`withInterrupts`). Every command but `repl` ends at the first one. `repl` takes each one: during an evaluation it cancels the `Call` and the background `Run`, and at the prompt it clears the pending input.
- On a terminal, `repl` reads through `x/term`'s `Terminal`, raw only while a line is read, so Ctrl-C during an evaluation raises SIGINT. `ReadLine` returns `io.EOF` for both Ctrl-C and Ctrl-D, and a count of the Ctrl-C bytes read tells them apart. Output goes through the `Terminal`, which redraws the prompt.
- Prompts and the banner appear only on a terminal. Piped input is read as plain lines, so tests drive `repl` through `withStdin` from package `cli`.
- The goroutine that reads stdin may stay blocked on `os.Stdin` after the command ends, until the process exits. Tests use readers that reach EOF.

## tsc in CI

- CI sets `AJAR_REQUIRE_TSC=1` and fetches TypeScript 7.1.2 through `npx`, so a missing `tsc` fails the type-check tests instead of skipping them. Locally they skip without Node.
- `$AJAR_TSC` points the tests at a local `tsc`, for a machine without network. A set but broken `$AJAR_TSC` always fails.
- The module has no `package.json` on purpose. Pinning through `npx` keeps a Node project out of the Go module.
