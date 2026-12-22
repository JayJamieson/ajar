---
paths:
  - "gostd/**"
---

# gostd

## Release on close, poison and `free()`

- Every wait is a goroutine. A blocking method first tries the operation on the owner goroutine (`TrySend`, `tryAcquire` and so on). If that would wait, it starts a goroutine through `Host.Go` or `Host.GoWait`, which waits on a context that ends when the handle is freed, when the sandbox ends, or when `{ ctx }` is cancelled.
- `wait` passes `state.root` to `Host.Go` and `Host.GoWait`, never the JavaScript call's context. An operation that is not awaited outlives the `Call` that started it, as a goroutine does in Go. `TestPendingRecvReceivesWhileAlive` checks it.
- A goroutine that gets a lock or permits records the hold in the handle's view under `state.mu`, but only while the handle's context is live (`handle.keep`). If the handle has ended, it gives the hold back at once. `free()` and the cleanup release recorded holds under the same mutex, so each hold is released exactly once, even when it is acquired as the sandbox dies.
- The `Host.Cleanup` hook cancels every handle, releases holds, gives back unmatched `WaitGroup.add` counts, and waits for gostd's goroutines. `Close` therefore returns only after no pending `recv()` can take a value. A value a goroutine had already received at that moment is lost, as when a Go goroutine exits after receiving.
- `tryLock` and `tryAcquire` are synchronous and never see a `Host.Go` context. That is why release goes through `Host.Cleanup`, not through context cancellation alone.

## Locks and channels

- `Mutex`, `RWMutex` and `Semaphore` are one FIFO weighted semaphore with cancellable waits. A `Mutex` is 1 unit. An `RWMutex` read lock is 1 of 2^30 units and a write lock takes all of them. A waiting writer holds back readers that arrive after it. `sync.Mutex` is not used, because its `Lock` cannot be cancelled and unlocking an unlocked one is a fatal error.
- `Chan.Send` holds a read lock. `Close` first closes a `closing` signal that every blocked sender selects on, then takes the write lock and closes the Go channel. So a send on a closed channel returns `ErrChanClosed` and never panics, even when the close races it.
- `select` is one Go `select`, so a losing case never consumes a value. It takes the send locks of its channels in channel-id order, so two selects cannot deadlock.
- Operations that are not awaited run as separate goroutines, as in Go. Two un-awaited `send` calls on one channel may arrive in either order. Awaiting each keeps the order.
- `{ after: ms }` and `withTimeout(ms)` wait on the sandbox's `Clock` from a goroutine, not on the timer heap. A fake clock fires them when advanced, even while the sandbox is idle. `ajar:test`'s `advance` passes their due times in one jump.

## Self-deadlock detection

- A wait is `GoWait` work only when its handle is sandbox-allocated and its `{ ctx }`, if any, can be cancelled only by the sandbox. Such a context is not granted, not made by `withTimeout`, and has no ancestor that is. That covers `lock`, `rLock` and `acquire` on a sandbox-allocated `Mutex`, `RWMutex` or `Semaphore`, `wait` on its `WaitGroup`, a second `once.do` while the first runs, and `ctx.done`. Waits on granted primitives never count, because Go can end them.
- A lock wait's grant is recorded under the semaphore's own mutex, so the probe reads the same state as the grant and never sees a granted waiter as queued.
- A probe reports "not blocked" once its handle or `{ ctx }` has ended. A JavaScript `cancel()` or `free()` ends the context at once, but the waiting goroutine learns of it through `context.AfterFunc` on another goroutine. Without this check, a just-cancelled wait was a false stall in 14 of 60 stress runs. The sandbox makes the same check only for the context passed to `GoWait`, which for gostd is `state.root`, so gostd keeps its own.
- A JavaScript `WaitGroup.wait()` takes the counter's zero channel when it is called, on the owner goroutine, and the probe asks that channel. Reading the counter instead gave a false stall after `done(); add(1)` in one turn.
- Waits on channels (`send`, `recv`, `select`) are not detected and run until the deadline. Sandbox-allocated channels are real Go channels so that one Go `select` can mix them with granted ones. A goroutine that has just received looks the same as one still blocked until it reports back, so a probe in that window would report a false stall. Sound detection would need gostd's own channel type, which a Go `select` cannot combine with granted channels.

## Other rules

- When a sandbox ends with `WaitGroup.add` counts it never matched, gostd takes them off the counter and lets that many later `Done` calls pass without effect. The script may have handed the work to a Go worker that still calls `Done`, and without this the worker panics on a negative counter.
- The shim checks and Go trusts. `shim.js` checks every argument before it calls a native. Keep the checks in the shim when you add a method. A native that still gets the wrong type, which needs a script that replaced built-ins, throws `TypeError` instead of poisoning the sandbox. The shim keeps its own copies of `Number` and `Array.isArray` and builds arrays without `push` for the same reason.
- `Limits` covers sandbox-allocated primitives only, because Go owns a granted one's contents. A channel's capacity counts against `MaxElements` when it is allocated, and capacity is capped at 2^24 even without limits, because Go allocates the buffer at once. Buffered values count their JSON bytes until received. gostd calls are not charged to `limits.Call`, so a worker pool does not use up `MaxHostCalls`.
- Keys of a sandbox-allocated map are strings, finite numbers or booleans, compared by their JSON, so `1` and `"1"` differ. `keys()` and `entries()` are sorted by the key's JSON.
- `Install` calls `Host.Unreplayable`, because synchronous natives such as `unlock` and `tryRecv` read Go-side state that gostd's goroutines change, and a replay does not run those goroutines. Recording gostd would need journaling at gostd's own call boundary. It is not planned for v0.1.

## Testing

- After any change to waits or release, run `go test -race -p 2 -cpu 1,2,4 -count=30 ./gostd`. It takes about 90 seconds.
- `gostd/js_test.go` has `newGo(t, opts, script)`, which loads a script with a prelude that gives `go`, `name(f)` (the class of what `f` throws, or `"ok"`) and `tick()`.
