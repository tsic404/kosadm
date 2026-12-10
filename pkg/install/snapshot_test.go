package install

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// snapshotGVR is the class the snapshot case reads.
var snapshotGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// TestSnapshotter__keysTheObjectsItReads pins C-15's observation point: every
// listable served object lands in the snapshot under its group, kind, namespace
// and name, with its attribution and flattened fields.
func TestSnapshotter__keysTheObjectsItReads(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{snapshotGVR: "ConfigMapList"},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name": "notes", "namespace": "shop",
				"labels": map[string]any{"kos.tsic.top/managed-by": "kosd"},
			},
			"data": map[string]any{"key": "value"},
		}},
	)
	discovery := preferredDiscovery{resources: []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{
			{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"list"}},
			// A subresource is not an object collection.
			{Name: "configmaps/status", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"list"}},
		},
	}}}
	moment := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	snapshotter := &Snapshotter{Dynamic: client, Discovery: discovery, Now: func() time.Time { return moment }}
	snapshot, err := snapshotter.Take(context.Background())
	if err != nil {
		t.Fatalf("take the snapshot: %v", err)
	}
	if !snapshot.At.Equal(moment.UTC()) {
		t.Fatalf("snapshot at %s, want %s", snapshot.At, moment)
	}
	state, found := snapshot.Lookup(ObjectKey{Kind: "ConfigMap", Namespace: "shop", Name: "notes"})
	if !found {
		t.Fatalf("snapshot = %+v, want the ConfigMap keyed", snapshot.Objects)
	}
	if state.Labels["kos.tsic.top/managed-by"] != "kosd" || state.Fields["data.key"] != "value" {
		t.Fatalf("state = %+v, want the labels and flattened fields", state)
	}
}

// TestSnapshotter__failsOnAnUnreadableResource pins the partial-picture rule: a
// list the server refuses fails the snapshot instead of dropping the class.
func TestSnapshotter__failsOnAnUnreadableResource(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{snapshotGVR: "ConfigMapList"},
	)
	client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("store unavailable")
	})
	discovery := preferredDiscovery{resources: []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"list"}}},
	}}}
	snapshotter := &Snapshotter{Dynamic: client, Discovery: discovery}
	if _, err := snapshotter.Take(context.Background()); err == nil {
		t.Fatal("an unreadable resource produced a snapshot")
	}

	if _, err := (&Snapshotter{}).Take(context.Background()); err == nil {
		t.Fatal("a snapshot without clients was accepted")
	}
}
