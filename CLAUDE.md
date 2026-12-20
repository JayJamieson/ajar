# ajar: primitives for running JavaScript on Ekuma from Go

Read `docs/DESIGN.md` first. It is the plan, and this file only says how to work on it.

## What this is
A Go library of primitives (sandbox, platform globals, typed host bindings, `gostd` Go primitives for JS, source loading, limits) plus a small CLI. It is NOT an actor system, request server or storage layer. Consumers build those; `examples/` shows how. Do not add a kernel, store, scheduler or pool to the library.

## Ground rules
- Stock Ekuma only (`github.com/hajimehoshi/ekuma`). Never fork, vendor-patch or import `internal/` packages. Use only its public API.
- Ekuma needs Go 1.27. Pin it to one commit in `go.mod` and record the commit in `docs/ekuma-pin.md`.
- The design doc's Ekuma API claims come from reading source, not from compiling. Treat every signature as unverified until the code builds. If reality disagrees with the doc, trust reality, fix the code, and write the correction into `docs/DECISIONS.md` (one line each).
- Every file starts with an SPDX header (`// SPDX-License-Identifier: MIT` unless the owner changes the licence).
- Standard library plus Ekuma only for core packages. Ask before adding any other dependency.
- Never block the VM goroutine. Every blocking operation is a promise that a separate goroutine completes through the sandbox's completions channel.
- All Go primitives exposed to JS must be released on `Close` and when the sandbox is poisoned: no leaked goroutines, locks or permits. Add a goroutine-leak check to the tests.

## Commands
- Build and vet: `go build ./... && go vet ./...`
- Test: `go test -race -p 2 ./...`
- Keep parallelism low (2 cores) when running Ekuma itself.

## Workflow
- Work one milestone at a time, in order (M0 to M5 in the design). Stop at the end of each milestone, show its demo criterion passing, and wait for review.
- Start with `docs/M0.md`. Do not start M1 until M0's report is reviewed.
- Prefer small commits, one concern each. Do not commit generated files or build output.
- Contract decisions are in the design's Contracts section. Do not change one silently: propose the change in `docs/DECISIONS.md` and keep going with the existing decision unless told otherwise.

## Naming
The library is `ajar` ("AJAR Just Adds Runtime"), module path `github.com/JayJamieson/ajar`, CLI `ajar`, library host-module prefix `ajar:`, config file `ajar.json`. Its availability was checked only against GitHub repo names. Before the first release, check pkg.go.dev and npm.
