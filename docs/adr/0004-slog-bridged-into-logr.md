# ADR-0004: Logging is `log/slog` bridged into logr, not zap

- **Status:** Accepted
- **Date:** 2026-07-28
- **Deciders:** Bogdan Dzekic

## Context

controller-runtime logs through `logr.Logger`, and it does not tolerate being
left unconfigured: if `ctrl.SetLogger` is never called, the library reports an
error the first time anything logs. So *a* logger is forced on M0 whether or not
the manager has anything interesting to say — this is not a decision that could
be deferred to M1 along with the reconciler.

The scaffolded answer is zap, via `sigs.k8s.io/controller-runtime/pkg/log/zap`
and its `--zap-*` flags. That works, but it pulls `go.uber.org/zap` and
`go-logr/zapr` into the direct dependency list and puts a second structured
logging library in a Go 1.26 module whose stdlib already has one. The rest of
this portfolio's Go code logs with `log/slog`, and `logr` ships the adapter that
makes following it free: `logr.FromSlogHandler` wraps any `slog.Handler` as a
`logr.Logger`, so controller-runtime's contract is satisfied by a stdlib handler
with no shim of our own.

## Decision

`cmd/main.go` calls
`ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, ...)))`
as the first statement in `main`, before any controller-runtime call that might
log. Output is JSON on stderr at `slog.LevelInfo`. `github.com/go-logr/logr` is
the only direct dependency this adds, and it is already in the graph as
controller-runtime's own logging interface.

## Alternatives considered

- **The scaffolded zap logger.** Rejected: two structured logging libraries in
  one module, zap promoted to a direct dependency, and a `--zap-*` flag surface
  that belongs to a manager with far more to configure than this one.
- **`logr.Discard()` for M0.** Rejected: it satisfies the contract and hides
  every startup failure the manager reports, including the ones a developer
  running `make dev-run` against a wrong kubeconfig needs to see.
- **A slog-to-logr adapter of our own.** Rejected: `logr` already ships one.
- **Wait for M1.** Not available: controller-runtime forces the call now.

## Consequences

Manager output is the same JSON shape as the rest of the portfolio's services,
and anything added later logs with plain `slog` calls or through
`ctrl.Log`/`logf.FromContext` — both land in the same handler. zap stays out of
the direct requires; it remains **indirect**, since controller-runtime's own
`log/zap` package is part of that module, and nothing in Bosun imports it.

The level is fixed at `Info`. A `--log-level` flag is M1 work: M0's manager has
exactly one meaningful log line before `mgr.Start`, so a knob to adjust the
verbosity of nothing would be a flag with no behaviour behind it. Debugging the
M0 manager means editing one `slog.HandlerOptions` literal — honest about how
little there is to debug.
