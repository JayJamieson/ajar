# ajar

ajar is a Go library for running JavaScript on Ekuma, a pure-Go engine, plus the `ajar` CLI. It supplies what Ekuma lacks: an event loop, web globals, typed host modules, Go primitives for scripts, module sources, limits, child-process sandboxes, and record and replay. It is not an actor system, request server or storage layer. Consumers build those, and `examples/` shows how.

Read `ARCHITECTURE.md` for the layers, the call path and the sandbox lifecycle. Files in `.claude/rules/` load area-specific facts when you work on matching paths.

## Commands

ajar needs Go 1.27. If `go version` shows an older Go, put 1.27 first on `PATH`. On the owner's machine that is `export PATH=$HOME/.local/go/bin:$PATH`.

- Build and vet: `go build ./... && go vet ./...`
- Test: `go test -race -p 2 ./...`. Keep parallelism at `-p 2`.
- Require the TypeScript checks: `AJAR_REQUIRE_TSC=1 go test -race -p 2 ./...`. Without it, the `tsc` tests skip when Node is missing. CI sets it. `AJAR_TSC=/path/to/tsc` uses a local compiler instead of `npx`.
- Run the CLI: `go run ./cmd/ajar -C <dir> <command>`.

## Ground rules

- Use stock Ekuma through its public API only. Never fork or patch it, and never import its `internal/` packages.
- Never block a sandbox's owner goroutine. Every blocking operation is a promise that a separate goroutine settles through `Host.Go` or `Host.GoWait`.
- Release everything on `Close` and when a sandbox is poisoned. No goroutine, lock, permit or child process may outlive it.
- Every test that starts a sandbox calls `leakcheck.Check(t)` first, before registering cleanups that close sandboxes. Such tests must not run in parallel.
- Every Go, JavaScript and YAML file starts with an SPDX header, `SPDX-License-Identifier: MIT` in that file's comment syntax. ajar's own Markdown files have none.
- Dependencies are the standard library, Ekuma, `golang.org/x/net` and `golang.org/x/text`, `github.com/containerd/cgroups/v3` for `proc`'s cgroup limits, and, in `cli` only, the AWS SDK for Go v2 and `golang.org/x/term`. Ask before adding any other.
- Library modules use the `ajar:` prefix. Consumer host modules use another prefix, `app:` by convention.
- Prefer small commits, one concern each. Do not commit generated files or build output.
