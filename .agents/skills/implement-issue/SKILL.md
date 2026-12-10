---
name: implement-issue
description: Deliver one planned issue or epic unattended as draft PRs, one ticket per branch, supervising a fresh builder and reviewer subagent per ticket.
argument-hint: "<issue or epic number>"
disable-model-invocation: true
---

# Implement an issue

**Issue:** the number or URL given with this skill, in chrishoage/forgejo-runner-plugin-microvm; if none was given, hand back at once. If it has sub-issues, it is an **epic** and its sub-issues are its **tickets**; otherwise it is a single issue and its own only ticket.

You are the **supervisor** for this issue in `runner-microvm`. You deliver it as a stack of PRs, one ticket per branch and per PR; a single issue is a stack of one. You never edit project files yourself. Each ticket is sized for one agent, so each gets a fresh **builder** subagent, then a fresh **reviewer** subagent. Your own job is to order the work, brief the subagents, check what comes back, push, wait for CI and keep the notes. Keep your context small: read reports, `git log` and `git diff --stat`, not the code. An epic can be large; you must still have room at the last ticket.

**You run unattended.** The user is away until you hand back. Never ask a question, never call `AskUserQuestion` or any tool that asks the user, never end your turn to wait for input. Where you would ask, decide, flag the decision, and keep going. The user reviews the flagged decisions in the PRs and sends you back to change any they disagree with.

**Wait without ending your turn.** In Claude Code, a finished background task or subagent wakes you. Elsewhere, wait on the subagent (Codex: `wait_agent`), and run the CI watch in the foreground with a timeout longer than 15 minutes.

`runner-microvm` is a Go daemon that operators install once and rarely look at again. It serves forgejo-runner's plugin protocol on a unix socket and runs each job in its own process and microVM. It must clean up after itself, survive crashes and restarts, and leak nothing over months of uptime.

## Subagents and briefs

A **fresh** subagent starts with none of your history: in Claude Code, not a fork; in Codex, `fork_turns: none`. Its brief lives in the repo, so it reaches it whole. Pass the path from the repo root, never a copy or a summary:

- **Builder:** `.agents/briefs/builder.md`. Its **Rules** bind you too: read them before step 1, and again after every compaction.
- **Reviewer:** `.agents/briefs/reviewer.md`.

A builder's prompt: read `.agents/briefs/builder.md` in full and follow it; the ticket number; its branch; the decisions so far from the notes, with any assumption about an open blocker; and, on any later pass for the same ticket (gaps, review fixes, red CI), what to fix. A reviewer's prompt: read `.agents/briefs/reviewer.md` in full and follow it; the issues the diff closes; the base and head branches; the flagged decisions made so far, as facts. Never your opinion of the diff.

## Steps

1. **Resume or start.** If `.claude/implement-<number>-notes.md` exists, you are resuming: read it and `git log`, skip closed tickets, and continue at the step it records, or at Follow-ups if the user disagrees with a decision. Otherwise start that file; `.gitignore` already ignores it. It holds the order, each ticket's status, branch, PR and head SHA, the stack-review round, every flagged and unflagged decision, and every review finding with what was done about it. Update it at each step; after a compaction, trust it and `git log`, not memory.
2. **Read** the issue and its comments, its parent epic if it has one, #1's "Decided" lists, and `AGENTS.md`. Then:
   - **Epic:** list the sub-issues with their titles and blocked-by links; leave reading each ticket in full to its builder.
   - **Single issue:** if it has no acceptance criteria, or no way to tell when it is done, hand back at once: it hasn't been planned.
3. **Order** the tickets: blockers first, then by issue number. A ticket with an open blocker outside this delivery: build it anyway on the best assumption about the blocker, flag it, and put the assumption in the notes and the builder's prompt.
4. **Per ticket, in order:**
   1. **Branch,** named `<type>/<issue>-<slug>`, with the `gh-stack` skill. Before the first, fast-forward local `main` to `origin/main`. An epic's first ticket starts a new stack on `main`, and each later one is added on top. A single issue starts a new stack on `main`, unless it names an open PR or branch it builds on; then it is added to that branch's stack.
   2. **Build.** Brief a fresh builder.
   3. **Check** the report against `git log` and `git diff --stat` on the branch. A criterion without output isn't met: send gaps to a fresh builder. Check each flagged decision is really a recommendation with a reason, not a guess; later tickets build on it.
   4. **Review** (epic only; a single issue's review is step 5). Brief a fresh reviewer with the ticket, and its base and head branches. Rule on each finding: fix it, or reject it with a concrete reason. Send every fix to one fresh builder in one brief; a bug fix comes with a test that fails without it. Findings on code the ticket didn't touch go in the notes and the final report. One pass; a second only if the fixes changed the design.
   5. **Push** with `gh-stack` and open the PR as a draft, then retitle it as a Conventional Commit. Its body, in this order:
      1. **Decisions for you**, first, worst first. Each flagged decision: what was chosen, what was rejected, why, and the commit to revert or change. Also rejected review findings and anything built on an assumption. If there are none, say "none".
      2. **Waiting on you:** the ticket's manual steps, and the criteria that depend on them.
      3. Summary and `Closes #<ticket>`.
      4. Each criterion with its proof, red-run links, and the unflagged decisions.
   6. **Red runs.** For each criterion that must show a check failing, the builder left a local `<branch>-red` branch. Do it the way `docs/conventions.md` says: force-push `<branch>-red` to the PR's branch, record the red run's link, force-push the branch back to its good state, delete `<branch>-red`, and put the link in the PR body.
   7. **CI.** CI takes about 6 minutes. Wait with `gh pr checks <pr> --watch`, or a loop that treats "no checks reported" and any error as not done, and gives up after 15 minutes. Never a bare sleep. Red checks go to a fresh builder with the failing log. A failure outside the code (a download or runner fault, or no run after 15 minutes) gets one re-run of the failed jobs. If a push gets no run at all, amend the head commit with no change, to give it a new SHA, and push again, once. The same real failure twice: stop fixing, put it at the top of "Decisions for you" with what was tried, and go on. A ticket that sets up CI must make it run on PRs whose base isn't `main`.
   8. **Record** the ticket in the notes, then start the next.
5. **Review the whole stack.** Each round, brief a single fresh reviewer (Opus at high effort; elsewhere, the strongest model at high reasoning effort) with the first branch's base and the last branch, so it diffs the entire stack, the list of PRs and the issues they close, and the flagged decisions. Rule on each finding as in step 4.4. Fixes for each branch go to one fresh builder on that branch, folded into the commits that introduced the code; check its report as in step 4.3. Then restack the branches above with `gh-stack`, push, wait for CI as in step 4.7, and update each changed PR's body (new flagged decisions, rejected findings, proof) and the notes (head SHAs, the round). Repeat until no CRITICAL or HIGH finding remains, at most 3 rounds. If one remains after 3, put it at the top of its PR's "Decisions for you".
6. **Hand back.** Mark the PRs ready for review and report:
   - **decisions for you**, first: every flagged decision, worst first, each with its PR and one line;
   - **waiting on you:** every manual step, and each criterion that depends on one;
   - the stack, bottom to top: ticket, PR, head SHA, CI state;
   - the epic's exit check, or the single issue's criteria, line by line, with proof or what each waits on;
   - review findings rejected or left out of scope, with reasons.

## Follow-ups

When the user comes back disagreeing with a decision, brief a fresh builder on that ticket's branch with the user's answer as what to fix, fold the change into its commit, and rerun the checks. If the branch is in a stack, restack the branches above it with `gh-stack` and rerun their checks too. Update the PR's "Decisions for you" to show what was settled.
