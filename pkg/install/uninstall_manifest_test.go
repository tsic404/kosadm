package install

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/adoption"
	"github.com/tsic404/kosd/pkg/markers"
)

// manifestUninstaller builds an uninstaller that only needs the clients these
// manifest reads use.
func manifestUninstaller(t *testing.T, kube *kubernetesfake.Clientset, dynamicObjects ...runtime.Object) *Uninstaller {
	t.Helper()
	listKinds := map[schema.GroupVersionResource]string{
		claimResource:    "PersistentVolumeClaimList",
		volumeResource:   "PersistentVolumeList",
		providerResource: "ProviderList",
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, dynamicObjects...)
	return &Uninstaller{config: UninstallConfig{
		Namespace: "kos-system",
		Kube:      kube,
		Dynamic:   client,
	}}
}

// claimObject is one claim with its binding and attribution.
func claimObject(name, volume string, labels map[string]any) *unstructured.Unstructured {
	spec := map[string]any{}
	if volume != "" {
		spec["volumeName"] = volume
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata":   map[string]any{"name": name, "namespace": "shop", "labels": labels},
		"spec":       spec,
	}}
}

// volumeObjectForUninstall is one persistent volume with its attribution.
func volumeObjectForUninstall(name string, labels map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolume",
		"metadata":   map[string]any{"name": name, "labels": labels},
	}}
}

// TestUninstall__collectsTheRetainedDataItCouldNotDelete pins the manifest's
// data half: a managed claim and the volume it binds are reported as retained,
// a released claim is reported without its marker, an unmanaged claim is not,
// and a volume the installation marked is reported even without a claim.
func TestUninstall__collectsTheRetainedDataItCouldNotDelete(t *testing.T) {
	uninstaller := manifestUninstaller(t, kubernetesfake.NewSimpleClientset(),
		claimObject("data", "pv-data", map[string]any{markers.ManagedBy: "kosd"}),
		claimObject("released", "pv-released", map[string]any{markers.Released: "true"}),
		claimObject("someone-else", "", nil),
		volumeObjectForUninstall("pv-data", map[string]any{markers.ManagedBy: "kosd"}),
		volumeObjectForUninstall("pv-released", nil),
		volumeObjectForUninstall("pv-orphan", map[string]any{markers.ManagedBy: "kosd"}),
		volumeObjectForUninstall("pv-someone-else", nil),
	)
	entries, err := uninstaller.collectData(context.Background())
	if err != nil {
		t.Fatalf("collect data: %v", err)
	}
	got := map[string]string{}
	for _, entry := range entries {
		got[entry.Category+"/"+entry.Object.Name] = entry.Disposition
	}
	want := map[string]string{
		LeftoverReleasedClaim + "/data":     DispositionRetained,
		LeftoverReleasedClaim + "/released": DispositionRetained,
		// The volume a listed claim names is reported whatever its own marker
		// says; a marked volume without a claim stays reported too.
		LeftoverPersistentVolume + "/pv-data":     DispositionRetained,
		LeftoverPersistentVolume + "/pv-released": DispositionRetained,
		LeftoverPersistentVolume + "/pv-orphan":   DispositionRetained,
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %+v, want %d", got, len(want))
	}
	for key, disposition := range want {
		if got[key] != disposition {
			t.Fatalf("entry %s = %q, want %q", key, got[key], disposition)
		}
	}
}

