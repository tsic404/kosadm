package install

import (
	"context"
	"errors"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/markers"
)

// servedDefinition is one established definition of an extension group.
func servedDefinition(name, group string) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true},
			},
		},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{
				Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue,
			}},
		},
	}
}

// TestGrantExtensionReads__writesTheServedHandoffGroups pins KOSD-C-04/C-79:
// the installation reads the kernel's handoff, keeps only groups the cluster
// serves, and writes them into the control-plane role.
func TestGrantExtensionReads__writesTheServedHandoffGroups(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "configmaps"}:                                       "ConfigMapList",
			{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}: "ClusterRoleList",
		},
		configMapObject(`["widgets.example.test","unserved.example.test"]`),
		clusterRoleObject("stale.example.test", true),
	)
	extensions := apiextensionsfake.NewSimpleClientset(
		servedDefinition("widgets.widgets.example.test", "widgets.example.test"),
	)
	if err := GrantExtensionReads(context.Background(), client, extensions, nil, "kos-system", 0); err != nil {
		t.Fatalf("grant extension reads: %v", err)
	}
	role, err := client.Resource(schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}).
		Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the role: %v", err)
	}
	rules, _, err := unstructured.NestedSlice(role.Object, "rules")
	if err != nil {
		t.Fatalf("read the rules: %v", err)
	}
	extension, _ := rules[len(rules)-1].(map[string]any)
	groups, _ := extension["apiGroups"].([]any)
	if len(groups) != 1 || groups[0] != "widgets.example.test" {
		t.Fatalf("extension rule = %v, want only the served group", extension)
	}
}

// TestWaitPublishedExtensionGroups__refusesToFinishWithoutAHandoff pins the
// wait: an installation with no handoff and no installed component times out
// instead of writing an empty grant.
func TestWaitPublishedExtensionGroups__refusesToFinishWithoutAHandoff(t *testing.T) {
	component := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1beta1",
		"kind":       "SystemComponent",
		"metadata": map[string]any{
			"name":   "demo-widgets",
			"labels": map[string]any{markers.ManagedBy: "kosd"},
		},
		"spec": map[string]any{"package": map[string]any{"reference": "test://demo"}},
	}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "configmaps"}:                              "ConfigMapList",
			{Group: api.Group, Version: "v1beta1", Resource: "systemcomponents"}: "SystemComponentList",
		},
		component,
	)
	if _, err := waitPublishedExtensionGroups(context.Background(), client, nil, nil, "kos-system", 20*time.Millisecond); err == nil {
		t.Fatal("an installation without a handoff finished the grant")
	}
}

// TestExistingExtensionGroups__reportsAnUnreadableRole pins the read error: a
// role the cluster refuses is reported instead of being treated as no grants.
func TestExistingExtensionGroups__reportsAnUnreadableRole(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}: "ClusterRoleList",
		},
	)
	client.PrependReactor("get", "clusterroles", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("rbac store unavailable")
	})
	if _, err := ExistingExtensionGroups(context.Background(), client); err == nil {
		t.Fatal("an unreadable control-plane role was accepted")
	}
	if err := RefreshExtensionReads(context.Background(), client, []schema.GroupKind{{Group: "widgets.example.test", Kind: "Widget"}}); err == nil {
		t.Fatal("a refresh over an unreadable role was accepted")
	}
}
