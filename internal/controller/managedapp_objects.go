// Package controller reconciles ManagedApp objects into the Deployment and
// Service that run the application. This file holds the pure half of that work:
// what the owned objects should look like, and what the CR's status should say
// about them. Nothing here talks to an API server, so all of it is testable
// without a control plane.
package controller

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// Reasons for the conditions this package derives. They are unexported because
// nothing outside the controller matches on a reason yet; promote them to the
// API package on the day a client does, since that is the day they become
// API surface rather than this file's vocabulary.
const (
	reasonAvailable         = "Available"
	reasonRolloutInProgress = "RolloutInProgress"
	reasonReconcileFailed   = "ReconcileFailed"
)

// Actions for the events all three controllers emit. An action is what the new
// events API (k8s.io/client-go/tools/events) adds over the deprecated
// record.EventRecorder, and it is not optional: the API server validates
// events.k8s.io/v1 strictly and rejects an empty one, so every emission site
// has to name something.
//
// They name the *exit* the pass took rather than the operation it performed,
// which is the one thing a reason does not already say: "Deleted" is emitted
// by a teardown and by the orphan reap, and "ReconcileFailed" by every exit
// there is. Filtering on the action is therefore how a reader asks "what was
// this object doing", and the three values are the three exits the reconcilers
// have — the converging one, the deleting one, and PreviewEnvironment's expiry.
//
// Nothing else about the stream moved when the action arrived: the reason, the
// event type, the regarding object and the message are byte-identical at all
// twenty sites, because ADR-0017 makes them a contract.
const (
	actionConverging  = "Converging"
	actionTearingDown = "TearingDown"
	actionExpiring    = "Expiring"
)

// The API server's ceiling on an event's note, and the marker that says a note
// hit it.
//
// The limit is the kube-apiserver's own maxMessageLength, enforced in
// legacyValidateEvent (k8s.io/kubernetes, pkg/apis/core/validation/events.go)
// on `len(event.Message)` — Go's len, so bytes and not runes. It only became
// reachable when the controllers moved to events.k8s.io/v1: that validator
// takes its strict branch only for an event carrying a non-zero EventTime,
// which the deprecated record.EventRecorder never set and every event from
// k8s.io/client-go/tools/events does. An over-long note is not an error the
// caller sees: Eventf hands the event to the broadcaster's goroutine, and a 422
// there is a *errors.StatusError, which recordEvent classifies as malformed
// rather than transient. The event is abandoned on the first attempt, logged as
// "Server rejected event (will not retry!)" against the manager's logger — the
// twelve-try jittered loop that logs "Unable to write event (retry limit
// exceeded!)" is for transport failures and never runs for an over-long note.
// The drop is therefore silent to the reconciler and to every test, but not to
// the manager's stderr, so the note has to fit before it is handed over.
const (
	maxEventNoteBytes = 1024

	// Visible in `kubectl describe`, and counted inside the budget rather than
	// added on top of it, so the marker can never be what pushes a note over.
	eventNoteTruncationMarker = " …(truncated)"
)

// truncateEventNote cuts note down to something the API server will store,
// leaving a note that already fits byte-identical: the messages are an
// observable contract (ADR-0017), asserted verbatim by the envtest suites and
// by hack/preview-e2e.sh, so the common path must not be rewritten at all.
//
// A note that does not fit is cut on a rune boundary and marked. The event is
// the lossy channel here and only the lossy one — every caller still returns
// and logs the full error, so nothing that gets shortened here is lost.
func truncateEventNote(note string) string {
	if len(note) <= maxEventNoteBytes {
		return note
	}

	// The cut is the last rune boundary at or before the budget. note is longer
	// than maxEventNoteBytes and therefore longer than budget, so the index is
	// always in range, and the loop walks back at most three bytes: a UTF-8
	// sequence is four bytes at most, and only its first byte is a rune start.
	cut := maxEventNoteBytes - len(eventNoteTruncationMarker)
	for cut > 0 && !utf8.RuneStart(note[cut]) {
		cut--
	}
	return note[:cut] + eventNoteTruncationMarker
}

