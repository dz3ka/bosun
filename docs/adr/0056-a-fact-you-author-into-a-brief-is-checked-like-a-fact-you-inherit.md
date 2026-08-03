# ADR-0056: A fact you author into a brief is checked like a fact you inherit

- **Status:** Accepted · extends [ADR-0021](0021-baseline-claims-are-verified-against-history.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
The `/ship resume` clause — hardened twice, most recently by
[ADR-0021](0021-baseline-claims-are-verified-against-history.md) — makes the orchestrator re-check
every load-bearing fact it *inherits* before repeating it in a sub-agent brief: symbols, paths,
`file:line` refs, DONE claims, and the past side of any delta. It says nothing about facts the
orchestrator writes fresh, on the implicit theory that a fact authored this session cannot yet have
decayed.

M6 shows the theory is right about decay and wrong about the failure. **An authored fact does not go
stale; it can simply never have been true.** One WP8 brief carried three of them: a dashboard
template variable named `name` (it is `app`), "the goldens pin this" pointing at
`internal/controller/testdata/` (no such directory), and — worst — a prescribed `git diff --stat` to
prove an embedded dashboard file had been restored byte-for-byte. `internal/controller/dashboards/`
is **untracked**, so that command prints nothing whatever the file's contents. All three were caught
by the implementer, which is where the resume rule already says catching is too late; the
orchestrator caught none.

The third is a different animal from the first two. A false statement in a brief is at least visible
to a sub-agent reading carefully. **A verification command aimed at the wrong kind of target
manufactures a green result** — it does not mislead the agent, it converts the check into a rubber
stamp and then reports success. The implementer substituted a `sha256` compare on its own initiative.

Fourth occurrence of the shape (`2026-07-31-m2b-run-pane`, `2026-07-31-bosun-m4a-gitops`,
`2026-08-02-payment-rail-preview-caller`, whose retro pre-authorized proposing on a third). The
source is retro `2026-08-03-bosun-m6-observability-golden-path`.

## Decision
The "Every brief states:" bullet under **Sub-agent hygiene** in `~/.claude/skills/ship/SKILL.md`
gains the symmetric rule: facts the orchestrator *authors* get the same cheap check against the tree
that the resume rule demands for carried claims — every identifier, path, `file:line` and "X pins
this" claim, before the brief goes out. And explicitly: **a prescribed verification command is a fact
too**, so its target must be confirmed to exist and be tracked, "or you will hand a sub-agent a check
that cannot fail (`git diff --stat` on an untracked path proves nothing)."

One file, one bullet. The resume rule is untouched — it held perfectly this session and its scope was
never the problem.

## Alternatives considered
- **Make the sub-agent verify its own brief first.** Rejected: that is precisely what happened here,
  and it worked because this implementer was careful. It also pays the check once per agent instead
  of once per fact, and each agent rediscovers the same error independently with no path back into
  the brief that spawned it.
- **A brief-reviewing agent, or a pre-flight checklist phase.** Rejected: the same Sub-agent hygiene
  section bans spawning two agents to watch each other, and rightly — the check here is a `grep` and
  a `git ls-files`, not a reading task worth a context window.
- **Ban `file:line` refs and prescribed commands from briefs.** Rejected as too blunt. Precision is
  what makes a brief cheap; the failure is *unverified* precision, exactly as ADR-0021 concluded
  about carried baselines.
- **Read the existing resume rule as already covering this.** Rejected: it says "carried claim" and
  "copy … out of `ship-status.json` or a handoff" throughout. Stretching it silently would leave the
  next orchestrator with the same reading that produced three false facts in one brief.

## Consequences
The cost is a grep-per-fact before a brief goes out, paid by the one participant who has the tree in
front of it and is about to spend a whole sub-agent context on the claim. In exchange, the cheapest
error to make in the pipeline — writing down what you are confident of — stops being the one class
with no check on it.

The residual gap is that the rule fires only on assertions the orchestrator *recognises* as facts.
A hedged sentence ("the goldens probably pin this") reads as prose and skips the check while landing
in the sub-agent's head as an instruction all the same. Re-open if a false authored fact ships again
in that hedged form — the fix would then be about brief phrasing, not brief verification.
