# ADR-0070: The C4 diagrams are Mermaid flowcharts, not Mermaid's C4 blocks

- **Status:** Accepted · governs the three C4 diagrams added to `README.md` in M7c · the meaning those diagrams' edges carry is [ADR-0071](0071-a-dotted-edge-is-a-path-nothing-here-closes-at-l3-that-means-no-watch.md)
- **Date:** 2026-08-04
- **Deciders:** Bogdan Dzekic

## Context
M7c is a docs-only capstone: `README.md` gains three C4 diagrams — L1 context, L2 containers, L3
components inside the manager — plus a refreshed Status section, a Roadmap and a closing chapter.
The diagrams live in fenced blocks on the repository's front page, which means exactly one renderer
matters: **GitHub's**. A diagram that only renders correctly somewhere else has not shipped.

Mermaid does have a native C4 dialect — `C4Context`, `C4Container`, `C4Component`, with
`Person`/`System`/`Rel` primitives that name the C4 vocabulary directly. It is the obvious notation
for a C4 diagram and it was the first thing tried. It is also, in GitHub's own documentation and
Mermaid's, flagged **experimental**, with a layout engine described as subject to change. The
practical reading of that flag is not "it might look slightly different" — it is that the diagram's
arrangement is not a stable output of its source, so the same fence can render legibly today and
render as an unreadable tangle after a renderer upgrade nobody in this repository controls.

That risk is normally acceptable and here it is not, because of *where* these diagrams sit. The
front page is the artifact a reader judges the project by, usually before reading a line of Go. A
broken diagram there is not a broken diagram, it is a broken first impression, and it breaks
silently — no test fails, no build goes red, and the author is the last person to notice because
their local preview has a different Mermaid version pinned.

## Decision
**All three C4 levels are drawn as Mermaid `flowchart` diagrams.** L1 and L2 are `flowchart TB`, L3
is `flowchart LR`. Grouping — the repository boundary at L2, each reconciler at L3 — is a plain
`subgraph`. The C4 element type is not a primitive; it travels in the node label as a bracketed
suffix: `[Person]`, `[Software System]`, `[External]`, `[Go binary, cmd/main.go, runs
out-of-cluster]`. `flowchart` is the oldest, most exercised and most widely rendered Mermaid
dialect, and it is the one every consumer — GitHub, editor previews, `mermaid.live` — agrees on.

**A second, related decision: the diagrams use no `classDef`, `style` or `linkStyle` directives at
all.** Nothing is coloured, filled or stroked. Meaning is carried by exactly two devices — **line
style** (solid versus dotted) and **edge labels** — and by nothing else. A reader on GitHub's dark
theme and a reader on its light theme see the same diagram saying the same thing, and there is no
colour legend to keep true.

## Alternatives considered
- **Mermaid's native `C4Context` / `C4Container` blocks.** Rejected on the experimental flag and the
  unstable layout engine. The notation's one real advantage — the renderer knows what a `Person` is
  — buys nothing this repository needs, since the bracketed suffix conveys the same thing to the
  only audience that reads it.
- **Checked-in SVG or PNG rendered from a C4 tool (Structurizr, PlantUML).** Rejected: a binary
  artifact is not reviewable in a diff, so the diagram and the tree it describes drift with nobody
  able to see it happening, and it adds a rendering step and an external tool to a repository whose
  tooling is deliberately confined to go.mod `tool` directives
  ([ADR-0003](0003-go-tool-directives-for-tooling.md), scoped by
  [ADR-0063](0063-helm-is-a-demo-only-tool-dependency-outside-the-module-graph.md)). A fence is
  text: it is reviewed in the same pass as the code it claims to describe.
- **`classDef` colour coding to distinguish levels, ownership or externality.** Rejected: a fixed
  hex is legible against at most one of GitHub's two theme backgrounds, and theme-aware Mermaid
  variables are their own compatibility surface. It also multiplies legends — a colour legend and a
  line-style legend must both stay true, and the line style is the one carrying the load
  ([ADR-0071](0071-a-dotted-edge-is-a-path-nothing-here-closes-at-l3-that-means-no-watch.md)).
- **One diagram instead of three.** Rejected: the L1 audience (what is this, what does it need) and
  the L3 audience (which writes are watched) barely overlap, and one diagram would serve neither.

## Consequences
**The C4 levels are a convention the legends carry, not something the notation enforces.** This is
the honest cost of the decision and it is worth stating plainly: to a `flowchart`, every one of
these nodes is a box, and nothing stops a future edit from dropping a component-level node into L1
or an external system into L3. Only the section heading, the bracketed label and the prose legend
tell a reader which level they are looking at, and only a reviewer's attention keeps them right. The
standing obligation is therefore a review one — an edit to a diagram is checked against the level
its heading claims, because the renderer will never object.

The same absence has a larger echo: if the notation does not enforce the level, it certainly does
not enforce what an edge *means*. That is the whole subject of
[ADR-0071](0071-a-dotted-edge-is-a-path-nothing-here-closes-at-l3-that-means-no-watch.md), which is
the more consequential of this pair.

What is bought: the diagrams render identically in both GitHub themes with no colour legend, they
survive a Mermaid upgrade with the ecosystem rather than ahead of it, and a reviewer previewing a
change locally sees what will ship.

> **Re-open trigger:** GitHub marking its C4 support stable *and* a level-mixing error actually
> reaching `main` — the second half matters, because without it the migration would cost three
> re-drawn diagrams to enforce a convention that was never violated.