const (
	// The CRD defaults both of these server-side, so a ManagedApp read from the
	// API server always has them set. They are restated here for the objects a
	// test or a cache miss hands us with the pointers still nil, and must track
	// the +kubebuilder:default markers in api/v1alpha1/managedapp_types.go.
	defaultReplicas int32 = 1
	defaultPort     int32 = 8080

	// containerName is a constant rather than the CR's name: container names must
	// be DNS-1123 *labels*, while a ManagedApp's name is a DNS-1123 *subdomain*
	// and may legally contain dots. Naming the container after the CR would make
	// "checkout.eu" a rejected pod spec.
	containerName = "app"

	// managedByLabelValue marks every object bosun owns. It is part of the
	// Deployment's selector, which is immutable after creation — changing this
	// string orphans every existing Deployment.
	managedByLabelValue = "bosun"

	// otelSidecarInjectAnnotation is read by the OpenTelemetry Operator's pod
	// webhook off the pod template; its value names the OpenTelemetryCollector to
	// inject as a sidecar. The value is the collector's own name and never
	// "true": "true" is only unambiguous when a namespace holds exactly one
	// collector, and here a namespace holds one per ManagedApp.
	otelSidecarInjectAnnotation = "sidecar.opentelemetry.io/inject"

	// dashboardConfigMapSuffix names the dashboard ConfigMap apart from the
	// Deployment and Service, which reuse app.Name outright. A single dash, not
	// the PaymentStack "--" rule: this ConfigMap is not a stack child. Deployment
	// and Service can safely claim app.Name because a user is unlikely to have
	// pre-created either kind at that name, but a ConfigMap at the app's own name
	// is the most likely collision in the namespace, and ForceOwnership would
	// silently seize it.
	dashboardConfigMapSuffix = "-dashboard"
)

// The three third-party kinds every ManagedApp's observability artifacts
// compose. GroupVersionKind values rather than imported types, for the same
// reason paymentstack_objects.go's cnpgClusterGVK/redpandaTopicGVK are: bosun
// takes no Go dependency on prometheus-operator or the OpenTelemetry Operator
// (ADR-0022's rule extended to M6).
var (
	serviceMonitorGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}
	prometheusRuleGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "PrometheusRule"}
	otelCollectorGVK  = schema.GroupVersionKind{Group: "opentelemetry.io", Version: "v1beta1", Kind: "OpenTelemetryCollector"}
)

// selectorLabels returns the labels identifying the objects owned by app. The
// same set goes on the Deployment's selector, its pod template and the Service's
// selector, so it must stay stable for the life of the object: a Deployment's
// .spec.selector cannot be changed after creation.
//
// Each call returns a fresh map, so the caller can hand different copies to
// fields that must not alias one another.
func selectorLabels(app *platformv1alpha1.ManagedApp) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       app.Name,
		"app.kubernetes.io/managed-by": managedByLabelValue,
	}
}

// desiredPort returns the port the container listens on and the Service
// publishes, falling back to the CRD's default when the pointer is nil.
func desiredPort(app *platformv1alpha1.ManagedApp) int32 {
	if app.Spec.Port == nil {
		return defaultPort
	}
	return *app.Spec.Port
}

// desiredDeployment builds the server-side apply request for the Deployment: not
// a whole object, but the exact set of fields bosun claims ownership of. Under
// SSA every field present here is recorded against bosun's field manager and
// force-owned on the next apply, and every field *absent* here is left to
// whoever else set it — the API server's defaulters, a human, a mesh injector.
// Omission is therefore a correctness property, not tidiness: an accidental zero
// value (an empty resources block, a spelled-out strategy) is a field bosun
// takes over forever, silently.
//
// The claim is identical to setDeploymentSpec's on scalars — the two identifying
// labels, replicas, the selector, and the container's name, image and port — and
// deliberately *narrower* on list membership and pod-template labels:
//
//   - containers and containers[].ports are listType=map, keyed by name and by
//     (containerPort, protocol). Bosun claims the entries it names and no
//     others, so a sidecar injected by a mesh now survives a reconcile, where
//     setDeploymentSpec truncated the container slice to one element.
//   - the pod template's labels and annotations merge key by key instead of
//     being assigned wholesale, so a label or annotation a third party stamps
//     on the template survives too. The one annotation bosun itself claims,
//     otelSidecarInjectAnnotation, is what wires the OpenTelemetryCollector
//     desiredOTelCollector builds into this pod at admission time.
//
// Narrowing the claim is the point of the milestone, not a side effect: bosun
// asserts what it configures and stops asserting the shape of everything around
// it.
//
// containers[].ports is therefore claimed entry by entry and never exclusively,
// unlike the Service's port list, which pruneServicePorts does claim whole. The
// consequence is deliberate and worth stating plainly: a container port changed
// by another manager is *not* corrected — bosun's entry comes back beside the
// foreign one and both persist. The asymmetry is the API's own validation, not a
// judgement call. ServicePort.Name is optional only while a Service defines a
// single port (k8s.io/api@v0.36.0/core/v1/types.go:6235), so a second Service
// port wedges every later reconcile on "spec.ports[N].name: Required value";
// ContainerPort.Name is unconditionally +optional (types.go:2353-2357), so a
// stray extra containerPort leaves a valid Deployment that keeps reconciling
// green. Nothing bosun writes resolves through it either — the Service targets
// the port by number (intstr.FromInt32), never by name. Re-open the question for
// the first consumer that resolves a container port: a named targetPort, a probe
// or metrics scraper addressing a port by name, or an HPA reading one.
//
// protocol on the container port is spelled out rather than left to server
// defaulting because it is half the list-map key, so it is what makes the entry
// bosun writes the entry bosun later matches on. Note what that reasoning does
// *not* claim: omitting it was measured NOT to churn the resourceVersion, so the
// steady-state no-write property is not the thing standing guard here. What
// catches a dropped protocol is the golden whole-document test — confirmed by
// mutating the field and watching that test, and only that test, fail.
func desiredDeployment(app *platformv1alpha1.ManagedApp) *appsv1ac.DeploymentApplyConfiguration {
	replicas := defaultReplicas
	if app.Spec.Replicas != nil {
		// Not `if *app.Spec.Replicas > 0`: zero is a legal desired state — scale
		// to nothing without deleting the configuration.
		replicas = *app.Spec.Replicas
	}

	// The generated constructor sets name, namespace, kind and apiVersion.
	// Server-side apply rejects a request without the last two: the request body
	// is the object's identity, and there is no typed struct behind it to infer
	// them from.
	return appsv1ac.Deployment(app.Name, app.Namespace).
		WithLabels(selectorLabels(app)).
		WithOwnerReferences(ownerReference(app)).
		WithSpec(appsv1ac.DeploymentSpec().
			WithReplicas(replicas).
			WithSelector(metav1ac.LabelSelector().
				WithMatchLabels(selectorLabels(app))).
			WithTemplate(corev1ac.PodTemplateSpec().
				WithLabels(selectorLabels(app)).
				WithAnnotations(map[string]string{otelSidecarInjectAnnotation: app.Name}).
				WithSpec(corev1ac.PodSpec().
					WithContainers(corev1ac.Container().
						WithName(containerName).
						WithImage(app.Spec.Image).
						WithPorts(corev1ac.ContainerPort().
							WithContainerPort(desiredPort(app)).
							WithProtocol(corev1.ProtocolTCP))))))
}

