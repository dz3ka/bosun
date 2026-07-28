# Architecture Decision Records

Each ADR captures one decision a competent reviewer would ask "why?" about:
the context, the choice, the alternatives weighed, and the consequences. ADRs
are immutable once accepted — to change a decision, add a new ADR that
**supersedes** the old one (and mark the old one Superseded).

Numbering is sequential at creation (`NNNN-kebab-title.md`). Status is one of:
`Proposed` · `Accepted` · `Superseded by ADR-XXXX` · `Deprecated`.

> Note: the PRD sketches decision *seeds* with informal numbers (e.g. Redpanda
> vs Strimzi as "0004", preview-env ownership as "0007"). Numbers here are
> assigned when an ADR is actually written, so those decisions will take their
> numbers at the milestone whose code forces them (M3/M5), not before.

## Template

```markdown
# ADR-NNNN: <title>

- **Status:** Accepted
- **Date:** YYYY-MM-DD
- **Deciders:** <who>

## Context
<the forces at play: requirements, constraints, what makes this non-obvious>

## Decision
<the choice, stated plainly>

## Alternatives considered
<each rejected option and why it lost>

## Consequences
<what becomes easier, what becomes harder, follow-ups triggered>
```

## Index

| ADR | Title | Status |
|-----|-------|--------|
| [0001](0001-m0-api-only-no-controller.md) | M0 ships the API with no controller, and therefore no deployment config | Accepted |
| [0002](0002-stdlib-testing-no-ginkgo.md) | Tests are stdlib `testing`; the Ginkgo/Gomega scaffold is deleted | Accepted |
| [0003](0003-go-tool-directives-for-tooling.md) | Developer tooling via go.mod `tool` directives, with one named exception | Accepted |
| [0004](0004-slog-bridged-into-logr.md) | Logging is `log/slog` bridged into logr, not zap | Accepted |
