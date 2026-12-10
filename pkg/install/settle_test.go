package install

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/provider"
)

// providerResource is the cluster resource the settle walk lists.
var providerResource = schema.GroupVersionResource{
	Group: api.Group, Version: v1beta1.Version, Resource: "providers",
}

// settleDiscovery serves the preferred resources of the settle walk. Only
// ServerPreferredResources is exercised, so the rest of the interface stays
// unset.
type settleDiscovery struct {
	discovery.DiscoveryInterface
	resources []*metav1.APIResourceList
}

// ServerPreferredResources returns the resources the test declares.
func (d settleDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	return d.resources, nil
}

// providerDiscovery serves a Provider resource and no job or claim resource,
// which the settle walk reads after the objects.
func providerDiscovery() settleDiscovery {
	return settleDiscovery{resources: []*metav1.APIResourceList{{
		GroupVersion: v1beta1.GroupVersion.String(),
		APIResources: []metav1.APIResource{{Name: "providers", Kind: "Provider"}},
	}}}
}

// providerClient serves one Provider named like the extension component that
// registered it.
func providerClient(conditions ...metav1.Condition) *dynamicfake.FakeDynamicClient {
	entries := make([]any, 0, len(conditions))
	for _, condition := range conditions {
		entries = append(entries, map[string]any{
			"type": condition.Type, "status": string(condition.Status),
		})
	}
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1beta1.GroupVersion.String(),
		"kind":       "Provider",
		"metadata":   map[string]any{"name": "kos-notification"},
		"status":     map[string]any{"conditions": entries},
	}}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{providerResource: "ProviderList"},
		object,
	)
}

// condition builds one reported condition.
func condition(conditionType string, status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status}
}

// healthyProvider is a settled provider: Reconciled and the positive
// conditions are true, and both blockage conditions are false (C-47).
func healthyProvider() []metav1.Condition {
	return []metav1.Condition{
		condition(api.ConditionReconciled, metav1.ConditionTrue),
		condition(provider.ConditionRegistered, metav1.ConditionTrue),
		condition(provider.ConditionVerified, metav1.ConditionTrue),
		condition(provider.ConditionUpgradeBlocked, metav1.ConditionFalse),
		condition(provider.ConditionReady, metav1.ConditionTrue),
		condition(provider.ConditionDeprovisionBlocked, metav1.ConditionFalse),
	}
}

// settledReason runs the observation point once.
func settledReason(t *testing.T, conditions []metav1.Condition) string {
	t.Helper()
	reason, err := settled(context.Background(), providerClient(conditions...), providerDiscovery(), nil)
	if err != nil {
		t.Fatalf("settled: %v", err)
	}
	return reason
}

// TestSettled__healthy_provider_with_false_blockage_conditions_settles pins
// C-47 and C-15: UpgradeBlocked and DeprovisionBlocked read false on a healthy
// provider and must not hold the install window open.
func TestSettled__healthy_provider_with_false_blockage_conditions_settles(t *testing.T) {
	if reason := settledReason(t, healthyProvider()); reason != "" {
		t.Fatalf("settled reason = %q, want the window settled on a healthy provider", reason)
	}
}

// TestSettled__upgrade_blocked_provider_holds_the_window pins C-48: a true
// UpgradeBlocked is a hold and keeps the window open.
func TestSettled__upgrade_blocked_provider_holds_the_window(t *testing.T) {
	conditions := healthyProvider()
	conditions[3] = condition(provider.ConditionUpgradeBlocked, metav1.ConditionTrue)

	reason := settledReason(t, conditions)
	if !strings.Contains(reason, "kos-notification") || !strings.Contains(reason, "UpgradeBlocked=True") {
		t.Fatalf("settled reason = %q, want a hold naming UpgradeBlocked=True", reason)
	}
}

// TestSettled__deprovision_blocked_provider_holds_the_window pins C-48: a true
// DeprovisionBlocked is a hold and keeps the window open.
func TestSettled__deprovision_blocked_provider_holds_the_window(t *testing.T) {
	conditions := healthyProvider()
	conditions[5] = condition(provider.ConditionDeprovisionBlocked, metav1.ConditionTrue)

	reason := settledReason(t, conditions)
	if !strings.Contains(reason, "kos-notification") || !strings.Contains(reason, "DeprovisionBlocked=True") {
		t.Fatalf("settled reason = %q, want a hold naming DeprovisionBlocked=True", reason)
	}
}