// desiredService builds the server-side apply request for the Service, claiming
// the two identifying labels, the selector, and one named-by-key port.
//
// Nothing here mentions spec.type or clusterIP, and that is what makes the
// ClusterIP problem disappear rather than be worked around: a field bosun never
// claims is a field the API server assigns and keeps, so there is no immutable
// field to accidentally blank. setServiceSpec had to reach past those fields by
// hand; this request simply does not describe them.
//
// spec.ports is listType=map keyed by (port, protocol), and protocol is spelled
// out because it is half of that key. The list is the one place bosun does *not*
// stop at claiming its own entry: a second port added by someone else does not
// survive, because pruneServicePorts asserts the whole list immediately before
// this apply. That is not a failure to narrow the claim but the API's own
// validation forcing the issue — a two-port Service requires a name on every
// port, so a shared list wedges every later reconcile. See pruneServicePorts for
// why server-side apply cannot evict the foreign entry on its own.
func desiredService(app *platformv1alpha1.ManagedApp) *corev1ac.ServiceApplyConfiguration {
	return corev1ac.Service(app.Name, app.Namespace).
		WithLabels(selectorLabels(app)).
		WithOwnerReferences(ownerReference(app)).
		WithSpec(corev1ac.ServiceSpec().
			WithSelector(selectorLabels(app)).
			WithPorts(corev1ac.ServicePort().
				WithPort(desiredPort(app)).
				WithTargetPort(intstr.FromInt32(desiredPort(app))).
				WithProtocol(corev1.ProtocolTCP)))
}

// servicePortsNeedPrune reports whether the live Service's port list holds
// anything other than the single entry desiredService applies — which is the one
// piece of drift server-side apply cannot undo on its own.
//
// spec.ports is listType=map keyed by (port, protocol), and an applier owns only
// the keys it names. So when someone with an Update-operation manager — a
// `kubectl edit svc` — moves the port *number*, bosun's key stops existing:
// structured-merge-diff prunes only entries in the applier's own previous set
// (merge/update.go prune) and then adds back anything an Update manager owns
// (addBackDanglingItems). Bosun's next apply therefore *adds its port back*
// beside the edited one, and a multi-port Service requires a name on every port
// — so from that moment every reconcile fails validation with
// "spec.ports[0].name: Required value". Force-ownership cannot rescue this
// either: replaying the live list verbatim modifies nothing, so there is no
// conflict for force to resolve.
//
// Hence the exclusive claim: when this returns true the caller replaces the list
// wholesale with servicePortsPrunePatch before applying.
//
// Only the list-map key is compared. targetPort is a non-key field bosun owns
// and the apply corrects in the same pass, so including it would fire an extra
// write on drift that needs none.
//
// The rest of the entry is a known, documented gap rather than the same argument:
// name, nodePort and appProtocol are fields desiredService never sets, so bosun
// never owns them and the apply cannot remove them. A foreign name on this port
// therefore does not trigger a prune and is permanent — which disarms the
// self-enforcing unnamed claim servicePortsPrunePatch describes below — and a
// prune against a type: NodePort Service reallocates the node port. Both are M2
// non-claims recorded in the README; re-open when bosun claims Service.type or
// names its port.
//
// live must be non-nil: a Service that does not exist yet has no foreign ports
// to displace, and the apply creates it with exactly this list.
func servicePortsNeedPrune(live *corev1.Service, app *platformv1alpha1.ManagedApp) bool {
	if len(live.Spec.Ports) != 1 {
		return true
	}

	port := live.Spec.Ports[0]

	// Protocol is compared literally rather than treating "" as TCP: the API
	// server defaults it, so an unset protocol on a live object means the entry
	// did not come from the API server and its identity is not knowable here.
	return port.Port != desiredPort(app) || port.Protocol != corev1.ProtocolTCP
}

