# ADR-0057: The context guard's hard tier points at the resolved handoffs directory

- **Status:** Accepted · edits the same hard-tier message as [ADR-0038](0038-the-hard-tier-says-whether-a-warn-preceded-it.md) · third decision about the hook first tuned by [ADR-0033](0033-the-context-guard-warns-at-half-the-budget.md)
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
`~/.claude/hooks/context-guard.sh` is the only piece of kit machinery that speaks to the orchestrator
*mid-session*. Its hard-tier text is not documentation: it is injected as `additionalContext` on a
`PostToolUse` call and read as an instruction at the one moment the agent is least able to audit it —
past budget, mid-phase, about to stop.

That instruction ended `save the doc to .claude/handoffs/, print the '/ship resume <path>' command,
and stop`. bosun resolves **shadow** mode, where SKILL.md's repo-footprint discipline requires the run
leave the repo byte-identical except for the goal's code changes (plus, under the
`adr_learning_in_repo` exception, `docs/adr/` and `docs/learning/`). Writing a handoff doc to
`.claude/handoffs/` breaks that hard rule. The hook's literal instruction and the pipeline's footprint rule could not both be
obeyed.

M6's session took a hard-tier firing and the orchestrator overrode the literal path. Correct — and
the control it relied on was an agent noticing a contradiction between two of its own rules while
over budget and being told to hurry. The hook text predates the two-mode artifact resolution; it was
written when in-repo was the only place a handoff could go, and nothing updated it when shadow mode
arrived.

Third occurrence of machinery text blind to the resolved mode, and the second in **this same file**:
`2026-07-27-tollgate-m7-perf` found the nudge text hardcoding "main-thread" regardless of which
transcript fired it, and `2026-07-31-bosun-m4b-secrets-eso` found a generic figure asserted against a
repo rule. The source is retro `2026-08-03-bosun-m6-observability-golden-path`.

## Decision
The hard-tier `msg` names the directory **resolved at pipeline start** rather than a literal path, and
spells out the shadow-mode answer with its reason: *"save the doc to the handoffs directory you
resolved at pipeline start — in shadow mode that is `~/agent-atlas/repos/<repo-dirname>/handoffs/`,
never `.claude/handoffs/`, which would break the byte-identical repo-footprint rule."*

One file, one string. No threshold, tier, cooldown or exit behaviour changes, and
[ADR-0038](0038-the-hard-tier-says-whether-a-warn-preceded-it.md)'s `jumped` clause in the same
message is untouched.

## Alternatives considered
- **Have the hook resolve the mode itself** — read `~/agent-atlas/atlas.config.json`, derive the repo
  dirname, print the real path. Rejected on the standing reasoning of ADR-0033 and ADR-0038: this
  hook runs on every tool call and must never break a session. Config parsing and repo detection buy
  a path the orchestrator already resolved at pipeline start, at the price of a new failure surface
  in the one component whose worth is that it is mechanical and cheap.
- **Drop the destination from the message entirely** ("run `/handoff` and stop"). Rejected: the
  `handoff` skill resolves the directory correctly, but a bare instruction lets the in-repo default
  reassert itself precisely when the agent is moving fast. Naming the wrong-answer path and why it is
  wrong is the part that does work.
- **Fix the prose in `CLAUDE.md`/`SKILL.md` and leave the hook.** Rejected: both already state the
  footprint rule, and both were in force this session. An injected hook message arrives at the moment
  of the decision and outranks prose read 100k tokens earlier. A contradiction has to be removed at
  the point of instruction, not restated at the point of policy.

## Consequences
The hook's instruction now agrees with the footprint rule in both modes, so obeying the guard
literally is safe and the agent spends no budget adjudicating between its own rules while over it.
The cost is about three lines of message at the exact moment context is scarce — roughly forty tokens
against a hard-rule breach, which is not a close call.

Residual: the shadow path is printed as the template `<repo-dirname>`, not the actual directory,
because the hook deliberately does not resolve anything. The agent still substitutes. Re-open if a
session writes a handoff to the wrong place *after* this text — that would show naming the directory
is not enough and resolution has to move into the hook after all, at the cost the first alternative
above describes.
