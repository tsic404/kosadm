package install

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// snapshotDiscovery serves the preferred resources one snapshot reads. Only
// ServerPreferredResources is exercised, so the rest of the interface stays
// unset.
type snapshotDiscovery struct {
	discovery.DiscoveryInterface
	lists []*metav1.APIResourceList
}

// ServerPreferredResources returns the resources the test declares.
func (d snapshotDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	return d.lists, nil
}

// TestSnapshotter__takesEveryListableResourceAndFlattensIt pins C-15's
// observation point: the snapshotter lists each discovered listable resource,
// keys every object by group, kind, namespace and name, and keeps its labels
// and flattened fields.
func TestSnapshotter__takesEveryListableResourceAndFlattensIt(t *testing.T) {
	configMaps := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	deployments := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	configMap := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "leak",
			"namespace": "kube-system",
			"uid":       "configmap-uid",
			"labels":    map[string]any{"team": "platform"},
		},
		"data": map[string]any{"value": "probe"},
	}}
	deployment := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name":      "shop",
			"namespace": "default",
			"uid":       "deployment-uid",
		},
		"spec": map[string]any{"replicas": int64(2)},
	}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			configMaps:  "ConfigMapList",
			deployments: "DeploymentList",
		},
		configMap,
		deployment,
	)
	at := time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)
	snapshotter := &Snapshotter{
		Dynamic: client,
		Discovery: snapshotDiscovery{lists: []*metav1.APIResourceList{
			{
				GroupVersion: "v1",
				APIResources: []metav1.APIResource{{
					Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"get", "list"},
				}},
			},
			{
				GroupVersion: "apps/v1",
				APIResources: []metav1.APIResource{{
					Name: "deployments", Kind: "Deployment", Namespaced: true, Verbs: []string{"list"},
				}},
			},
		}},
		Now: func() time.Time { return at },
	}
	snapshot, err := snapshotter.Take(context.Background())
	if err != nil {
		t.Fatalf("take snapshot: %v", err)
	}
	if !snapshot.At.Equal(at) {
		t.Fatalf("snapshot time = %s, want %s", snapshot.At, at)
	}
	if len(snapshot.Objects) != 2 {
		t.Fatalf("snapshot holds %d objects, want the one object of each listable resource", len(snapshot.Objects))
	}

	configMapState, found := snapshot.Lookup(ObjectKey{Kind: "ConfigMap", Namespace: "kube-system", Name: "leak"})
	if !found {
		t.Fatal("snapshot does not hold the kube-system ConfigMap")
	}
	if configMapState.UID != types.UID("configmap-uid") {
		t.Fatalf("ConfigMap UID = %q, want configmap-uid", configMapState.UID)
	}
	if configMapState.Labels["team"] != "platform" {
		t.Fatalf("ConfigMap labels = %v, want team=platform", configMapState.Labels)
	}
	if configMapState.Fields["data.value"] != "probe" {
		t.Fatalf("ConfigMap fields = %v, want data.value=probe", configMapState.Fields)
	}
	if configMapState.Fields["metadata.namespace"] != "kube-system" {
		t.Fatalf("ConfigMap fields = %v, want the flattened namespace", configMapState.Fields)
	}

	deploymentState, found := snapshot.Lookup(ObjectKey{Group: "apps", Kind: "Deployment", Namespace: "default", Name: "shop"})
	if !found {
		t.Fatal("snapshot does not hold the default Deployment")
	}
	if deploymentState.UID != types.UID("deployment-uid") {
		t.Fatalf("Deployment UID = %q, want deployment-uid", deploymentState.UID)
	}
	if deploymentState.Fields["spec.replicas"] != "2" {
		t.Fatalf("Deployment fields = %v, want spec.replicas=2", deploymentState.Fields)
	}
	if deploymentState.Fields["spec"] != "object" {
		t.Fatalf("Deployment fields = %v, want the spec container recorded", deploymentState.Fields)
	}
}

// TestSnapshot__changedFieldsNameOnlyWhatMoved pins C-15's field diff: between
// two snapshots the changed paths are the ones the write moved, and the
// server-owned bookkeeping fields are not part of the comparison.
func TestSnapshot__changedFieldsNameOnlyWhatMoved(t *testing.T) {
	before := flatten(map[string]any{
		"metadata": map[string]any{
			"name":            "leak",
			"namespace":       "kube-system",
			"resourceVersion": "1",
			"labels":          map[string]any{"team": "platform"},
		},
		"data": map[string]any{"value": "old", "keep": "same"},
	})
	after := flatten(map[string]any{
		"metadata": map[string]any{
			"name":            "leak",
			"namespace":       "kube-system",
			"resourceVersion": "2",
			"labels":          map[string]any{"team": "platform"},
		},
		"data": map[string]any{"value": "new", "keep": "same"},
	})
	changed := changedFields(before, after)
	if len(changed) != 1 || changed[0] != "data.value" {
		t.Fatalf("changed fields = %v, want only data.value", changed)
	}
}
