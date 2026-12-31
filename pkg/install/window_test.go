package install

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"
)

func TestRenderProvisionsWindowConfig(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	origins := documentByName(t, documents, "ConfigMap", AppOriginsConfigMap)
	if origins.GetNamespace() != DefaultNamespace {
		t.Fatalf("origin registry namespace = %q, want %q", origins.GetNamespace(), DefaultNamespace)
	}
	if origins.GetLabels()[markers.ManagedBy] != write.ManagedByValue {
		t.Fatalf("origin registry labels = %v, want the installation marker", origins.GetLabels())
	}
	data, found, err := unstructured.NestedStringMap(origins.Object, "data")
	if err != nil || !found || data[AppOriginsClaimsKey] != "{}" {
		t.Fatalf("origin registry data = %v (found=%t, err=%v), want %s={}", data, found, err, AppOriginsClaimsKey)
	}
	routing := documentByName(t, documents, "ConfigMap", WindowRoutingConfigMap)
	if routing.GetNamespace() != DefaultNamespace {
		t.Fatalf("routing ConfigMap namespace = %q, want %q", routing.GetNamespace(), DefaultNamespace)
	}
	if routing.GetLabels()[markers.ManagedBy] != write.ManagedByValue {
		t.Fatalf("routing ConfigMap labels = %v, want the installation marker", routing.GetLabels())
	}
	if routingData, _, err := unstructured.NestedStringMap(routing.Object, "data"); err != nil || len(routingData) != 0 {
		t.Fatalf("routing ConfigMap data = %v (err=%v), want no keys", routingData, err)
	}
}

func TestControlPlaneDeploymentCarriesConsoleOrigin(t *testing.T) {
	const origin = "https://console.example:8443"
	plans := map[string]Plan{
		"existing-cluster": {Mode: ModeExisting, Owner: "owner", ConsoleOrigin: origin},
		"bootstrap":        {Mode: ModeBootstrap, Owner: "owner", Nodes: 1, ConsoleOrigin: origin},
		"external-control-plane": {
			Mode: ModeExternal, Owner: "owner", ConsoleOrigin: origin,
			Managed: ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")},
		},
	}
	for name, plan := range plans {
		deployment := deploymentDocument(t, renderedControlPlane(t, plan))
		container := controlPlaneContainer(t, deployment)
		if got, found := containerEnvValue(container, ConsoleOriginEnv); !found || got != origin {
			t.Fatalf("%s: %s = %q (found=%t), want %q", name, ConsoleOriginEnv, got, found, origin)
		}
		if plan.Mode == ModeExternal {
			if got, found := containerEnvValue(container, "KUBECONFIG"); !found || got == "" {
				t.Fatalf("%s: KUBECONFIG = %q (found=%t), want the managed credential path", name, got, found)
			}
		}
	}

	unset := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner"}))
	if _, found := containerEnvValue(controlPlaneContainer(t, unset), ConsoleOriginEnv); found {
		t.Fatalf("an installation with no deployment value rendered %s", ConsoleOriginEnv)
	}
}

