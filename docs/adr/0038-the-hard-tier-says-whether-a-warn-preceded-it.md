# ADR-0038: The context guard's hard tier says whether a warn preceded it

- **Status:** Accepted
- **Date:** 2026-08-02
- **Deciders:** Bogdan Dzekic

## Context
ADR-0033 widened `CG_WARN_FRACTION` from `0.66` to `0.5` to stop the `hard` tier
firing with no useful `warn` before it. M5a is evidence that it did not: session 6
took a plain `[context-guard]` at ~151k — past the 150k ceiling — with no preceding
warn, a fifth occurrence of the shape `~/.claude/CLAUDE.md` already names four times
(`pr-inbox-core`, `tauri-svelte-shell`, `bosun-m1-managedapp-controller`,
`issue-discovery`).

Reading the hook rather than the symptom explains why widening the buffer could not
have worked. `tier` is computed from a single sample (`context-guard.sh:100-102`):
if one tool result carries `est` from below the warn mark to past the budget between
two PostToolUse checks, no warn is ever computed, whatever the fraction. A wider
buffer helps a gradual climb; it does nothing for a jump. Worse, the two causes are
indistinguishable at the receiving end — a hard tier with no warn reads exactly like
the self-estimation failure ADR-0011 is about, so the agent misdiagnoses which rule
it just broke.

## Decision
The hard tier tells the two apart and says which it saw. The `warn` tier's existing
per-tier cooldown stamp is the only durable record that it fired this session, so
its absence at hard time names the jump. When absent, the hard message appends:
*"No warn tier preceded this — a single tool result likely pushed context past both
marks at once, so treat the budget as already breached rather than assuming the
estimate drifted; check the last tool call for an oversized dump."*

Changed in one file: `~/.claude/hooks/context-guard.sh` (the `else` branch plus the
header comment documenting the stamp's second use). No
threshold, tier, or exit behaviour changes. The source is retro
`2026-08-02-bosun-m5a-preview-environments`.

## Alternatives considered
- **Track per-check deltas and fire a warn on rate of growth.** Rejected on the same
  grounds ADR-0033 rejected it: the guard's worth is that it is mechanical and cheap,
  and a growth tier adds a new false-positive surface to a hook that must never break
  a session.
- **Lower the warn fraction again (0.5 → 0.33).** Rejected: it treats a jump as if it
  were a climb. A single 40k tool result clears any fraction, and the cost is a warn
  on nearly every session, which is how a signal stops being read.
- **Force a synthetic warn before every hard firing.** Rejected: it would fabricate a
  plan-the-stop moment that never existed, and the whole value here is telling the
  agent truthfully which failure it is in.

## Consequences
A jump is now self-diagnosing: the agent is told to treat the budget as breached
rather than to doubt the estimate, which is the correct response and the opposite of
what the bare message invited. The detection is a hint, not a control — a cleaned
`TMPDIR` can fake a missing warn stamp, so a false "no warn preceded this" is
possible and harmless. It does not make the jump *not happen*; ADR-0011's sub-step
self-estimation remains the only thing that can, and this ADR does not relax it.
Re-open if a sixth hard-without-warn lands and the message shows the warn stamp
*was* present — that would mean the warn fired and was ignored, a different failure
with a different fix.
