package install

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/api/v1beta1"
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

// quietTestAudit answers every quiet-window query with one write by the
// configured subject. The write is pinned to the first query's end, so the
// window moves once and a shorter context deadline sees the unquiet window.
type quietTestAudit struct {
	user string
	seen bool
	at   time.Time
}

// Events implements AuditSource.
func (a *quietTestAudit) Events(_ context.Context, _, to time.Time) ([]AuditEvent, error) {
	if !a.seen {
		a.seen = true
		a.at = to
	}
	if a.at.IsZero() {
		return nil, nil
	}
	return []AuditEvent{{
		Verb: "create", User: a.user, At: a.at,
		Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "kube-system", Name: "probe"},
	}}, nil
}

// TestWaitQuiet__failsWhenAKOSSubjectWritesInsideTheWindow pins C-15's quiet
// period: a write by a KOS subject restarts the observed quiet, so a wait that
// cannot outlast it fails and names the writer; a write by any other identity
// is not the installation's and lets the wait pass.
func TestWaitQuiet__failsWhenAKOSSubjectWritesInsideTheWindow(t *testing.T) {
	installer := "system:serviceaccount:kos-system:kos-installer"
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	audit := &quietTestAudit{user: installer}
	if err := WaitQuiet(ctx, audit, []string{installer}, 300*time.Millisecond); err == nil {
		t.Fatalf("WaitQuiet returned nil after a write by %q inside the quiet window", audit.user)
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitQuiet error = %v, want the context deadline", err)
	} else if IsUnavailable(err) {
		t.Fatalf("WaitQuiet error = %v, want a failed wait, not an unavailable audit", err)
	}

	otherCtx, otherCancel := context.WithTimeout(context.Background(), time.Second)
	defer otherCancel()
	other := &quietTestAudit{user: "system:serviceaccount:kube-system:statefulset-controller"}
	if err := WaitQuiet(otherCtx, other, []string{installer}, 30*time.Millisecond); err != nil {
		t.Fatalf("WaitQuiet failed on a write by %q, which is not a KOS subject: %v", other.user, err)
	}
}

// flipProviderReconciled marks the test Provider's Reconciled condition true.
func flipProviderReconciled(ctx context.Context, client *dynamicfake.FakeDynamicClient) error {
	object, err := client.Resource(providerResource).Get(ctx, "kos-notification", metav1.GetOptions{})
	if err != nil {
		return err
	}
	conditions, found, err := unstructured.NestedSlice(object.Object, "status", "conditions")
	if err != nil || !found {
		return err
	}
	for _, entry := range conditions {
		fields, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if fields["type"] == api.ConditionReconciled {
			fields["status"] = string(metav1.ConditionTrue)
		}
	}
	if err := unstructured.SetNestedSlice(object.Object, conditions, "status", "conditions"); err != nil {
		return err
	}
	_, err = client.Resource(providerResource).Update(ctx, object, metav1.UpdateOptions{})
	return err
}

// TestWaitSettled__holdsWhileAnObjectIsUnreconciledAndReleasesWhenReconciled
// pins C-15's settle observation point: an object whose Reconciled is false
// holds the window until the timeout fails naming it, and the same wait
// releases once the condition turns true.
func TestWaitSettled__holdsWhileAnObjectIsUnreconciledAndReleasesWhenReconciled(t *testing.T) {
	ctx := context.Background()
	unreconciled := providerClient(condition(api.ConditionReconciled, metav1.ConditionFalse))
	err := WaitSettled(ctx, unreconciled, providerDiscovery(), nil, time.Nanosecond, nil)
	if err == nil {
		t.Fatal("WaitSettled returned nil for an unreconciled Provider")
	}
	if !strings.Contains(err.Error(), "kos-notification") || !strings.Contains(err.Error(), "Reconciled=False") {
		t.Fatalf("WaitSettled error = %v, want a timeout naming Reconciled=False", err)
	}

	client := providerClient(condition(api.ConditionReconciled, metav1.ConditionFalse))
	polls := 0
	err = WaitSettled(ctx, client, providerDiscovery(), nil, 2*time.Second, func(ctx context.Context, _ time.Duration) error {
		polls++
		return flipProviderReconciled(ctx, client)
	})
	if err != nil {
		t.Fatalf("WaitSettled after Reconcile turned true: %v", err)
	}
	if polls != 1 {
		t.Fatalf("polls = %d, want the wait to observe the flip once", polls)
	}
}
