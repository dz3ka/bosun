// These tests exercise no bosun code. They prove the test environment itself:
// that the third-party CRDs vendored into config/crd/vendor are installed in
// envtest's API server, and that the API server is enforcing their schemas rather
// than storing whatever it is sent.
//
// That distinction is the whole reason the schemas are vendored. Bosun writes
// CloudNativePG Clusters and Redpanda Topics as *unstructured.Unstructured and
// takes no typed Go import on either project, so nothing in this repo would catch
// a malformed write. Without the vendored CRDs the API server would reject those
// writes with a NotFound for an unregistered kind — an error, and therefore
// indistinguishable from real validation to any test that only asserts "create
// failed". The rejection case below asserts an Invalid specifically, so it cannot
// pass against an API server that has never heard of a Topic.
package controller_test

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The five GroupVersionKinds bosun writes without a typed Go import, spelled out
// as the literals they are for the same reason the event reasons in
// managedapp_envtest_test.go are restated there: what identifies a resource to the
// API server is these three strings, and the vendored CRDs are the only thing that
// makes them resolvable at all.
var (
	cnpgClusterGVK    = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	redpandaTopicGVK  = schema.GroupVersionKind{Group: "cluster.redpanda.com", Version: "v1alpha2", Kind: "Topic"}
	serviceMonitorGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}
	prometheusRuleGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "PrometheusRule"}
	otelCollectorGVK  = schema.GroupVersionKind{Group: "opentelemetry.io", Version: "v1beta1", Kind: "OpenTelemetryCollector"}
)