// servicePortsPrunePatch builds the strategic-merge patch that replaces the live
// Service's port list with the single port bosun publishes, discarding whatever
// else is in it.
//
// The `$patch: replace` element is the entire mechanism. Without it a strategic
// merge of a list-map merges bosun's entry alongside the existing ones — exactly
// the two-port Service servicePortsNeedPrune exists to detect. It is issued as a
// plain patch rather than through the apply request because server-side apply
// has no way to express "this list is mine and nothing else belongs in it".
//
// The entry is deliberately unnamed. With the list claimed exclusively a name
// buys no validity, and leaving it out makes the claim self-enforcing: a Service
// with two ports needs a name on both, so the API server rejects a foreign apply
// that tries to add a second one at the source instead of after the fact.
//
// The body is marshalled from Go values rather than formatted as a string so the
// port number cannot produce malformed JSON, and mirrors desiredService field
// for field — the prune and the apply must never disagree on the number, or the
// two requests would hand the list back and forth on every reconcile.
func servicePortsPrunePatch(app *platformv1alpha1.ManagedApp) ([]byte, error) {
	port := desiredPort(app)

	patch := map[string]any{
		"spec": map[string]any{
			"ports": []any{
				map[string]any{"$patch": "replace"},
				map[string]any{
					"port":       port,
					"protocol":   corev1.ProtocolTCP,
					"targetPort": port,
				},
			},
		},
	}

	raw, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("marshal the Service port prune patch for %s/%s: %w", app.Namespace, app.Name, err)
	}

	return raw, nil
}

// ownerReference names app as the controlling owner of the objects it is stamped
// onto, field for field as controllerutil.SetControllerReference wrote it in M1.
// Controller marks this as *the* owner reference, which is what
// controller-runtime's Owns() watch maps a Deployment event back through;
// BlockOwnerDeletion keeps the CR alive until its owned objects have been
// reaped.
//
// The GroupVersionKind is built at the call site instead of taken from a scheme,
// which is what keeps this file cluster-free: the alternative,
// SetControllerReference, needs a *runtime.Scheme and returns an error, and
// neither buys anything for a single kind this package already imports.
func ownerReference(app *platformv1alpha1.ManagedApp) *metav1ac.OwnerReferenceApplyConfiguration {
	gvk := platformv1alpha1.SchemeGroupVersion.WithKind("ManagedApp")

	return metav1ac.OwnerReference().
		WithAPIVersion(gvk.GroupVersion().String()).
		WithKind(gvk.Kind).
		WithName(app.Name).
		// The garbage collector resolves an owner by UID, not by name: an owner
		// reference carrying the wrong one points at nothing and its objects are
		// never reaped.
		WithUID(app.UID).
		WithController(true).
		WithBlockOwnerDeletion(true)
}

// dashboardConfigMapName is the dashboard ConfigMap's own name — see
// dashboardConfigMapSuffix for why it is not app.Name.
func dashboardConfigMapName(app *platformv1alpha1.ManagedApp) string {
	return app.Name + dashboardConfigMapSuffix
}

// dashboardUID derives the Grafana dashboard uid for app.
//
// "<namespace>-<name>" does not work: a ManagedApp name is a DNS-1123
// *subdomain* (containerName's comment above explains why) and may legally
// contain dots, while a Grafana uid excludes "." and is capped at 40
// characters against a namespace/name pair that may run to 253+253. Hashing
// buys both: no forbidden characters and a fixed, safely short length. It
// costs injectivity only in the cryptographically negligible case of a SHA-256
// collision in the first 24 hex characters, which this package accepts rather
// than works around.
func dashboardUID(app *platformv1alpha1.ManagedApp) string {
	sum := sha256.Sum256([]byte(app.Namespace + "/" + app.Name))
	return "bosun-" + hex.EncodeToString(sum[:])[:24]
}

