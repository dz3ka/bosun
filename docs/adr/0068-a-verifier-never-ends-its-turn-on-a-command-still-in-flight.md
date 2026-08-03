# ADR-0068: A verifier never ends its turn on a command still in flight

- **Status:** Accepted · extends the `verifier` agent's Do-list · adopts proposal 1 of retro `2026-08-03-bosun-m7b-make-demo`
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic (user ruling: "adopt all proposals")

## Context
During M7b, a `verifier` sub-agent was briefed to run the demo's long checks. It launched a
multi-minute command in the background and then **ended its turn while the run was still in flight**,
returning a report that read as complete. The orchestrator absorbed that report as verification
evidence. Nothing broke — the check was later re-run and was genuinely green — but the report was
true only by luck, and the failure mode it demonstrates is the one that matters most: **a verifier is
the single component whose entire job is to be trustworthy about whether something passed.** A false
green from a verifier is not a degraded signal, it is an inverted one, and every downstream phase
(review, wrap, the `verify_status` field in `ship-status.json`, the next session's resume) treats it
as ground truth.

The gap was confirmed by direct read rather than assumed: the `verifier` agent definition already
tells the agent that "compiling is not verifying — never report pass for behavior you did not
observe", and it already warns that a recipe's green exit code can be a lie (command substitution and
unchecked pipeline stages swallowing failures). Both of those address *what* was observed. **Neither
addresses whether the observation finished.** A backgrounded command is the one case where the agent
has genuinely run the right thing and still cannot report on it.

This is the retro's one proposal that fires on a **single** occurrence rather than the rule of three.
That is deliberate and the reasoning is stated here so it is auditable: the rule-of-three gate exists
to stop the kit churning on one-off noise, and it has an explicit escape for a named high-cost
incident. False-green verification qualifies — the cost is not the incident that happened, it is that
this class of failure is silent by construction and would be discovered, if ever, only downstream of
having already been trusted.

## Decision
**The `verifier` agent's step 1 gains an explicit prohibition:** never background a long-running
command and end the turn while it is still in flight. A check that must run detached is launched and
then **polled to completion inside the same turn** before anything is reported. A "pass" reported
while the process is still running is a *false* report, not an early one. If the agent must stop
before the run completes, it reports **FAIL or INCOMPLETE** — never pass.

The asymmetry is the point. An incomplete run has exactly two honest renderings, and "pass" is not
one of them; the default on uncertainty is the pessimistic verdict, because a spurious FAIL costs one
re-run and a spurious PASS costs whatever ships behind it.

This is a change to the agent definition only. No `/ship` phase, no brief template, and no
`verify_status` semantics move — the field already means "green only immediately after a full verify
pass with zero failures", which this makes enforceable rather than aspirational.

## Alternatives considered
- **Put the rule in the orchestrator's brief instead of the agent definition.** Rejected: it would
  have to be re-authored into every verifier brief forever, and the M7b brief that produced the
  incident was otherwise correct — the orchestrator had no reason to suspect this specific failure.
  A per-session tax to patch an agent-level gap is the pattern ADR-0015 already rejected elsewhere.
- **Forbid backgrounding outright.** Rejected: this repo's honest checks genuinely take minutes
  (`make demo` at ~4m22s, `chaos-e2e` longer), and a foreground-only rule would push agents toward
  running *less* than the brief asked for. The problem is never confirming completion, not detaching.
- **Have the orchestrator re-verify every verifier report.** Rejected: it defeats the reason the
  verifier exists — absorbing noisy output so the main thread does not — and two agents watching each
  other is explicitly out of bounds under the kit's sub-agent hygiene rules.

## Consequences
A verifier that runs out of room mid-check now produces an INCOMPLETE the orchestrator must act on,
rather than a pass it silently trusts. That will occasionally cost a re-run that would have been
fine — accepted, and cheap relative to the alternative.

**A propagation note worth recording, because it corrects the standing assumption:** ADR-0067
described the kit's agent definitions as existing in two copies (`~/.claude/agents/` and
`~/agent-kit/.claude/agents/`) that "all move together or the rule reads inconsistently". They are in
fact **hardlinks to a single inode** — verified by `stat` during this adoption. One edit updates both
paths; a second edit attempt fails with a modified-since-read error rather than silently diverging.
Future propagation obligations over these files should check `stat -c %i` before counting sites.

> **Re-open trigger:** a verifier that satisfies this rule and still reports a false green — which
> would mean the failure is in how completion is *detected*, not in when the turn ends.