func TestNamespaceRoleNamesWindowConfig(t *testing.T) {
	plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"team"}}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	role := namespaceRoleOf(t, documents, DefaultNamespace)
	var routingRule map[string]any
	for _, raw := range nestedSlice(t, role, "rules") {
		entry, _ := raw.(map[string]any)
		names := stringsOf(entry["resourceNames"])
		if len(names) != 1 {
			continue
		}
		switch names[0] {
		case AppOriginsConfigMap:
			t.Fatalf("control-plane role gained access to origin config: %v", entry)
		case WindowRoutingConfigMap:
			routingRule = entry
		}
	}
	if routingRule == nil || len(stringsOf(routingRule["verbs"])) != 1 || stringsOf(routingRule["verbs"])[0] != "get" {
		t.Fatalf("routing rule = %v, want exactly get", routingRule)
	}
	originRole := documentByName(t, documents, "Role", OriginRoleName)
	if originRole.GetNamespace() != DefaultNamespace {
		t.Fatalf("origin role lives in %s, want %s", originRole.GetNamespace(), DefaultNamespace)
	}
	rules := nestedSlice(t, originRole, "rules")
	if len(rules) != 1 {
		t.Fatalf("origin role has %d rules, want the single named origin rule", len(rules))
	}
	originRule := rules[0].(map[string]any)
	if names := stringsOf(originRule["resourceNames"]); len(names) != 1 || names[0] != AppOriginsConfigMap {
		t.Fatalf("origin rule names %v, want %s only", names, AppOriginsConfigMap)
	}
	if verbs := stringsOf(originRule["verbs"]); len(verbs) != 3 || !containsAll(verbs, "get", "update", "patch") {
		t.Fatalf("origin rule verbs = %v, want exactly get, update and patch", verbs)
	}
	documentByName(t, documents, "ServiceAccount", OriginServiceAccount)
	documentByName(t, documents, "RoleBinding", OriginRoleName)
	installerRole := documentByName(t, documents, "Role", InstallerServiceAccount)
	for _, raw := range nestedSlice(t, installerRole, "rules") {
		entry, _ := raw.(map[string]any)
		for _, name := range stringsOf(entry["resourceNames"]) {
			if name == AppOriginsConfigMap || name == WindowRoutingConfigMap {
				t.Fatalf("resident installer role gained access to window config %q", name)
			}
		}
	}
}

func TestCarryConsoleOriginPreservesServedValue(t *testing.T) {
	served := object("apps/v1", "Deployment", ControlPlaneName, DefaultNamespace, map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{
			"name": ControlPlaneName,
			"env":  []any{map[string]any{"name": ConsoleOriginEnv, "value": "https://console.example"}},
		}}}}},
	})
	updated := object("apps/v1", "Deployment", ControlPlaneName, DefaultNamespace, map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{
			"name": ControlPlaneName,
		}}}}},
	})
	carryConsoleOrigin(served, updated)
	if got, found := containerEnvValue(controlPlaneContainer(t, updated), ConsoleOriginEnv); !found || got != "https://console.example" {
		t.Fatalf("carried %s = %q (found=%t), want the served value", ConsoleOriginEnv, got, found)
	}

	changed := object("apps/v1", "Deployment", ControlPlaneName, DefaultNamespace, map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{
			"name": ControlPlaneName,
			"env":  []any{map[string]any{"name": ConsoleOriginEnv, "value": "https://new.example"}},
		}}}}},
	})
	carryConsoleOrigin(served, changed)
	if got, _ := containerEnvValue(controlPlaneContainer(t, changed), ConsoleOriginEnv); got != "https://new.example" {
		t.Fatalf("explicit %s = %q, want the plan value", ConsoleOriginEnv, got)
	}
}

func TestUpgradeKeepsExistingWindowConfigMaps(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "ConfigMapList"},
		&unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": AppOriginsConfigMap, "namespace": DefaultNamespace}, "data": map[string]any{AppOriginsClaimsKey: `{"https://site.test":{}}`}}},
		&unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": WindowRoutingConfigMap, "namespace": DefaultNamespace}, "data": map[string]any{"assetUpstream": "https://assets.test"}}},
	)
	selected := make([]Document, 0, 2)
	for _, document := range documents {
		if isWindowConfigMap(document) {
			selected = append(selected, document)
		}
	}
	result := &UpgradeResult{}
	if err := applyDocuments(context.Background(), "managed", client, selected, result); err != nil {
		t.Fatalf("apply window config maps: %v", err)
	}
	if len(result.Objects) != 0 {
		t.Fatalf("upgrade wrote %v, want the window config maps skipped", result.Objects)
	}
	origins, err := client.Resource(gvr).Namespace(DefaultNamespace).Get(context.Background(), AppOriginsConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the origin registry: %v", err)
	}
	if data, _, _ := unstructured.NestedStringMap(origins.Object, "data"); data[AppOriginsClaimsKey] != `{"https://site.test":{}}` {
		t.Fatalf("origin registry was overwritten: %v", data)
	}
}