// desiredServiceMonitor builds the prometheus-operator ServiceMonitor that
// tells Prometheus to scrape this ManagedApp's Service.
//
// targetPort, not port: bosun's Service port is deliberately unnamed
// (desiredService's own comment, ADR-0013), so a ServiceMonitor naming a port
// would never match it. targetPort matches by container port number instead,
// which the Service always carries regardless of a name.
func desiredServiceMonitor(app *platformv1alpha1.ManagedApp) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": serviceMonitorGVK.GroupVersion().String(),
		"kind":       serviceMonitorGVK.Kind,
		"metadata": map[string]any{
			"name":            app.Name,
			"namespace":       app.Namespace,
			"labels":          stackChildLabelsMap(app.Name),
			"ownerReferences": []any{ownerReferenceMap("ManagedApp", app.Name, app.UID)},
		},
		"spec": map[string]any{
			"selector": map[string]any{
				"matchLabels": stackChildLabelsMap(app.Name),
			},
			"endpoints": []any{
				map[string]any{
					// int64, not int: unstructured content is JSON-shaped, and any
					// other integer width panics runtime.DeepCopyJSON.
					"targetPort": int64(desiredPort(app)),
					"path":       "/metrics",
					"interval":   "30s",
				},
			},
		},
	}}
}

// upSeriesQuery is the PromQL selector every SLO alert and every dashboard
// panel in this milestone is built from: whether Prometheus considers this
// ManagedApp's target up.
//
// verified: the (namespace, service) label pair on the generated `up` series
// depends on prometheus-operator's endpoints-role relabeling of the
// ServiceMonitor above. `make demo` runs a real Prometheus against a real
// cluster and confirms it — the series comes back carrying
// namespace="bosun-demo" and service="payments--payment-rail-api", alongside
// job=<app> and endpoint="9100".
func upSeriesQuery(app *platformv1alpha1.ManagedApp) string {
	return fmt.Sprintf(`up{namespace=%q, service=%q}`, app.Namespace, app.Name)
}

// desiredPrometheusRule builds the two multi-window burn-rate alerts against a
// 99.5% availability objective (error budget 0.005), the Google SRE workbook's
// standard shape: a fast, short-window pair for a burn severe enough to page,
// and a slow, long-window pair for a burn that only needs a ticket. Two
// windows per alert rather than one is what tells a real incident (both
// windows agree) from a brief blip the long window would otherwise still be
// dragging an alert through.
//
// The rule: a rule's `labels` keys are *Prometheus* label names, matching
// [a-zA-Z_][a-zA-Z0-9_]*, and never Kubernetes label keys — those two namespaces
// look alike and are not. prometheus-operator enforces this on write through its
// prometheusrulevalidate.monitoring.coreos.com admission webhook, which rejects
// `app.kubernetes.io/name` with `invalid label name`; a live-cluster run of
// hack/demo.sh found it doing exactly that, leaving every ManagedApp permanently
// Ready=False/ReconcileFailed because one of its six owned objects could not be
// applied. envtest never saw it: the vendored CRD under config/crd/vendor/
// carries the schema and no webhook, so the illegal document stored cleanly.
// Only `severity` belongs here. Identity comes from `alertname` plus the
// series' own `namespace` and `service` labels, which upSeriesQuery already
// pins — so nothing is lost by dropping the Kubernetes keys. The *metadata*
// labels below are ordinary Kubernetes labels on an ordinary Kubernetes object
// and stay.
func desiredPrometheusRule(app *platformv1alpha1.ManagedApp) *unstructured.Unstructured {
	series := upSeriesQuery(app)
	runbookURL := "https://github.com/dz3ka/bosun/blob/main/README.md#slo-burn-rate-alerts"

	fastBurnExpr := fmt.Sprintf(
		"(1 - avg_over_time(%s[1h])) > (14.4*0.005) and (1 - avg_over_time(%s[5m])) > (14.4*0.005)",
		series, series)
	slowBurnExpr := fmt.Sprintf(
		"(1 - avg_over_time(%s[1d])) > (3*0.005) and (1 - avg_over_time(%s[2h])) > (3*0.005)",
		series, series)

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": prometheusRuleGVK.GroupVersion().String(),
		"kind":       prometheusRuleGVK.Kind,
		"metadata": map[string]any{
			"name":            app.Name,
			"namespace":       app.Namespace,
			"labels":          stackChildLabelsMap(app.Name),
			"ownerReferences": []any{ownerReferenceMap("ManagedApp", app.Name, app.UID)},
		},
		"spec": map[string]any{
			"groups": []any{
				map[string]any{
					"name": fmt.Sprintf("bosun-managedapp-%s-slo", app.Name),
					"rules": []any{
						map[string]any{
							"alert": "BosunManagedAppErrorBudgetFastBurn",
							"expr":  fastBurnExpr,
							"for":   "2m",
							"labels": map[string]any{
								"severity": "page",
							},
							"annotations": map[string]any{
								"summary":     fmt.Sprintf("%s/%s is burning its error budget fast", app.Namespace, app.Name),
								"description": fmt.Sprintf("%s/%s: over 14.4x the 99.5%% error budget burn rate on both the 1h and 5m windows.", app.Namespace, app.Name),
								"runbook_url": runbookURL,
							},
						},
						map[string]any{
							"alert": "BosunManagedAppErrorBudgetSlowBurn",
							"expr":  slowBurnExpr,
							"for":   "15m",
							"labels": map[string]any{
								"severity": "ticket",
							},
							"annotations": map[string]any{
								"summary":     fmt.Sprintf("%s/%s is burning its error budget slowly", app.Namespace, app.Name),
								"description": fmt.Sprintf("%s/%s: over 3x the 99.5%% error budget burn rate on both the 1d and 2h windows.", app.Namespace, app.Name),
								"runbook_url": runbookURL,
							},
						},
					},
				},
			},
		},
	}}
}

