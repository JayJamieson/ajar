---
paths:
  - "proc/**"
  - "spike/gcspanqueue/**"
---

# proc

## The memory limit

- The hard stop is `RLIMIT_DATA` at the child's start-up VmData plus `Options.MemoryLimit`. The child sets it on itself before it reads `Params`, so `Params` count against it. `debug.SetMemoryLimit` only paces the GC.
- `GOMEMLIMIT` alone stops nothing, because it is a soft limit. Alone at 256 MiB, it let the heap pass 1 GiB in 1.5 s (measured).
- An absolute `RLIMIT_AS` does not work. A bare Go program starts with about 1.2 GiB of address space but 76 MiB of VmData, so a 256 or 512 MiB `RLIMIT_AS` kills it before `main` runs (measured).
- A heap watchdog inside the child misses single large allocations, such as `new Uint8Array(2 ** 28)`. The rlimit catches them.
- Under `-race`, ThreadSanitizer's shadow memory counts against `RLIMIT_DATA`. Start-up VmData is 426 MiB against 72 MiB, so a script gets about a third of `MemoryLimit` as heap, and a memory death exits with status 66. Size test limits with that in mind.
- `MemoryLimit` is refused off Linux. `proc` must still build for js/wasm, plan9, darwin and windows.
- Processes a host function starts inherit the child's `RLIMIT_DATA` (inferred, not measured).
- A cgroup `memory.max` through `SysProcAttr.UseCgroupFD` also works, but needs a delegated, writable cgroup. It is a possible later option, not built.

## Classifying a death

- Only the child's fd 2 classifies its death. `Main` points `os.Stderr` and the `log` package at a dup of fd 1 and leaves fd 2 to the Go runtime, the race detector and cgo. A script that reaches the console or a logger can then neither forge a fatal line nor bury one.
- The parent keeps the first line matching `^fatal error: `, `^runtime/cgo: `, `^SIGSEGV: ` or `^==\d+==ERROR: ThreadSanitizer`, up to 4 KiB.
- For a child with a `MemoryLimit`, these also match `ErrMemoryLimit`: a Go or ThreadSanitizer out-of-memory message, `runtime/cgo: pthread_create failed`, and a SIGSEGV in `runtime.(*spanQueue).tryDrain`. A child the parent killed is never classified as out of memory.
- The `tryDrain` rule works around a Go 1.27 bug. The green-tea GC does not check a failed `sysAlloc` in `newSpanSPMC`, and `tryDrain` then writes through a nil ring. It hit once in 48 memory deaths at 64 MiB. `spike/gcspanqueue` reproduces it without Ekuma, in 12 of 300 children, and in 0 of 300 with `GOEXPERIMENT=nogreenteagc`. It is [golang/go#82667](https://github.com/golang/go/issues/82667), fixed by CL 867802 for Go 1.29. Remove the rule once ajar's minimum Go has the fix. The fixed runtime throws `fatal error: out of memory allocating GC span queue`, which the out-of-memory rule already matches, and a test case covers that line.

## Lifecycle

- The child is the consumer's own binary, marked by `AJAR_PROC_CHILD=1`. On Linux it is `/proc/self/exe` with `os.Args[0]` as argv[0], so a deploy that replaces the file on disk does not change what new children run. Elsewhere it is `os.Executable()`. `Options.Path` overrides both. `New` fails inside a child, so a child cannot start children.
- The parent learns of a death from wait(2), not from end of file, because a process the child started may hold the pipes. fds 3 and 4 are close-on-exec for the same reason. After the reap, the reply pipe gets `Grace` to drain.
- `StartTimeout` bounds the time from start to `Main`'s first frame, which covers package init but not the `Builder`. Zero means 3 s, 12 times the slowest start measured (250 ms under `-race` with 16 children starting at once). The child reads its request pipe before the `Builder` runs, so `Close` or the parent's death ends a child whose `Builder` hangs, `Grace` later.
- A `Load` or `Call` left unanswered `Grace` after its context or `Limits.Deadline` ends is killed. A request made while `Run` is in flight is killed only for its context, because it may be waiting in the child for Run's current event. `Run` is never killed. `Limits.Deadline` plus `Grace` saturates instead of overflowing.
- The child catches SIGINT, SIGTERM and SIGHUP and stays in the parent's process group, so a terminal's Ctrl-C leaves shutdown to the parent.
- Context values do not cross to the child. Cancellation and deadlines do, and the cancel frame carries the caller's cause text.

## The wire

- A frame is two 4-byte big-endian lengths, then JSON, then a raw payload. The total is capped at 64 MiB and checked before anything is allocated.
- `Params`, arguments, results and log records travel in the payload byte for byte, never re-encoded or HTML-escaped, so a result costs the parent one copy.
- A request or result over the cap is an error that does not poison. A bad frame from the child kills it.
- Console records cross to `Options.Log`, with each text cut to 64 KiB at a UTF-8 boundary. A `*sandbox.ScriptError` keeps its type at any size, with `Message` and `Stack` cut the same way. `Options.Log` is wrapped in `internal/safelog`.

## Testing

Memory tests allocate fast. Run them inside a memory-capped scope, for example `systemd-run --user --scope -p MemoryMax=4G go test -race -p 2 ./proc`.
