package install

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/windowrouting"
)

// createWindowConfigIfMissing provisions the window documents for an install
// created before this release. It never updates an object that already exists:
// the registry and routing keys belong to the deploy identity and the resident
// writers (KOSD-C-115, KOSD-C-130).
func createWindowConfigIfMissing(ctx context.Context, client dynamic.Interface, document Document) (bool, error) {
	var writable dynamic.ResourceInterface = client.Resource(document.GVR)
	if namespace := document.Object.GetNamespace(); namespace != "" {
		writable = client.Resource(document.GVR).Namespace(namespace)
	}
	_, err := writable.Get(ctx, document.Object.GetName(), metav1.GetOptions{})
	switch {
	case err == nil:
		return false, nil
	case !apierrors.IsNotFound(err):
		return false, fmt.Errorf("read %s %s: %w", document.GVR.Resource, document.Object.GetName(), err)
	}
	if _, err := writable.Create(ctx, document.Object, metav1.CreateOptions{FieldManager: InstallerServiceAccount}); err != nil {
		return false, fmt.Errorf("create %s %s: %w", document.GVR.Resource, document.Object.GetName(), err)
	}
	return true, nil
}

// The window origin registry and the deploy-owned routing document are fixed
// names in the control-plane namespace (KOSD-C-115, KOSD-C-130). The registry
// is provisioned by installation; the deploy identity writes the routing keys
// after installation.
const (
	// AppOriginsConfigMap is the authoritative origin claim registry.
	AppOriginsConfigMap = windowrouting.OriginsConfigMapName
	// AppOriginsClaimsKey is the registry's JSON claims key.
	AppOriginsClaimsKey = windowrouting.ClaimsKey
	// WindowRoutingConfigMap is the deploy-managed routing document.
	WindowRoutingConfigMap = windowrouting.RoutingConfigMapName
	// ConsoleOriginEnv is the runtime deployment key the control plane reads
	// (KOSD-C-137).
	ConsoleOriginEnv = extension.ConsoleOriginEnv
)

var windowConfigMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// windowConfigMapDocuments renders the two window configuration objects. The
// origin registry starts empty; the routing ConfigMap exists without keys so
// the deploy identity can write the deployment-specific values.
func windowConfigMapDocuments(plan Plan, labels map[string]any) []Document {
	return []Document{
		{
			GVR: windowConfigMapGVR,
			Object: object("v1", "ConfigMap", AppOriginsConfigMap, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
				"data":     map[string]any{AppOriginsClaimsKey: "{}"},
			}),
		},
		{
			GVR: windowConfigMapGVR,
			Object: object("v1", "ConfigMap", WindowRoutingConfigMap, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
				"data":     map[string]any{},
			}),
		},
	}
}

// windowConfigMapNames lists the deployment-owned ConfigMaps that an upgrade
// never replaces. The origin registry must survive upgrade and restart and is
// never silently recreated empty; the routing document belongs to the deploy
// identity and keeps the keys it wrote (KOSD-C-115, KOSD-C-130).
func windowConfigMapNames() map[string]bool {
	return map[string]bool{
		AppOriginsConfigMap:    true,
		WindowRoutingConfigMap: true,
	}
}

// isWindowConfigMap reports whether one rendered ConfigMap is deployment-owned.
func isWindowConfigMap(document Document) bool {
	return document.GVR.Resource == "configmaps" && windowConfigMapNames()[document.Object.GetName()]
}

// carryConsoleOrigin preserves an operator-written KOSD_CONSOLE_ORIGIN on a
// served control-plane Deployment when the upgrade plan carries no new value.
func carryConsoleOrigin(served, updated *unstructured.Unstructured) {
	if updated.GetKind() != "Deployment" {
		return
	}
	servedValue, found := deploymentEnvValue(served, ConsoleOriginEnv)
	if !found {
		return
	}
	if _, has := deploymentEnvValue(updated, ConsoleOriginEnv); has {
		return
	}
	containers, found, err := unstructured.NestedSlice(updated.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		return
	}
	for _, raw := range containers {
		container, ok := raw.(map[string]any)
		if !ok || container["name"] != ControlPlaneName {
			continue
		}
		env, _ := container["env"].([]any)
		env = append(env, map[string]any{"name": ConsoleOriginEnv, "value": servedValue})
		container["env"] = env
	}
	_ = unstructured.SetNestedSlice(updated.Object, containers, "spec", "template", "spec", "containers")
}

// deploymentEnvValue reads one literal environment value from the
// control-plane container of a Deployment.
func deploymentEnvValue(deployment *unstructured.Unstructured, name string) (string, bool) {
	containers, found, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		return "", false
	}
	for _, raw := range containers {
		container, ok := raw.(map[string]any)
		if !ok || container["name"] != ControlPlaneName {
			continue
		}
		env, _ := container["env"].([]any)
		for _, rawEntry := range env {
			entry, ok := rawEntry.(map[string]any)
			if !ok || entry["name"] != name {
				continue
			}
			value, _ := entry["value"].(string)
			return value, true
		}
	}
	return "", false
}
