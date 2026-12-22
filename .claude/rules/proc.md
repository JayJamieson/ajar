---
paths:
  - "proc/**"
---

# proc

## Cgroups

- `Options.Cgroup` is the only memory, CPU or pids limit. It goes through `github.com/containerd/cgroups/v3`'s `cgroup2` package in the main module. Do not bring back an rlimit: it counts address space, which Go reserves far ahead of use, and its deaths arrive as runtime fatal errors that have to be guessed at.
- The child starts inside its cgroup through `SysProcAttr.UseCgroupFD` (clone3 `CLONE_INTO_CGROUP`, kernel 5.7+). Its cgroup is `<Parent>/ajar-<parent pid>-<n>`, with `memory.max`, `memory.swap.max` 0, `memory.oom.group` 1, `cpu.max` and `pids.max`. There is no `memory.high`: at 192 MiB under a 256 MiB max it throttled a script until its deadline killed it 21 s later (measured).
- A cgroup counts written pages, page cache included, not address space. A child under 64 MiB maps 1.7 GiB or more. Do not rely on a large allocation that the script never writes being free. The Go runtime zeroes a new large span in full when part of it reuses heap pages freed earlier, so 256 MiB that a script never wrote was charged in 4 of 300 runs, and in 15 of 300 under `-race` (measured). `TestCgroupCountsWrittenPages` checks only what holds. An out-of-memory death is a SIGKILL with nothing on stderr.
- The parent reads `memory.events` (`oom_kill`, `oom_group_kill`) and `pids.events` (`max`) once, after the reap. A memory death needs a SIGKILL and an OOM count. A pids death needs a `max` count and a fatal line, and is never classified as memory.
- Before `Close` returns, the parent writes `cgroup.kill`, waits up to `Grace` for every process in the cgroup to exit, and removes it. An empty `cgroup.procs` is not enough. A process leaves it when its last thread starts to exit, before `exit_mm` frees its memory, and it becomes a zombie only later. So `group.remove` also waits until each pid it saw is a zombie, is gone, or belongs to another cgroup (a reused pid). After `Close`, nothing the child started is running. A zombie may stay until its new parent reaps it. `TestCgroupCloseWaitsForExit` uses a helper with 1 GiB written, which outlived the old wait in 4 of 120 runs. Each new cgroup sweeps `ajar-<pid>-*` siblings whose pid is dead.
- `Parent` must be delegated, writable and free of processes (the no-internal-process rule gives EBUSY otherwise). A root-owned cgroup gives EACCES. A user's own systemd scope works with or without `Delegate=yes`. As root, `NewChild` enables controllers in every ancestor up to `/sys/fs/cgroup`, systemd's included.
- The child's Go runtime sizes GOMAXPROCS from `cpu.max`, never below 2. `pids.max` of 8 or less fails during start-up, and 10 or more works without `-race`.
- `-race` inflates both limits: ThreadSanitizer's shadow pages count against `memory.max`, and its threads against `pids.max`. Size test limits for it.
- Off Linux, `Cgroup` fails with `errors.ErrUnsupported`. `proc` must still build for js/wasm, plan9, darwin and windows.
- A cgroup adds about 1 ms per child: 0.4 ms to make and 0.7 ms to remove (measured).

## Classifying a death

- Only the child's fd 2 classifies its death. `Main` points `os.Stderr` and the `log` package at a dup of fd 1 and leaves fd 2 to the Go runtime, the race detector and cgo. A script that reaches the console or a logger can then neither forge a fatal line nor bury one.
- The parent keeps the first line matching `^fatal error: `, `^panic: `, `^runtime/cgo: `, `^SIG[A-Z0-9]+: ` or `^==\d+==ERROR: ThreadSanitizer`, up to 4 KiB.
- `Exit().Reason` is decided in this order: the parent killed it, a memory kill, a pids death, `Close`, a poisoning, a fatal line, otherwise `Exited`.
- `Done` closes only after the reap, the cgroup's removal and every goroutine's exit, and `Exit` is set before it closes.

## Lifecycle

- The child is the consumer's own binary, marked by `AJAR_PROC_CHILD=1`. On Linux it is `/proc/self/exe` with `os.Args[0]` as argv[0], so a deploy that replaces the file on disk does not change what new children run. Elsewhere it is `os.Executable()`. `Options.Path` overrides both. `New` fails inside a child, so a child cannot start children.
- The parent learns of a death from wait(2), not from end of file, because a process the child started may hold the pipes. fds 3 and 4 are close-on-exec for the same reason. After the reap, the reply pipe gets `Grace` to drain.
- `StartTimeout` bounds the time from start to `Main`'s first frame, which covers package init but not the `Builder`. Zero means 3 s, 12 times the slowest start measured (250 ms under `-race` with 16 children starting at once). The child reads its request pipe before the `Builder` runs, so `Close` or the parent's death ends a child whose `Builder` hangs, `Grace` later.
- A `Load` or `Call` left unanswered `Grace` after its context or `CallTimeout` ends is killed. A request made while `Run` is in flight is killed only for its context, because it may be waiting in the child for Run's current event. `Run` is never killed. `CallTimeout` plus `Grace` saturates instead of overflowing.
- The child catches SIGINT, SIGTERM and SIGHUP and stays in the parent's process group, so a terminal's Ctrl-C leaves shutdown to the parent.
- Context values do not cross to the child. Cancellation and deadlines do, and the cancel frame carries the caller's cause text.

## The wire

- A frame is two 4-byte big-endian lengths, then JSON, then a raw payload. The total is capped at 64 MiB and checked before anything is allocated.
- `Params`, arguments, results and log records travel in the payload byte for byte, never re-encoded or HTML-escaped, so a result costs the parent one copy.
- A request or result over the cap is an error that does not poison. A bad frame from the child kills it.
- Console records cross to `Options.Log`, with each text cut to 64 KiB at a UTF-8 boundary. A `*sandbox.ScriptError` keeps its type at any size, with `Message` and `Stack` cut the same way. `Options.Log` is wrapped in `internal/safelog`.

## Testing

Memory tests allocate fast, and the cgroup tests skip without `$AJAR_CGROUP_PARENT`. Run them with `scripts/cgroup-test.sh -race -p 2 ./proc`, which runs `go test` as a transient systemd service capped at 4 GiB, with `Delegate=yes` and `DelegateSubgroup=main`. It does not use a scope, because moving the scope's shell into `<scope>/main` failed with EINVAL for root on CI's Ubuntu 26.04 (systemd 259). It needs systemd 254 or later.