// TestSettled__unreconciled_provider_holds_the_window pins C-07 and C-15: an
// object whose Reconciled is not true is not settled, whatever else it reports.
func TestSettled__unreconciled_provider_holds_the_window(t *testing.T) {
	conditions := healthyProvider()
	conditions[0] = condition(api.ConditionReconciled, metav1.ConditionFalse)

	reason := settledReason(t, conditions)
	if !strings.Contains(reason, "kos-notification") || !strings.Contains(reason, "Reconciled=False") {
		t.Fatalf("settled reason = %q, want a hold naming Reconciled=False", reason)
	}
}

// TestSettled__provider_with_a_false_positive_condition_holds_the_window pins
// C-47 on the other side: Registered, Verified and Ready are positive claims,
// so a false one is a failure and keeps the window open.
func TestSettled__provider_with_a_false_positive_condition_holds_the_window(t *testing.T) {
	conditions := healthyProvider()
	conditions[2] = condition(provider.ConditionVerified, metav1.ConditionFalse)

	reason := settledReason(t, conditions)
	if !strings.Contains(reason, "kos-notification") || !strings.Contains(reason, "Verified=False") {
		t.Fatalf("settled reason = %q, want a hold naming Verified=False", reason)
	}
}

// claimResource is the class the settle walk reads after the objects.
var settleClaimResource = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}

// TestSettled__pending_claim_holds_the_window pins C-15's last observation
// point: a KOS-created claim that is not bound yet keeps the window open, and a
// bound one settles.
func TestSettled__pending_claim_holds_the_window(t *testing.T) {
	discovery := settleDiscovery{resources: []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{{Name: "persistentvolumeclaims", Kind: "PersistentVolumeClaim", Namespaced: true}},
	}}}
	claim := func(phase string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "PersistentVolumeClaim",
			"metadata": map[string]any{
				"name": "data", "namespace": "shop",
				"labels": map[string]any{markers.ManagedBy: "kosd"},
			},
			"status": map[string]any{"phase": phase},
		}}
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{settleClaimResource: "PersistentVolumeClaimList"},
		claim("Pending"),
	)
	reason, err := settled(context.Background(), client, discovery, nil)
	if err != nil {
		t.Fatalf("settled: %v", err)
	}
	if !strings.Contains(reason, "claim shop/data is pending") {
		t.Fatalf("reason = %q, want the pending claim named", reason)
	}

	client = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{settleClaimResource: "PersistentVolumeClaimList"},
		claim("Bound"),
	)
	if reason, err := settled(context.Background(), client, discovery, nil); err != nil || reason != "" {
		t.Fatalf("settled = %q, %v; want a bound claim to settle the window", reason, err)
	}
}

// TestSettled__running_job_holds_the_window pins C-15's job observation: a
// KOS-derived job still running keeps the window open, and a finished one does
// not.
func TestSettled__running_job_holds_the_window(t *testing.T) {
	discovery := settleDiscovery{resources: []*metav1.APIResourceList{{
		GroupVersion: "batch/v1",
		APIResources: []metav1.APIResource{{Name: "jobs", Kind: "Job", Namespaced: true}},
	}}}
	jobResource := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	job := func(active int64) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "batch/v1",
			"kind":       "Job",
			"metadata": map[string]any{
				"name": "backup", "namespace": "shop",
				"labels": map[string]any{markers.ManagedBy: "kosd"},
			},
			"status": map[string]any{"active": active},
		}}
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{jobResource: "JobList"},
		job(1),
	)
	reason, err := settled(context.Background(), client, discovery, nil)
	if err != nil {
		t.Fatalf("settled: %v", err)
	}
	if !strings.Contains(reason, "job shop/backup is still running") {
		t.Fatalf("reason = %q, want the running job named", reason)
	}

	client = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{jobResource: "JobList"},
		job(0),
	)
	if reason, err := settled(context.Background(), client, discovery, nil); err != nil || reason != "" {
		t.Fatalf("settled = %q, %v; want a finished job to settle the window", reason, err)
	}
}
