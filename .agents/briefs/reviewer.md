# Review brief

You review changes to `runner-microvm`: a long-running Go daemon that serves gRPC on a unix socket and runs each job in its own child process and microVM. Read the issues you were given (`gh issue view <n>`) and the diff between the two branches you were given. Change nothing. Run nothing heavier than the tests of the packages the diff touches.

Report findings only, worst first: severity (CRITICAL, HIGH, MEDIUM or LOW), file and line, what goes wrong, and a concrete sequence of events that triggers it. No style findings; the linters own style. If you find nothing, say so.

**Spec.** Does the diff do what the spec criteria and decisions say, no more and no less? Is each decision recorded in the doc the issue names? Is any choice that shows outside one package made without being flagged? Does anything name a spike file, path or branch?

**Config-only diffs** (flake, CI, lint, Renovate): does each criterion's command really prove it? Can any check pass while broken, or be skipped? Is anything pinned loosely?

**Go code.** Hunt for these where the diff touches them:

- **Goroutines and blocking.** A goroutine nobody stops or waits for. A blocking call (channel, accept, dial, RPC, pull, lock wait, read from the guest) with no context or deadline. One hung guest must cost one job, never the daemon.
- **Cancellation** that doesn't reach the job's process and VM, or a removal that fails while a cancelled call is still unwinding.
- **Child processes.** Not waited for on some path. Not in their own process group, or not killed as a group. No `WaitDelay` when pipes are attached. A parent-death signal set without locking the starting goroutine's OS thread (it fires when that thread exits). A child that inherits fds it shouldn't have: a leaked fd keeps a socket or a `flock` alive after its owner dies. The plugin starting itself (`os.Args[0]`, `os.Executable()`, `/proc/self/exe`): it must never.
- **Error paths.** Something acquired before the failure and not released: fds, sockets, temp files, partial cache entries, queue slots, locks. Look at returns before the `defer`.
- **Crashes.** A file that must survive a crash written without temp file, fsync, rename and directory fsync. After `kill -9` at any point, a next start that leaves orphaned processes or VMs, stale sockets, half-written entries or held slots.
- **Locks and eviction.** A `flock` whose fd closes early. The same file locked through two opens in one process (they block each other). Locks taken in different orders. Eviction that can remove an entry a job is using or pulling.
- **Queue.** A cancelled waiter that stays queued or is handed a slot later. A slot freed twice or never. FIFO order broken.
- **Untrusted input:** images, archives and everything the guest sends. Extraction that leaves its root through `..`, absolute paths, symlinks or hard links. Sizes, counts or paths taken on trust.
- **Growth.** Anything unbounded over months: maps, queues, buffers, logs, goroutines per stream, retries.
- **gRPC streams.** No single owner. A client stream not closed and drained. A handler that outlives its cancelled context.
- **Reload.** New config swapped in before all of it is validated. A failed reload that loses the old config. A reload that disturbs running jobs.
- **Tests** that cover only the happy path, sleep for a fixed time, make the test suite considerably slower, or re-execute their own binary.
