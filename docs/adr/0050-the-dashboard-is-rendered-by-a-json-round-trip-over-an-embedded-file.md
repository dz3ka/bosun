# ADR-0050: The dashboard is rendered by a JSON round-trip over an embedded file, not by templating

- **Status:** Accepted
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
[ADR-0046](0046-dashboards-are-delivered-by-the-controller-as-an-owned-labelled-configmap.md) puts a
per-app Grafana dashboard in a ConfigMap, so something has to turn one template into
`<namespace>/<name>`-specific JSON at reconcile time. A `ManagedApp` name is a DNS-1123 *subdomain*
and may legally contain dots — the repo already documents this on `containerName` — so app-derived
strings cannot be pasted anywhere naively.

## Decision
`internal/controller/dashboards/managedapp.json` is `go:embed`ed, `json.Unmarshal`ed into a
`map[string]any`, patched, and `json.Marshal`ed back. Exactly four per-app values change: `title`,
`uid`, and the two hidden `constant` template variables `$namespace` and `$app` (each variable's
`query`, `current.value` and `current.text` set together, so Grafana renders them as already
resolved). Every panel expression references the variables, so no panel needs patching.

`uid` is `"bosun-" + hex(sha256(ns + "/" + name))[:24]`. `<namespace>-<name>` does not work: a
Grafana uid excludes `.` and caps at 40 characters against a possible 253+253. Hashing buys both a
legal character set and a fixed short length, at the cost of injectivity only under a SHA-256
collision in 24 hex characters.

Structurally injection-proof — a value goes in as a Go string and comes out through the marshaller,
so it cannot break the document. Stdlib only; **no new `go.mod` direct require**.

## Alternatives considered
- **`text/template` over the JSON bytes.** Rejected: string substitution inside a JSON document,
  needing a post-render validity check that this design gets by construction.
- **A Go `map[string]any` literal.** Rejected: ~200 unreadable lines replacing a file Grafana can
  export and a human can re-import.

## Consequences
The dashboard is editable in Grafana's own UI and pasted back as a file, which is how dashboards are
actually authored. `renderDashboard` returns an error rather than panicking when the embedded file
loses its shape, and that error joins the pass like any other apply failure
([ADR-0047](0047-managedapp-status-keeps-its-shape-because-the-new-objects-carry-none.md)).