func TestVendoredThirdPartyCRDsAreInstalled(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	t.Run("a minimal CloudNativePG Cluster round-trips", func(t *testing.T) {
		// spec.instances is the CRD's only required field, so this is the smallest
		// Cluster the API server will accept.
		cluster := newThirdPartyObject(cnpgClusterGVK, namespace, "vendored-cnpg-cluster", map[string]any{
			"instances": int64(1),
		})
		if err := c.Create(ctx, cluster); err != nil {
			t.Fatalf("create CNPG Cluster: %v", err)
		}

		stored := getThirdPartyObject(ctx, t, c, cnpgClusterGVK, namespace, "vendored-cnpg-cluster")
		instances, found, err := unstructured.NestedInt64(stored.Object, "spec", "instances")
		if err != nil {
			t.Fatalf("read spec.instances: %v", err)
		}
		if !found {
			t.Fatal("spec.instances not present on the stored Cluster, want 1")
		}
		if instances != 1 {
			t.Errorf("spec.instances = %d, want 1", instances)
		}
	})

	t.Run("a Redpanda Topic naming a cluster round-trips", func(t *testing.T) {
		// The topic's name is metadata.name. spec.partitions and
		// spec.replicationFactor are optional; spec.cluster.clusterRef.name is not
		// really optional — two CEL rules together require it, one on spec (cluster
		// or kafkaApiSpec) and one on spec.cluster (clusterRef or
		// staticConfiguration).
		topic := newThirdPartyObject(redpandaTopicGVK, namespace, "vendored-redpanda-topic", map[string]any{
			"cluster": map[string]any{
				"clusterRef": map[string]any{"name": "payments"},
			},
		})
		if err := c.Create(ctx, topic); err != nil {
			t.Fatalf("create Redpanda Topic: %v", err)
		}

		stored := getThirdPartyObject(ctx, t, c, redpandaTopicGVK, namespace, "vendored-redpanda-topic")
		name, found, err := unstructured.NestedString(stored.Object, "spec", "cluster", "clusterRef", "name")
		if err != nil {
			t.Fatalf("read spec.cluster.clusterRef.name: %v", err)
		}
		if !found {
			t.Fatal("spec.cluster.clusterRef.name not present on the stored Topic, want \"payments\"")
		}
		if name != "payments" {
			t.Errorf("spec.cluster.clusterRef.name = %q, want %q", name, "payments")
		}
	})

	// This is the case the vendoring exists for: the API server, not bosun, is what
	// enforces the third-party contract. spec is sent as an explicit empty object
	// because the CRD does not require spec at all, and a CEL rule on an absent
	// field never runs.
	t.Run("a Redpanda Topic naming no cluster is rejected", func(t *testing.T) {
		topic := newThirdPartyObject(redpandaTopicGVK, namespace, "vendored-redpanda-topic-no-cluster", map[string]any{})

		err := c.Create(ctx, topic)
		if err == nil {
			t.Fatal("create Redpanda Topic error = nil, want the CEL rule requiring cluster or kafkaApiSpec to reject it")
		}
		// Invalid specifically, not merely non-nil: a NotFound here would mean the
		// vendored CRD never installed and the test is proving nothing.
		if !apierrors.IsInvalid(err) {
			t.Errorf("create Redpanda Topic error = %v, want an Invalid from the CRD's CEL validation", err)
		}
	})

	// bosun's ManagedApp Service is deliberately unnamed on its port, so the
	// ServiceMonitor M6 creates has to address it by targetPort, not port. This
	// subtest is what settles whether endpoints[].targetPort is still served in
	// the pinned schema, not just whether ServiceMonitor round-trips at all.
	t.Run("a minimal ServiceMonitor using targetPort round-trips", func(t *testing.T) {
		// spec.selector and spec.endpoints are both required; targetPort is the
		// only field this subtest cares about on the one endpoint.
		serviceMonitor := newThirdPartyObject(serviceMonitorGVK, namespace, "vendored-service-monitor", map[string]any{
			"selector": map[string]any{
				"matchLabels": map[string]any{"app.kubernetes.io/name": "vendored-service-monitor"},
			},
			"endpoints": []any{
				map[string]any{"targetPort": "http"},
			},
		})
		if err := c.Create(ctx, serviceMonitor); err != nil {
			t.Fatalf("create ServiceMonitor: %v", err)
		}

		stored := getThirdPartyObject(ctx, t, c, serviceMonitorGVK, namespace, "vendored-service-monitor")
		endpoints, found, err := unstructured.NestedSlice(stored.Object, "spec", "endpoints")
		if err != nil {
			t.Fatalf("read spec.endpoints: %v", err)
		}
		if !found || len(endpoints) != 1 {
			t.Fatalf("spec.endpoints = %v, want exactly one endpoint", endpoints)
		}
		endpoint, ok := endpoints[0].(map[string]any)
		if !ok {
			t.Fatalf("spec.endpoints[0] = %#v, want an object", endpoints[0])
		}
		if targetPort, _ := endpoint["targetPort"].(string); targetPort != "http" {
			t.Errorf("spec.endpoints[0].targetPort = %q, want %q", targetPort, "http")
		}
	})

	t.Run("a minimal PrometheusRule round-trips", func(t *testing.T) {
		// spec has no required fields at all, but a round trip that never writes
		// anything under spec would not prove the schema is being enforced for
		// real, so this sends the smallest rule group the CRD actually defines:
		// a named group with one rule, and a rule needs only expr.
		rule := newThirdPartyObject(prometheusRuleGVK, namespace, "vendored-prometheus-rule", map[string]any{
			"groups": []any{
				map[string]any{
					"name": "vendored-prometheus-rule",
					"rules": []any{
						map[string]any{"expr": "up"},
					},
				},
			},
		})
		if err := c.Create(ctx, rule); err != nil {
			t.Fatalf("create PrometheusRule: %v", err)
		}

		stored := getThirdPartyObject(ctx, t, c, prometheusRuleGVK, namespace, "vendored-prometheus-rule")
		groups, found, err := unstructured.NestedSlice(stored.Object, "spec", "groups")
		if err != nil {
			t.Fatalf("read spec.groups: %v", err)
		}
		if !found || len(groups) != 1 {
			t.Fatalf("spec.groups = %v, want exactly one group", groups)
		}
		group, ok := groups[0].(map[string]any)
		if !ok {
			t.Fatalf("spec.groups[0] = %#v, want an object", groups[0])
		}
		if name, _ := group["name"].(string); name != "vendored-prometheus-rule" {
			t.Errorf("spec.groups[0].name = %q, want %q", name, "vendored-prometheus-rule")
		}
	})

	t.Run("a minimal OpenTelemetryCollector v1beta1 round-trips", func(t *testing.T) {
		// spec.config is the only required spec field, but the CRD nests further
		// required fields inside it: receivers, exporters, and service are all
		// required, and service.pipelines requires each pipeline to name its own
		// receivers and exporters.
		collector := newThirdPartyObject(otelCollectorGVK, namespace, "vendored-otel-collector", map[string]any{
			"config": map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{"grpc": map[string]any{}},
					},
				},
				"exporters": map[string]any{
					"debug": map[string]any{},
				},
				"service": map[string]any{
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers": []any{"otlp"},
							"exporters": []any{"debug"},
						},
					},
				},
			},
		})
		if err := c.Create(ctx, collector); err != nil {
			t.Fatalf("create OpenTelemetryCollector: %v", err)
		}

		stored := getThirdPartyObject(ctx, t, c, otelCollectorGVK, namespace, "vendored-otel-collector")
		receivers, found, err := unstructured.NestedStringSlice(stored.Object, "spec", "config", "service", "pipelines", "traces", "receivers")
		if err != nil {
			t.Fatalf("read spec.config.service.pipelines.traces.receivers: %v", err)
		}
		if !found || len(receivers) != 1 {
			t.Fatalf("spec.config.service.pipelines.traces.receivers = %v, want exactly [otlp]", receivers)
		}
		if receivers[0] != "otlp" {
			t.Errorf("spec.config.service.pipelines.traces.receivers[0] = %q, want %q", receivers[0], "otlp")
		}
	})

	// This is the case the vendoring exists for on the OpenTelemetryCollector
	// kind: the API server, not bosun, is what enforces that a config missing
	// exporters is not a valid collector. exporters is dropped from an otherwise
	// valid config, so this trips the CRD's own required-field check rather than
	// any other constraint.
	t.Run("an OpenTelemetryCollector config omitting exporters is rejected", func(t *testing.T) {
		collector := newThirdPartyObject(otelCollectorGVK, namespace, "vendored-otel-collector-no-exporters", map[string]any{
			"config": map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{"grpc": map[string]any{}},
					},
				},
				"service": map[string]any{
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers": []any{"otlp"},
							"exporters": []any{"debug"},
						},
					},
				},
			},
		})

		err := c.Create(ctx, collector)
		if err == nil {
			t.Fatal("create OpenTelemetryCollector error = nil, want the schema's required exporters field to reject it")
		}
		// Invalid specifically, not merely non-nil: a NotFound here would mean the
		// vendored CRD never installed and the test is proving nothing.
		if !apierrors.IsInvalid(err) {
			t.Errorf("create OpenTelemetryCollector error = %v, want an Invalid from the CRD's required-field validation", err)
		}
	})
}

// newThirdPartyObject builds the unstructured form bosun itself uses for kinds it
// writes but does not own: a GVK, a name, and a spec map, with no typed Go
// dependency on the project that defines the kind.
func newThirdPartyObject(gvk schema.GroupVersionKind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

func getThirdPartyObject(ctx context.Context, t *testing.T, c client.Client, gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	t.Helper()

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		t.Fatalf("get %s %s/%s: %v", gvk.Kind, namespace, name, err)
	}
	return obj
}