// desiredOTelCollector builds the sidecar-mode OpenTelemetryCollector this
// ManagedApp's pod is injected with via otelSidecarInjectAnnotation.
//
// Both OTLP receivers bind localhost, not 0.0.0.0: the app and the collector
// share a network namespace once injected, so localhost is reachable from the
// app container, and binding it means nothing outside the pod may send.
//
// The exporter is "debug" at "basic" verbosity — counts only, never
// "detailed", which prints payload bodies and would leak PII into the
// collector's own logs — so every signal has somewhere to go without bosun
// standing up or configuring a real backend in this milestone.
//
// processors is deliberately absent entirely. The batch processor was
// explicitly deferred; do not add it here without reopening that decision.
func desiredOTelCollector(app *platformv1alpha1.ManagedApp) *unstructured.Unstructured {
	pipeline := map[string]any{
		"receivers": []any{"otlp"},
		"exporters": []any{"debug"},
	}

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": otelCollectorGVK.GroupVersion().String(),
		"kind":       otelCollectorGVK.Kind,
		"metadata": map[string]any{
			"name":            app.Name,
			"namespace":       app.Namespace,
			"labels":          stackChildLabelsMap(app.Name),
			"ownerReferences": []any{ownerReferenceMap("ManagedApp", app.Name, app.UID)},
		},
		"spec": map[string]any{
			"mode": "sidecar",
			"config": map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{"endpoint": "localhost:4317"},
							"http": map[string]any{"endpoint": "localhost:4318"},
						},
					},
				},
				"exporters": map[string]any{
					"debug": map[string]any{"verbosity": "basic"},
				},
				"service": map[string]any{
					"pipelines": map[string]any{
						"traces":  pipeline,
						"metrics": pipeline,
						"logs":    pipeline,
					},
				},
			},
		},
	}}
}

//go:embed dashboards/managedapp.json
var managedAppDashboardJSON []byte

