# ADR-0069: A carried fact is re-checked before it is restated anywhere, not just in a brief

- **Status:** Accepted · widens the `/ship` resume-mode fact-check · adopts proposal 2 of retro `2026-08-03-bosun-m7b-make-demo`
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic (user ruling: "adopt all proposals")

## Context
The `/ship` resume rule already carried a fact-check: *"never copy a factual claim out of
`ship-status.json` or a handoff into a **sub-agent brief** without checking it against the tree
first."* It was itself adopted from an earlier retro, and it works — every stale fact caught during
M7b was caught by it firing.

The problem is its scope. It guards exactly one restatement target, the sub-agent brief, and M7b
produced **three** stale-fact incidents in a single goal, all of which decayed through targets the
rule does not name:

1. The 6th handoff's PRD rename list was wrong in **both count and line numbers** — it claimed 8
   `Conduit` → `payment-rail` renames; there were 10, and line 15 was missing entirely. The error was
   authored into a **handoff**, where it survived into the next session.
2. A stale `file:line` citation (`hack/demo.sh:25` naming `applyChild` at
   `paymentstack_controller.go:412-421`; actually `:414-423`) survived **six sessions of handoffs**
   before an ADR-writing agent measured it against the tree. Two sibling citations were off the same
   way.
3. The 7th handoff claimed "~450 of the map's growth is Decision index". Measured: the index is **87
   lines** of 693 — though 29.5 KB of 96.6 KB, so the claim was directionally alive but wrong in the
   unit it was stated in. This one was the stated premise of a **four-option decision put to the
   user**, and was caught only because a `grep -n '^## '` and a `wc` were run before writing the
   options.

The third is the one that forces the change. A fact that decays into a sub-agent brief misleads an
agent, and the kit has a whole verification phase downstream of that. A fact that decays into a
decision brief misleads **the user**, who has no downstream check and is being asked to rule on
exactly the number that is wrong. The existing rule's scope is narrowest precisely where the blast
radius is widest.

This clears the rule of three at corpus level rather than on a single incident: the same failure
class appears in the `bosun-m5a` and `bosun-m7a` retros, making M7b the third occurrence.

## Decision
**The resume-mode fact-check now names every restatement target, not just the brief.** A factual
claim carried out of `ship-status.json` or a handoff is checked against the tree before it is copied
into a sub-agent brief **or into the next handoff, an ADR, or a user-facing decision brief**.

The rule gains one sentence of rationale, because the scope is the part people get wrong: a figure
copied into the next handoff decays one session further, and one copied into a decision put to the
user makes *them* the one misled.

Nothing else moves. The cheap-check recipe (grep the named symbols, run the test binary for its
count, confirm any doc declared DONE was not invalidated), the delta/baseline clause about past-side
numbers that cannot be re-derived from the current tree, and the narrative-debt clause all stand
exactly as written — they were already scoped to "any brief, ADR, or lesson" and this brings the
opening sentence into line with them rather than the reverse.

## Alternatives considered
- **Leave it and rely on the existing rule.** Rejected: it fired correctly three times and still let
  a wrong figure reach a user decision, because that target was outside its scope. The rule was not
  failing to be followed; it was following a boundary drawn in the wrong place.
- **Require a full re-verification of every carried fact at every restatement.** Rejected as the
  over-correction: the resume reads already consume ~50% of the session budget before any work
  starts, and a blanket re-derivation mandate would make that worse. The rule stays a *cheap* check
  — grep, `wc`, `git show` — deliberately.
- **Ban carrying figures in handoffs at all, and force every consumer to re-measure.** Rejected: it
  would strip handoffs of exactly the content that makes a resume cheap, trading a rare wrong number
  for a guaranteed re-discovery cost every session.

## Consequences
Writing a handoff, an ADR, or a decision brief now costs a measurement pass over any figure it
restates. That is the intended cost, and M7b's own numbers argue it is small: each of the three
catches above was one `grep` or one `wc`.

The honest limit: this rule governs facts *carried* from a status file or handoff. Two of M7b's three
incidents were originally **authored** wrong rather than carried, and only became carried facts on the
next session's read. The kit's separate sub-agent-hygiene rule ("facts you author into a brief decay
no slower than facts you inherit") is what covers authorship, and it is unchanged here.

> **Re-open trigger:** a stale fact reaching the user through a target this list still does not name
> — which would mean the enumeration approach is wrong and the rule should govern *all* restatement
> by default, with exemptions instead of an inclusion list.
