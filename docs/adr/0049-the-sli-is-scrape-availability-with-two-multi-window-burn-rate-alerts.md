# ADR-0049: The SLI is scrape availability, alerted on by two multi-window burn-rate rules

- **Status:** Accepted
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
F8 asks for default SLO alert rules per `ManagedApp`. Bosun defines **no metric contract** — it runs
whatever image the CR names — so any alert built on an application series would fire on a series that
may not exist. Whatever is chosen must be derivable from the CR's spec alone and true of every app.

## Decision
The SLI is `up{namespace="<ns>", service="<name>"}`, the one series Prometheus generates for *any*
target a `ServiceMonitor` creates. Objective 99.5%, error budget `0.005`. Two multi-window burn-rate
alerts in one `PrometheusRule` group `bosun-managedapp-<name>-slo`:

- `BosunManagedAppErrorBudgetFastBurn` — 14.4× over `[1h]` **and** `[5m]`, `for: 2m`, `severity: page`
- `BosunManagedAppErrorBudgetSlowBurn` — 3× over `[1d]` **and** `[2h]`, `for: 15m`, `severity: ticket`

Two windows per alert is what separates a real incident (both agree) from a blip the long window
would otherwise drag an alert through. Each rule carries a `runbook_url` annotation pointing at
`README.md#slo-burn-rate-alerts`; that section exists and the anchor resolves. The annotation travels
**on the object**, so `kubectl get prometheusrule -o yaml` is enough for a responder — Alertmanager
or not, and nothing routes these yet.

**`unverified:`** the `(namespace, service)` label pair on the generated `up` series depends on
prometheus-operator's endpoints-role relabeling, which nothing in this milestone runs a real
Prometheus to execute. The claim is labelled as such in `upSeriesQuery`'s doc comment.

## Alternatives considered
- **The full four-row Google SRE table.** Rejected: two of its rows page on the same class of burn.
- **An `http_requests_total`-style SLI.** Rejected: bosun defines no metric contract, so the series
  may not exist.
- **`kube_deployment_status_replicas_available`.** Rejected: needs kube-state-metrics, and it is a
  cause, not a symptom.
- **A single `up == 0 for 5m`.** Rejected: no error budget — it pages on a 6-minute blip and stays
  silent through a four-day 3× burn.

## Consequences
Every app gets a defensible page/ticket pair on day one with no configuration. The SLI is
deliberately shallow: it says the target is scrapable, not that it is serving correctly.