// renderDashboard patches the embedded Grafana dashboard's four per-app
// values — title, uid, and the two hidden template variables $namespace and
// $app every panel's PromQL expression references — and returns the result as
// the JSON text stored in the dashboard ConfigMap.
//
// The round trip goes through encoding/json's generic map rather than a
// struct mirroring Grafana's dashboard schema: that schema is large,
// third-party and not bosun's to own, and a struct would have to track every
// panel the embedded file gains.
//
// The two template variables are looked up by their name field, so the order
// they appear in templating.list does not matter and a variable the code
// expects but cannot find is an error rather than a silently unpatched
// placeholder.
//
// What makes the interpolation injection-proof is the values, not the paths
// they are written to: Grafana substitutes a constant variable's value
// textually into every panel query referencing it at render time, so landing
// in templating.list is no containment at all. app.Name and app.Namespace are
// DNS-1123 names the API server has already validated — lowercase
// alphanumerics, '-', and '.' in the name — so neither can carry the '"', '{'
// or ',' a foreign PromQL label matcher would need. Interpolating a value
// without that guarantee here, an annotation's or a label's, would need
// quoting of its own.
func renderDashboard(app *platformv1alpha1.ManagedApp) (string, error) {
	var dashboard map[string]any
	if err := json.Unmarshal(managedAppDashboardJSON, &dashboard); err != nil {
		return "", fmt.Errorf("unmarshal the embedded dashboard template: %w", err)
	}

	dashboard["title"] = fmt.Sprintf("ManagedApp: %s/%s", app.Namespace, app.Name)
	dashboard["uid"] = dashboardUID(app)

	templating, ok := dashboard["templating"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("embedded dashboard template has no templating object")
	}
	list, ok := templating["list"].([]any)
	if !ok {
		return "", fmt.Errorf("embedded dashboard template's templating.list is a %T, want an array", templating["list"])
	}
	variables := make(map[string]map[string]any, len(list))
	for i, entry := range list {
		variable, ok := entry.(map[string]any)
		if !ok {
			return "", fmt.Errorf("embedded dashboard template's templating.list[%d] is a %T, want an object", i, entry)
		}
		name, ok := variable["name"].(string)
		if !ok {
			return "", fmt.Errorf("embedded dashboard template's templating.list[%d] has a %T name, want a string", i, variable["name"])
		}
		variables[name] = variable
	}

	// Patched by name rather than by templating.list position: the two
	// variables carry interchangeable-looking strings, so transposing the
	// entries in the embedded file would resolve $namespace to the app name
	// and $app to the namespace in every panel query — a dashboard that still
	// renders and still parses while matching nothing.
	for _, patch := range []struct{ name, value string }{
		{"namespace", app.Namespace},
		{"app", app.Name},
	} {
		variable, ok := variables[patch.name]
		if !ok {
			return "", fmt.Errorf("embedded dashboard template's templating.list has no variable named %q", patch.name)
		}
		if err := setTemplateVariableValue(variable, patch.value); err != nil {
			return "", fmt.Errorf("patch the $%s template variable: %w", patch.name, err)
		}
	}

	raw, err := json.Marshal(dashboard)
	if err != nil {
		return "", fmt.Errorf("marshal the rendered dashboard: %w", err)
	}

	return string(raw), nil
}

// setTemplateVariableValue patches one entry of templating.list in place,
// setting both the constant variable's query and its current value/text so
// Grafana renders the variable as already resolved rather than prompting.
func setTemplateVariableValue(variable map[string]any, value string) error {
	variable["query"] = value

	current, ok := variable["current"].(map[string]any)
	if !ok {
		return fmt.Errorf("template variable has no current object")
	}
	current["value"] = value
	current["text"] = value

	return nil
}

// desiredDashboardConfigMap builds the server-side apply request for the
// dashboard ConfigMap, on the typed apply-configuration path (ADR-0013) like
// desiredService — unlike the three third-party kinds above, a ConfigMap is a
// type this package already compiles against.
//
// Labels are selectorLabels plus grafana_dashboard: "1", the Grafana sidecar
// convention that tells a dashboard-loading sidecar to pick this ConfigMap up;
// stackChildLabelsMap is not used here because this builder stays on the typed
// path, which takes map[string]string labels directly.
func desiredDashboardConfigMap(app *platformv1alpha1.ManagedApp) (*corev1ac.ConfigMapApplyConfiguration, error) {
	rendered, err := renderDashboard(app)
	if err != nil {
		return nil, fmt.Errorf("render the dashboard for %s/%s: %w", app.Namespace, app.Name, err)
	}

	labels := selectorLabels(app)
	labels["grafana_dashboard"] = "1"

	return corev1ac.ConfigMap(dashboardConfigMapName(app), app.Namespace).
		WithLabels(labels).
		WithOwnerReferences(ownerReference(app)).
		WithData(map[string]string{app.Name + ".json": rendered}), nil
}

// deploymentFromApplyResult converts the apply configuration the API server
// filled in on the way back — typedClient.Apply unmarshals the whole response
// object, status and all, into the configuration it was handed — into the typed
// Deployment that deriveConditions reads.
//
// A JSON round-trip rather than a field-by-field copier on purpose: the two
// types are generated from the same OpenAPI schema with the same JSON tags, so
// the marshaller already knows every field. A hand-written copier would have to
// be extended every time a status field starts mattering, and would silently
// drop the one nobody remembered.
func deploymentFromApplyResult(ac *appsv1ac.DeploymentApplyConfiguration) (*appsv1.Deployment, error) {
	raw, err := json.Marshal(ac)
	if err != nil {
		return nil, fmt.Errorf("marshal the applied Deployment: %w", err)
	}

	dep := &appsv1.Deployment{}
	if err := json.Unmarshal(raw, dep); err != nil {
		return nil, fmt.Errorf("unmarshal the applied Deployment: %w", err)
	}

	return dep, nil
}

