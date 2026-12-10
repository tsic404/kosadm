package install

import (
	"context"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclientsetfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/markers"
)

// configMapObject builds the kernel's read-group handoff.
func configMapObject(groups string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      readGroupsConfigMap,
			"namespace": "kos-system",
		},
		"data": map[string]any{readGroupsKey: groups},
	}}
}

// clusterRoleObject builds the control-plane role with one static rule and one
// extension rule.
func clusterRoleObject(extensionGroup string, managed bool) *unstructured.Unstructured {
	labels := map[string]any{}
	if managed {
		labels[markers.ManagedBy] = "kosd"
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "ClusterRole",
		"metadata": map[string]any{
			"name":   ControlPlaneName,
			"labels": labels,
		},
		"rules": []any{
			map[string]any{"apiGroups": []any{api.Group}, "resources": []any{"*"}, "verbs": []any{"*"}},
			map[string]any{"apiGroups": []any{extensionGroup}, "resources": []any{"*"}, "verbs": []any{"get", "list", "watch"}},
		},
	}}
}

// TestReadDeclaredGroupsReadsTheKernelHandoff pins the namespaced handoff the
// installation reads to render the cluster-scoped grant (KOSD-C-04).
func TestReadDeclaredGroupsReadsTheKernelHandoff(t *testing.T) {
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(),
		configMapObject(`["widgets.example.test","notification.kos.tsic.top"]`))
	groups, found, err := ReadDeclaredGroups(context.Background(), client, "kos-system")
	if err != nil {
		t.Fatalf("read the groups: %v", err)
	}
	if !found || len(groups) != 2 || groups[0] != "notification.kos.tsic.top" || groups[1] != "widgets.example.test" {
		t.Fatalf("groups = %v found = %v, want the sorted handoff", groups, found)
	}
}

// TestReadDeclaredGroupsWithoutAHandoff keeps a missing ConfigMap distinct from
// an empty one, so the installation preserves an existing grant.
func TestReadDeclaredGroupsWithoutAHandoff(t *testing.T) {
	groups, found, err := ReadDeclaredGroups(context.Background(), fake.NewSimpleDynamicClient(runtime.NewScheme()), "kos-system")
	if err != nil {
		t.Fatalf("read a missing handoff: %v", err)
	}
	if found || len(groups) != 0 {
		t.Fatalf("groups = %v found = %v, want no handoff", groups, found)
	}
}

// TestExistingExtensionGroupsKeepsServedReads reads the extension groups a
// served role already carries.
func TestExistingExtensionGroupsKeepsServedReads(t *testing.T) {
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), clusterRoleObject("widgets.example.test", true))
	groups, err := ExistingExtensionGroups(context.Background(), client)
	if err != nil {
		t.Fatalf("read the served groups: %v", err)
	}
	if len(groups) != 1 || groups[0] != "widgets.example.test" {
		t.Fatalf("groups = %v, want the served extension group", groups)
	}
}

// TestApplyClusterRoleRulesReplacesOnlyTheInstallationRole pins KOSD-C-04:
// the installation's own role is rewritten, while a role it does not own is
// left alone.
func TestApplyClusterRoleRulesReplacesOnlyTheInstallationRole(t *testing.T) {
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), clusterRoleObject("old.example.test", true))
	document := Document{
		GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
		Object: clusterRoleObject("new.example.test", true),
	}
	if err := applyClusterRoleRules(context.Background(), client, document); err != nil {
		t.Fatalf("replace the role rules: %v", err)
	}
	role, err := client.Resource(document.GVR).Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the role back: %v", err)
	}
	rules, _, err := unstructured.NestedSlice(role.Object, "rules")
	if err != nil {
		t.Fatalf("read the rules: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("rules = %v, want the static and new extension rules", rules)
	}
	extensionRule, _ := rules[1].(map[string]any)
	groups, _ := extensionRule["apiGroups"].([]any)
	if len(groups) != 1 || groups[0] != "new.example.test" {
		t.Fatalf("extension rule = %v, want the replacement group", extensionRule)
	}

	unowned := fake.NewSimpleDynamicClient(runtime.NewScheme(), clusterRoleObject("old.example.test", false))
	if err := applyClusterRoleRules(context.Background(), unowned, document); err != nil {
		t.Fatalf("leave an unowned role alone: %v", err)
	}
	role, err = unowned.Resource(document.GVR).Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the unowned role back: %v", err)
	}
	rules, _, _ = unstructured.NestedSlice(role.Object, "rules")
	extensionRule, _ = rules[1].(map[string]any)
	groups, _ = extensionRule["apiGroups"].([]any)
	if len(groups) != 1 || groups[0] != "old.example.test" {
		t.Fatalf("unowned extension rule = %v, want it untouched", extensionRule)
	}
}

