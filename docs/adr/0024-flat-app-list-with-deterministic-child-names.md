# ADR-0024: A `PaymentStack` is a flat app list plus required database and messaging blocks, with derived child names

- **Status:** Accepted · amended in part by [ADR-0028](0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md) · narrowed in part by [ADR-0037](0037-the-preview-environments-stack-is-never-adopted.md)
- **Date:** 2026-07-30
- **Deciders:** Bogdan Dzekic

## Context
PRD F2 describes a stack that composes applications, a database, topics, and the config and
secret wiring between them. Two things make the shape non-obvious. `ManagedApp`'s teardown
([ADR-0016](0016-single-pass-teardown-behind-a-finalizer.md)) can assume its owned objects
carry the CR's own name; a stack owns N children of three kinds and cannot. And under this
milestone's acceptance no CloudNativePG or Redpanda operator ever runs.

## Decision
`spec` is a flat `apps` list (`MinItems=1`), a **required** `database` block and a **required**
`messaging` block holding the topics. Every child object is named by `childName(stack, suffix)`
= `<stack>--<suffix>` (`internal/controller/paymentstack_objects.go`) — a pure,
non-sanitising function that every builder *and* every teardown deletion derives its name
through, so the reconciler never lists-and-guesses which objects are its own.

The separator is a **doubled** dash, and that is what makes the rule injective namespace-wide
rather than only within one stack: suffixes contain no `--`, and both sides of the joint are
alphanumeric (stack names end alphanumeric per DNS-1123, suffixes start alphanumeric per
pattern), so no `--` can straddle or follow the joint; therefore the **last** `--` in a child
name is always the separator and `(stack, suffix)` is recoverable. The no-`--` half is enforced
by the CRD patterns on `spec.apps[].name` and `spec.messaging.topics[].name`, so the function
and those patterns are one contract, not two — loosening either pattern breaks the naming rule.

**No config or secret wiring ships in M3b.** The reason is the acceptance bar, not taste: the
credentials to inject are in the `<cluster>-app` secret that the CNPG *operator* creates, and
that operator never runs here, so every line of that wiring would be unreachable by the only
verification this milestone has.

## Alternatives considered
- **An optional `spec.messaging`.** Rejected: a nil-able block branches creation, teardown and
  aggregation three ways for a mode with no second consumer.
- **Listing children by label instead of deriving their names.** Rejected implicitly by the
  above: a derived name needs no cache read and cannot mis-adopt a foreign object.
- **Shipping the secret wiring anyway, untested.** Rejected — see above.
- **Redis, NetworkPolicies, `Degraded`/`Terminating` conditions.** Cut: no operator chosen, no
  consumer, no signal to derive them from.

## Consequences
`kubectl get` shows five objects per sample stack, each named after the thing that asked for
it. One known gap is recorded rather than solved: a 253-character stack name composes to a
`<stack>--<app>` label value beyond the 63-character limit and the API server would reject it
(the fix is a bound on the stack's own name, not truncation — the same constraint `ManagedApp`
already lives with).

Name uniqueness is two questions, not one. *Within* a stack, neither list enforces it, so two
identical entries collapse onto one child object — closed by
[ADR-0029](0029-name-uniqueness-by-cel-not-listtype-map.md)'s CEL `self.all(...)` rule per list.
*Across* stacks in one namespace, the separator closes it, and the single-dash form did not:
stack `payments` with app `eu-api` and stack `payments-eu` with app `api` both derived
`payments-eu-api`. That was silent in the worst way. Both names are legal DNS-1123, so the API
server never answered `Invalid`; and because children are applied with `ForceOwnership`, the
second stack's apply **replaced** the first's controller owner reference instead of conflicting.
Two stacks both reported `Ready` over one object carrying one stack's spec, and the collision
surfaced only when one stack's teardown deleted the other's declared child.

**Deliberately deferred: no rename migration for pre-fix children.** Renaming children onto the
new form orphans the old objects, and `reapOrphanedChildren`
([ADR-0028](0028-orphaned-children-are-reaped-from-an-owner-uid-scoped-list.md)) lists
`ManagedApp`s only — a pre-fix `<stack>-db` Cluster and `<stack>-<topic>` Topics would leak
until the stack is deleted, and that teardown derives only the new names. Nothing needs
migrating today: all of this milestone is uncommitted. Trigger: the first tagged release, or any
dev cluster known to still hold pre-fix children.

Two things are deliberately **still** true: bosun applies with `ForceOwnership`, and it adopts a
pre-existing object sitting at a derived name. What changed is the precondition — that name is
now a deliberately chosen `<stack>--<suffix>`, not a coincidence of one stack's name being a
prefix of another's. Re-open trigger for an adoption guard: the first non-bosun writer of
`ManagedApp`s or `Topic`s in a namespace bosun manages.

**Re-open trigger for the wiring:** the first milestone that runs a real CNPG operator against
a kind cluster. At that point the secret exists, and the wiring becomes testable rather than
decorative.