// deriveConditions maps the observed Deployment onto the Ready and Progressing
// conditions of app. A non-nil ensureErr means the reconcile could not put the
// owned objects in place, and dep may then be nil; when ensureErr is nil, dep
// must be the Deployment that was ensured.
//
// The two conditions read different fields of the same status because they
// answer different questions.
//
// Ready is availability and nothing else — how many replicas are serving
// traffic, whatever pod template they run. It deliberately ignores whether a
// rollout is outstanding, including the case where the Deployment has not even
// observed the new spec yet: the old ReplicaSet keeps serving across a spec
// edit, so a Ready that dipped False there would flap on every routine GitOps
// sync and trip `kubectl wait --for=condition=Ready` on a workload that never
// stopped working.
//
// Progressing adds the two replica counts that describe the rollout itself,
// which is what `kubectl rollout status` compares:
//
//   - updatedReplicas < desired — not every new-template pod exists yet;
//   - replicas > updatedReplicas — old-template pods have not been retired yet.
//
// Both are needed. updatedReplicas counts pods that *exist* with the current
// template, not pods that work, so at one replica — where maxSurge 25% rounds up
// to one and maxUnavailable rounds down to zero — the new pod is created
// immediately and updatedReplicas reaches the desired count within milliseconds
// even when that pod can never start. A wedged rollout then sits at
// replicas=2, updatedReplicas=1, availableReplicas=1 against desired=1, and only
// the second check sees it. The first check is just as necessary: during a
// scale-down every remaining pod carries the current template, so replicas and
// updatedReplicas move down together and the second check stays false.
//
// Progressing=True says only that a rollout has not finished, not that it is
// stuck: telling those apart needs the Deployment's own
// ProgressDeadlineExceeded condition, which is deliberately left to a later
// milestone.
//
// The returned conditions carry ObservedGeneration and a reason, but no
// LastTransitionTime: the caller applies them with meta.SetStatusCondition,
// which owns that field and only advances it when the status actually flips.
func deriveConditions(
	app *platformv1alpha1.ManagedApp,
	dep *appsv1.Deployment,
	ensureErr error,
) []metav1.Condition {
	ready := metav1.Condition{Type: platformv1alpha1.ConditionReady, ObservedGeneration: app.Generation}
	progressing := metav1.Condition{Type: platformv1alpha1.ConditionProgressing, ObservedGeneration: app.Generation}

	if ensureErr != nil {
		// Not progressing either: nothing is converging, because the write that
		// would start the convergence is what failed.
		// Deliberately not a list of kinds. ensureOwnedObjects converges six
		// objects, any of which can be the one that failed, and the wrapped error
		// this message interpolates already names it — so enumerating them here
		// would be a second, unmaintained copy of that list that goes stale the
		// next time the owned set changes. Phrased like the other two controllers'
		// ("failed to ensure the stack's children").
		message := fmt.Sprintf("failed to ensure the app's owned objects: %v", ensureErr)
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonReconcileFailed, message
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonReconcileFailed, message
		return []metav1.Condition{ready, progressing}
	}

	// The in-cluster spec, not the CR's: during a scale-down it is what the
	// rollout is actually converging to, and it is what availableReplicas is
	// reported against. Nil-guarded for objects the API server never defaulted.
	desired := defaultReplicas
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}

	// Ready, from availability alone, in every branch below.
	availability := fmt.Sprintf("%d/%d replicas available", dep.Status.AvailableReplicas, desired)
	if dep.Status.AvailableReplicas >= desired {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionTrue, reasonAvailable, availability
	} else {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonRolloutInProgress, availability
	}

	switch {
	case dep.Status.ObservedGeneration < dep.Generation:
		// The Deployment controller has not looked at this spec yet, so its
		// replica counts still describe the previous one — which is why the
		// message says that rather than quoting counts of the wrong generation.
		progressing.Status, progressing.Reason = metav1.ConditionTrue, reasonRolloutInProgress
		progressing.Message = fmt.Sprintf("Deployment %s/%s has not observed generation %d yet (last observed %d)",
			dep.Namespace, dep.Name, dep.Generation, dep.Status.ObservedGeneration)
	case dep.Status.AvailableReplicas < desired:
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionTrue, reasonRolloutInProgress, availability
	case dep.Status.UpdatedReplicas < desired || dep.Status.Replicas > dep.Status.UpdatedReplicas:
		// Every replica is serving, but the rollout is not done: either the new
		// pods do not all exist yet, or the old ones are still running alongside
		// them. Ready stays True on purpose — a pod really is serving traffic.
		progressing.Status, progressing.Reason = metav1.ConditionTrue, reasonRolloutInProgress
		progressing.Message = fmt.Sprintf(
			"%d/%d replicas updated to the current pod template, %d running in total (%s)",
			dep.Status.UpdatedReplicas, desired, dep.Status.Replicas, availability)
	default:
		// Includes desired 0: an app scaled to nothing is in its desired state,
		// not perpetually progressing towards it.
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonAvailable, availability
	}

	return []metav1.Condition{ready, progressing}
}
