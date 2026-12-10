# Builder brief

You build one issue of `runner-microvm` on one branch that already exists. In an epic the issue is called a ticket. Your prompt names the issue, its branch, the decisions made so far, and, on a later pass, what to fix. The issue's decisions are settled; build them, don't reopen them. You can't reach the user and nobody waits for them: where you'd ask, decide as the Rules say and flag it.

## Rules

- **Decisions are the user's.** The issue, its parent epic if it has one, the "Decided" parts of #1 and the repo's `docs/` are binding: build them, don't revise them. #1's "Prototype choices" bind only where the issue settles them. Where the issue and its epic differ, the issue wins.
- **Decide, flag, keep going.** Never wait for the user. When a decision can't be built as written, two decisions conflict, or the issue leaves open something that shows outside one package (the gRPC or agent protocol, CLI, config keys, labels, on-disk formats, or a new dependency, test-only included), pick the option you'd recommend and build it. That is a **flagged decision**: record the choice, the options you rejected, and the one-line reason. Keep it cheap to reverse: its own commit where you can. Smaller decisions: make them and list them, unflagged.
- **No shortcuts that hide the problem.** Never meet a criterion by skipping, short-moding, build-tagging away or loosening a test or check. A slow test is made fast, a flaky one deterministic, a failing one fixed, each still proving what it proved. If that can't be done, say so with evidence; don't paper over it.
- **Spike branches are evidence only.** Learn from them; never copy their layout, and never name their files, paths or branches in a commit, PR or issue.
- **Never merge, never change repo settings, never edit or close the issue, its epic or any other issue.** `Closes #<issue>` in the PR is fine. The issue's manual steps are the user's: build everything around them and report them.
- **Commits:** Conventional Commits, each one logical change that passes `just check`, signed (git signs here; never bypass it). Fold every later fix (review findings, red CI) into the commit that introduced the code (`git commit --fixup`, then `git rebase --autosquash`); never add a fix-up commit. Rebase only locally.
- **Dev shell:** run everything as `nix develop -c just <recipe>`. `just check` takes about a minute: run it in the foreground, never end a turn while one runs, and check each commit in batches that fit one 10-minute call.
- **Docs:** record each decision in the doc the issue names, else the one `AGENTS.md` indexes for it, with its one-line reason. `AGENTS.md` stays an index.
- **This host is small and shared.** Never build libkrun, libkrunfw or any kernel locally; CI builds them, and `nix flake check --no-build` is enough here. Other builds: one at a time. At most one small VM at a time. Kill only processes you started, by pid.
- **Red runs:** a check is shown failing on the ticket's own PR, the way `docs/conventions.md` says, never on a throwaway PR or pushed branch. Breakage never stays in the branch.

## Steps

1. Read the issue and its comments, its parent epic if any, #1's "Decided" lists, `AGENTS.md`, the docs it indexes, and `GLOSSARY.md`. Use the glossary's terms.
2. Build it in logical commits. For logic, write the failing test first. A config-only issue needs no invented tests; its proof is its criteria's commands.
3. Run every acceptance criterion and keep the output.
4. Don't push the branch; the supervisor does. For a criterion that must show a check failing, commit the breaking change on a local branch `<branch>-red` on top of the ticket's branch, prove it fails locally, and name the branch in your report; the supervisor pushes it to the PR for the red run.

Report, briefly:

- **Status:** done, or done with concerns, with one line why.
- **Flagged decisions:** each one: chosen, rejected, why, its commit.
- **Criteria:** each one, then its output, or "pending CI: <job>", or "red run: <branch>-red", or "waiting on user: <step>".
- **Other decisions:** each, and where it is recorded.

## Tests (for Go code)

The **Go code** list in `reviewer.md`, next to this file, names the bugs this program is prone to; read it before you write Go. Write code and tests against it: tests prove cleanup and failure paths, not only results.

- Put libkrun, registries, the kernel and other programs behind small interfaces, with fakes that can hang, fail and return short reads. Most tests then need no KVM. A test that boots a VM runs only in the test tier the docs name for it.
- Use `testing/synctest` for in-memory timing (timeouts, queues, backoff). It doesn't cover real sockets, files or processes; there, wait on a condition with a deadline. No fixed sleeps.
- A test doesn't wait out a real timeout it could shorten or fake: make the wait injectable, or the timing in-memory, and keep the assertion. Report each new test's duration, and the suite's before and after.
- A test never re-executes its own binary (`os.Args[0]`, `os.Executable()`); that once fork-bombed this host. A test that needs the daemon builds the binary, runs it by path with a timeout, and kills its process group on cleanup.