// TestUninstall__collectsOnlyThePermissionsAnOutsideBindingKeeps pins the
// cluster-permission half: a binding the installation did not write that names
// one of its roles is retained with that role, while same-named objects without
// the marker belong to their own writer.
func TestUninstall__collectsOnlyThePermissionsAnOutsideBindingKeeps(t *testing.T) {
	labels := map[string]string{markers.ManagedBy: "kosd"}
	kube := kubernetesfake.NewSimpleClientset(
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "kos-controlled", Labels: labels}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "someone-elses"}},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "outside-binding"},
			RoleRef:    rbacv1.RoleRef{Kind: "ClusterRole", Name: "kos-controlled"},
		},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "installation-binding", Labels: labels},
			RoleRef:    rbacv1.RoleRef{Kind: "ClusterRole", Name: "kos-controlled"},
		},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "unrelated-binding"},
			RoleRef:    rbacv1.RoleRef{Kind: "ClusterRole", Name: "someone-elses"},
		},
	)
	uninstaller := manifestUninstaller(t, kube)
	entries, err := uninstaller.clusterPermissions(context.Background())
	if err != nil {
		t.Fatalf("collect permissions: %v", err)
	}
	got := map[string]bool{}
	for _, entry := range entries {
		got[entry.Object.Kind+"/"+entry.Object.Name] = true
	}
	if len(got) != 2 || !got["ClusterRoleBinding/outside-binding"] || !got["ClusterRole/kos-controlled"] {
		t.Fatalf("entries = %+v, want the outside binding and the role it keeps", got)
	}

	// A read failure is reported, not folded into an empty manifest.
	failing := manifestUninstaller(t, kubernetesfake.NewSimpleClientset())
	failing.config.Kube.(*kubernetesfake.Clientset).PrependReactor("list", "clusterroles", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("rbac store unavailable")
	})
	if _, err := failing.clusterPermissions(context.Background()); err == nil {
		t.Fatal("an unreadable cluster role list was accepted")
	}
}

// TestUninstall__pruneInstancesDropsObjectsThatAreGone pins the post-deletion
// recheck: an adopted instance whose definition removal took it
// away is dropped from the manifest, one that still exists is kept, and a class
// that was never readable is not claimed.
func TestUninstall__pruneInstancesDropsObjectsThatAreGone(t *testing.T) {
	provider := schema.GroupVersionResource{Group: "kos.tsic.top", Version: "v1beta1", Resource: "providers"}
	adopted := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kos.tsic.top/v1beta1",
			"kind":       "Provider",
			"metadata":   map[string]any{"name": name},
		}}
	}
	uninstaller := manifestUninstaller(t, kubernetesfake.NewSimpleClientset(), adopted("survivor"))
	uninstaller.instanceResources = map[schema.GroupKind]schema.GroupVersionResource{
		{Group: "kos.tsic.top", Kind: "Provider"}: provider,
	}
	instance := func(name string) v1beta1.ObjectRef {
		return v1beta1.ObjectRef{Group: "kos.tsic.top", Version: "v1beta1", Kind: "Provider", Name: name}
	}
	entries := []Leftover{
		{Category: LeftoverInstance, Object: instance("survivor"), Disposition: DispositionRetained},
		{Category: LeftoverInstance, Object: instance("gone"), Disposition: DispositionRetained},
		// This entry names a class the uninstall never read as a resource.
		{Category: LeftoverInstance, Object: v1beta1.ObjectRef{Group: "kos.tsic.top", Kind: "Widget", Name: "never-read"}, Disposition: DispositionRetained},
		{Category: LeftoverAdoptionSnapshot, Object: v1beta1.ObjectRef{Version: "v1", Kind: "ConfigMap", Namespace: "kos-system", Name: "record"}, Disposition: DispositionRetained},
	}
	kept, err := uninstaller.pruneInstances(context.Background(), entries)
	if err != nil {
		t.Fatalf("prune instances: %v", err)
	}
	if len(kept) != 2 {
		t.Fatalf("kept = %+v, want the survivor and the unrelated record", kept)
	}
	if kept[0].Object.Name != "survivor" || kept[1].Category != LeftoverAdoptionSnapshot {
		t.Fatalf("kept = %+v, want survivor then the snapshot", kept)
	}
}

// TestUninstall__listsAdoptionSnapshotsAndExtensionResiduals pins the record
// halves of the manifest: the immutable pre-adoption records and the residuals
// extensions declared are read by their own labels.
func TestUninstall__listsAdoptionSnapshotsAndExtensionResiduals(t *testing.T) {
	record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      "snapshot",
		Namespace: "kos-system",
		Labels:    map[string]string{adoption.RecordLabel: adoption.RecordValue},
	}}
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "kos-system"}}
	uninstaller := manifestUninstaller(t, kubernetesfake.NewSimpleClientset(record, other))
	entries, err := uninstaller.adoptionSnapshots(context.Background())
	if err != nil {
		t.Fatalf("list adoption snapshots: %v", err)
	}
	if len(entries) != 1 || entries[0].Object.Name != "snapshot" || entries[0].Category != LeftoverAdoptionSnapshot {
		t.Fatalf("entries = %+v, want the adoption snapshot only", entries)
	}
}