// TestStaticGroupsAreTheRenderedSet pins the groups the rendered control-plane
// role always covers; the read-grant controller uses the same names to tell a
// static rule from an extension one.
func TestStaticGroupsAreTheRenderedSet(t *testing.T) {
	want := []string{"", api.Group, "apiextensions.k8s.io", "admissionregistration.k8s.io", "storage.k8s.io", "networking.k8s.io", "rbac.authorization.k8s.io"}
	if len(staticGroups) != len(want) {
		t.Fatalf("static groups = %v, want %v", staticGroups, want)
	}
	for _, group := range want {
		if !staticGroups[group] {
			t.Fatalf("static group %q is not in the installation's set", group)
		}
	}
}

// TestPublishedExtensionGroupsFiltersHandoffByServedDefinition pins the
// install-path boundary: a ConfigMap the control-plane identity can write
// cannot add a group unless the cluster serves a version of its definition and
// the API server marked it Established.
func TestPublishedExtensionGroupsFiltersHandoffByServedDefinition(t *testing.T) {
	definition := func(name, group string, served, established bool) *apiextensionsv1.CustomResourceDefinition {
		object := &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: group,
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
					Name:   "v1",
					Served: served,
				}},
			},
		}
		if established {
			object.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{{
				Type:   apiextensionsv1.Established,
				Status: apiextensionsv1.ConditionTrue,
			}}
		}
		return object
	}
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		},
		configMapObject(`["","bad group","apps","served.example.test","unserved.example.test","pending.example.test"]`),
	)
	extensions := apiextensionsclientsetfake.NewSimpleClientset(
		definition("served.served.example.test", "served.example.test", true, true),
		definition("unserved.unserved.example.test", "unserved.example.test", false, true),
		definition("pending.pending.example.test", "pending.example.test", true, false),
	)
	groups, err := PublishedExtensionGroups(context.Background(), client, extensions, nil, "kos-system")
	if err != nil {
		t.Fatalf("filter the handoff: %v", err)
	}
	if len(groups) != 1 || groups[0] != "served.example.test" {
		t.Fatalf("groups = %v, want only the served and established definition", groups)
	}
}

// extensionRuleGroups reads the groups of the extension rule of one role.
func extensionRuleGroups(t *testing.T, client *fake.FakeDynamicClient) []string {
	t.Helper()
	role, err := client.Resource(schema.GroupVersionResource{
		Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles",
	}).Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the control-plane role: %v", err)
	}
	rules, _, err := unstructured.NestedSlice(role.Object, "rules")
	if err != nil {
		t.Fatalf("read the rules: %v", err)
	}
	if len(rules) == 0 {
		return nil
	}
	last, _ := rules[len(rules)-1].(map[string]any)
	raw, _ := last["apiGroups"].([]any)
	groups := make([]string, 0, len(raw))
	for _, value := range raw {
		if group, ok := value.(string); ok {
			groups = append(groups, group)
		}
	}
	return groups
}

// TestSetExtensionReadGroups__replacesTheInstallationGrant pins KOSD-C-04: the
// installation is the only writer of the cluster-scoped read grant, and an
// empty class list removes the extension rule while the static rules stay.
func TestSetExtensionReadGroups__replacesTheInstallationGrant(t *testing.T) {
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), clusterRoleObject("old.example.test", true))
	if err := SetExtensionReadGroups(context.Background(), client, "kos-system", []string{"new.example.test"}); err != nil {
		t.Fatalf("write the read grant: %v", err)
	}
	if groups := extensionRuleGroups(t, client); len(groups) != 1 || groups[0] != "new.example.test" {
		t.Fatalf("extension rule = %v, want the new group only", groups)
	}

	if err := SetExtensionReadGroups(context.Background(), client, "kos-system", nil); err != nil {
		t.Fatalf("remove the read grant: %v", err)
	}
	if groups := extensionRuleGroups(t, client); containsString(groups, "new.example.test") || containsString(groups, "old.example.test") {
		t.Fatalf("extension rule = %v, want every extension group gone", groups)
	}

	// A role the installation does not own is left alone.
	unowned := fake.NewSimpleDynamicClient(runtime.NewScheme(), clusterRoleObject("old.example.test", false))
	if err := SetExtensionReadGroups(context.Background(), unowned, "kos-system", []string{"new.example.test"}); err != nil {
		t.Fatalf("write over an unowned role: %v", err)
	}
	if groups := extensionRuleGroups(t, unowned); len(groups) != 1 || groups[0] != "old.example.test" {
		t.Fatalf("unowned role = %v, want it untouched", groups)
	}
}

// TestRefreshExtensionReads__keepsExistingGroupsAndAddsTheDeclaredOnes pins the
// runtime refresh: installing one extension adds its group without dropping the
// groups the role already granted.
func TestRefreshExtensionReads__keepsExistingGroupsAndAddsTheDeclaredOnes(t *testing.T) {
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), clusterRoleObject("old.example.test", true))
	if err := RefreshExtensionReads(context.Background(), client, []schema.GroupKind{{Group: "new.example.test", Kind: "Widget"}}); err != nil {
		t.Fatalf("refresh the read grant: %v", err)
	}
	groups := extensionRuleGroups(t, client)
	if len(groups) != 2 || !containsString(groups, "old.example.test") || !containsString(groups, "new.example.test") {
		t.Fatalf("extension rule = %v, want both the old and the new group", groups)
	}
}