func TestExternalFormKeepsWindowConfigInManagedCluster(t *testing.T) {
	plan := Plan{
		Mode: ModeExternal, Owner: "owner",
		Managed: ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")},
	}
	managed, err := Render(plan)
	if err != nil {
		t.Fatalf("render managed cluster: %v", err)
	}
	for _, document := range managed {
		if document.GVR.Resource == "configmaps" {
			switch document.Object.GetName() {
			case AppOriginsConfigMap, WindowRoutingConfigMap, AssetReadbackConfigMap:
				t.Fatalf("external form rendered window ConfigMap %s in the managed cluster", document.Object.GetName())
			}
		}
	}
	controlPlane, err := RenderControlPlane(plan)
	if err != nil {
		t.Fatalf("render control-plane cluster: %v", err)
	}
	for _, document := range controlPlane {
		if document.GVR.Resource == "configmaps" {
			t.Fatalf("control-plane cluster rendered ConfigMap %s", document.Object.GetName())
		}
	}
}

func TestUninstallDeletesWindowConfig(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "ConfigMapList"},
		&unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": AppOriginsConfigMap, "namespace": "kos-system"}}},
		&unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": WindowRoutingConfigMap, "namespace": "kos-system"}}},
	)
	uninstaller := &Uninstaller{config: UninstallConfig{Namespace: "kos-system", Dynamic: client}}
	if err := uninstaller.deleteWindowConfig(context.Background()); err != nil {
		t.Fatalf("delete window config: %v", err)
	}
	list, err := client.Resource(gvr).Namespace("kos-system").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(list.Items) != 0 {
		t.Fatalf("window config maps after uninstall = %d (%v), want none", len(list.Items), err)
	}
}

func TestUpgradeProvisionsWindowConfigOnce(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "ConfigMapList"})
	selected := make([]Document, 0, 2)
	for _, document := range documents {
		if isWindowConfigMap(document) {
			selected = append(selected, document)
		}
	}
	result := &UpgradeResult{}
	if err := applyWindowUpgradeDocuments(context.Background(), client, selected, result); err == nil {
		t.Fatal("upgrade without a routing document succeeded")
	}
	if _, err := client.Resource(gvr).Namespace(DefaultNamespace).Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": WindowRoutingConfigMap, "namespace": DefaultNamespace}, "data": map[string]any{},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed routing document: %v", err)
	}
	if err := applyWindowUpgradeDocuments(context.Background(), client, selected, result); err != nil {
		t.Fatalf("provision origin registry: %v", err)
	}
	if len(result.Objects) != 1 || result.Objects[0] != "managed/configmaps/"+AppOriginsConfigMap {
		t.Fatalf("upgrade wrote %v, want the origin registry only", result.Objects)
	}
	origins, err := client.Resource(gvr).Namespace(DefaultNamespace).Get(context.Background(), AppOriginsConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the origin registry: %v", err)
	}
	if data, _, _ := unstructured.NestedStringMap(origins.Object, "data"); data[AppOriginsClaimsKey] != "{}" {
		t.Fatalf("origin registry data = %v, want an empty object", data)
	}
	if _, err := client.Resource(gvr).Namespace(DefaultNamespace).Get(context.Background(), WindowRoutingConfigMap, metav1.GetOptions{}); err != nil {
		t.Fatalf("read the routing document: %v", err)
	}
}

func containerEnvValue(container map[string]any, name string) (string, bool) {
	env, _ := container["env"].([]any)
	for _, raw := range env {
		entry, ok := raw.(map[string]any)
		if !ok || entry["name"] != name {
			continue
		}
		value, _ := entry["value"].(string)
		return value, true
	}
	return "", false
}
