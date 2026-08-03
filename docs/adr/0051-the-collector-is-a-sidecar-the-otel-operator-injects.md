# ADR-0051: The OTel collector is a sidecar the OpenTelemetry Operator injects, not a container bosun writes

- **Status:** Accepted · extends [ADR-0013](0013-server-side-apply-with-an-exclusive-service-port-claim.md)'s narrow claim
- **Date:** 2026-08-03
- **Deciders:** Bogdan Dzekic

## Context
F8's fourth deliverable is "auto OTel sidecar/collector config" per `ManagedApp`. Bosun owns the pod
template, so it *could* write a collector container into it directly. The question is who owns the
collector image, its configuration, and its schema.

## Decision
Bosun applies one owned `OpenTelemetryCollector` (`opentelemetry.io/v1beta1`) with `mode: sidecar`,
and stamps `sidecar.opentelemetry.io/inject: <app.Name>` on the pod template `desiredDeployment`
already applies — one `.WithAnnotations(...)` call, a key-by-key SSA claim exactly as narrow as the
pod-template labels it sits beside. The value is the collector's name, never `"true"`: `"true"` is
only unambiguous when a namespace holds one collector, and here a namespace holds one per app.

`mode: sidecar` creates no workload itself; the operator's pod webhook injects at admission. With no
OpenTelemetry Operator installed **both artifacts are inert and nothing about the app changes** —
which is the milestone's actual deployment condition.

## Alternatives considered
- **Bosun writes the collector container into its own pod template.** Rejected: bosun would then pin
  and bump a collector image forever, and its config would have no schema anywhere — making the
  repo's "hand-written third-party manifest ⇒ vendored CRD + schema test" convention unmeetable.
- **A per-app collector `Deployment` + `Service`.** Rejected: doubles the owned-object count, and a
  gateway collector is a cluster concern, not a per-CR one.
- **A cluster-scoped singleton collector.** Rejected: no per-CR owner reference, therefore no
  teardown.
- **A bare ConfigMap holding a collector config.** Strictly smaller, and rejected anyway: nothing in
  any cluster state would ever read it — ADR-0023's "live-looking wiring that is not live".

## Consequences
The README's field-for-field SSA claim gained one annotation, and the golden whole-document Deployment
test failed until it was updated — which is the proof the claim landed. Installing the OpenTelemetry
Operator later turns every existing `ManagedApp` instrumented on the next pod roll, with no bosun
change. `Instrumentation` (auto-instrumentation) is an explicit non-goal
([ADR-0054](0054-the-otel-half-adds-one-vendored-crd-applied-unstructured-and-unwatched.md)).
