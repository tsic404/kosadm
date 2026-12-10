package install

import (
	"context"
	"errors"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/markers"
)

// installFlowGVRs are the classes a full uninstall reads.
var installFlowGVRs = map[schema.GroupVersionResource]string{
	{Group: api.Group, Version: "v1beta1", Resource: "applications"}:     "ApplicationList",
	{Group: api.Group, Version: "v1beta1", Resource: "systemcomponents"}: "SystemComponentList",
	claimResource:  "PersistentVolumeClaimList",
	volumeResource: "PersistentVolumeList",
	{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
	{Group: "apps", Version: "v1", Resource: "daemonsets"}:  "DaemonSetList",
	{Version: "v1", Resource: "services"}:                   "ServiceList",
	{Version: "v1", Resource: "secrets"}:                    "SecretList",
	{Version: "v1", Resource: "serviceaccounts"}:            "ServiceAccountList",
}

// flowDiscovery names the kernel class the uninstall scans.
func flowDiscovery() preferredDiscovery {
	return preferredDiscovery{resources: []*metav1.APIResourceList{{
		GroupVersion: api.Group + "/v1beta1",
		APIResources: []metav1.APIResource{{Name: "applications", Kind: "Application", Namespaced: true}},
	}}}
}

// adoptedApplication is one object KOS took over and still holds.
func adoptedApplication(name string, finalizers ...string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1beta1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name": name, "namespace": "shop",
			"labels": map[string]any{
				markers.AdoptedBy:      "kosd",
				markers.AdoptionReason: "operator",
			},
		},
	}}
	if len(finalizers) > 0 {
		raw := make([]any, 0, len(finalizers))
		for _, finalizer := range finalizers {
			raw = append(raw, finalizer)
		}
		object.Object["metadata"].(map[string]any)["finalizers"] = raw
	}
	return object
}

// TestUninstaller__deletesOnlyThePermissionsItOwns pins C-54's removal rule:
// marked bindings, namespaced permissions and cluster roles go, a cluster role
// an outside binding still names stays, and an unmarked object of the same name
// belongs to its own writer.
func TestUninstaller__deletesOnlyThePermissionsItOwns(t *testing.T) {
	labels := map[string]string{markers.ManagedBy: "kosd"}
	kube := kubernetesfake.NewSimpleClientset(
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "kos-retained", Labels: labels}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "kos-removed", Labels: labels}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "someone-elses"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "outside"}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "kos-retained"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "kos-binding", Labels: labels}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "kos-removed"}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "kos-role", Namespace: "shop", Labels: labels}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "others-role", Namespace: "shop"}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "kos-rolebinding", Namespace: "shop", Labels: labels}},
	)
	uninstaller := &Uninstaller{config: UninstallConfig{Namespace: "kos-system", Kube: kube}}
	if err := uninstaller.deletePermissions(context.Background()); err != nil {
		t.Fatalf("delete permissions: %v", err)
	}
	if _, err := kube.RbacV1().ClusterRoleBindings().Get(context.Background(), "kos-binding", metav1.GetOptions{}); err == nil {
		t.Fatal("the installation's cluster role binding survived")
	}
	if _, err := kube.RbacV1().ClusterRoles().Get(context.Background(), "kos-removed", metav1.GetOptions{}); err == nil {
		t.Fatal("the installation's cluster role survived")
	}
	if _, err := kube.RbacV1().ClusterRoles().Get(context.Background(), "kos-retained", metav1.GetOptions{}); err != nil {
		t.Fatalf("the role an outside binding keeps was removed: %v", err)
	}
	if _, err := kube.RbacV1().ClusterRoleBindings().Get(context.Background(), "outside", metav1.GetOptions{}); err != nil {
		t.Fatalf("the outside binding was removed: %v", err)
	}
	if _, err := kube.RbacV1().Roles("shop").Get(context.Background(), "kos-role", metav1.GetOptions{}); err == nil {
		t.Fatal("the installation's namespaced role survived")
	}
	if _, err := kube.RbacV1().Roles("shop").Get(context.Background(), "others-role", metav1.GetOptions{}); err != nil {
		t.Fatalf("an unmarked role was removed: %v", err)
	}
}

// TestUninstaller__deletesOnlyTheKernelDefinitions pins the definition removal:
// the kernel group's definitions go, a foreign group's definition stays.
func TestUninstaller__deletesOnlyTheKernelDefinitions(t *testing.T) {
	extensions := apiextensionsfake.NewSimpleClientset(
		&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "applications." + api.Group}, Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: api.Group}},
		&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "stores.example.test"}, Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: "example.test"}},
	)
	uninstaller := &Uninstaller{config: UninstallConfig{APIExtensions: extensions}}
	if err := uninstaller.deleteDefinitions(context.Background()); err != nil {
		t.Fatalf("delete definitions: %v", err)
	}
	if _, err := extensions.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), "applications."+api.Group, metav1.GetOptions{}); err == nil {
		t.Fatal("the kernel definition survived")
	}
	if _, err := extensions.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), "stores.example.test", metav1.GetOptions{}); err != nil {
		t.Fatalf("a foreign definition was removed: %v", err)
	}

	extensions.PrependReactor("list", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("definition store unavailable")
	})
	if err := uninstaller.deleteDefinitions(context.Background()); err == nil {
		t.Fatal("an unreadable definition store was accepted")
	}
}

// TestUninstaller__releasesOnlyTheKernelFinalizers pins C-33/C-54: the marker
// KOS puts on kernel objects is stripped and any other finalizer is kept.
func TestUninstaller__releasesOnlyTheKernelFinalizers(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), installFlowGVRs,
		adoptedApplication("kept", "kos.tsic.top/cleanup", "example.test/keep"),
		adoptedApplication("bare"),
	)
	uninstaller := &Uninstaller{config: UninstallConfig{Dynamic: client, Discovery: flowDiscovery()}}
	if err := uninstaller.releaseFinalizers(context.Background()); err != nil {
		t.Fatalf("release finalizers: %v", err)
	}
	kept, err := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: "v1beta1", Resource: "applications"}).
		Namespace("shop").Get(context.Background(), "kept", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the object: %v", err)
	}
	if finalizers := kept.GetFinalizers(); len(finalizers) != 1 || finalizers[0] != "example.test/keep" {
		t.Fatalf("finalizers = %v, want only the foreign one", finalizers)
	}
}

// TestUninstaller__leavesATraceableManifest pins the whole run over fakes: the
// workloads and definitions go, the addressed finalizer is released, retained
// data is reported, and the manifest names its generation time.
func TestUninstaller__leavesATraceableManifest(t *testing.T) {
	kube := kubernetesfake.NewSimpleClientset()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), installFlowGVRs,
		adoptedApplication("kept", "kos.tsic.top/cleanup"),
		claimObject("data", "pv-data", map[string]any{markers.ManagedBy: "kosd"}),
		volumeObjectForUninstall("pv-data", map[string]any{markers.ManagedBy: "kosd"}),
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": ControlPlaneName, "namespace": "kos-system"},
		}},
	)
	extensions := apiextensionsfake.NewSimpleClientset(
		&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "applications." + api.Group}, Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: api.Group}},
	)
	uninstaller, err := NewUninstaller(UninstallConfig{
		Namespace:     "kos-system",
		RetainData:    true,
		Kube:          kube,
		Dynamic:       client,
		APIExtensions: extensions,
		Discovery:     flowDiscovery(),
	})
	if err != nil {
		t.Fatalf("build the uninstaller: %v", err)
	}
	manifest, err := uninstaller.Uninstall(context.Background())
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if manifest.GeneratedAt.IsZero() {
		t.Fatal("the manifest names no generation time")
	}
	if _, err := client.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).
		Namespace("kos-system").Get(context.Background(), ControlPlaneName, metav1.GetOptions{}); err == nil {
		t.Fatal("the control plane survived")
	}
	if _, err := extensions.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), "applications."+api.Group, metav1.GetOptions{}); err == nil {
		t.Fatal("the kernel definition survived")
	}
	categories := map[string]bool{}
	for _, entry := range manifest.Entries {
		categories[entry.Category] = true
	}
	for _, want := range []string{LeftoverInstance, LeftoverReleasedClaim, LeftoverPersistentVolume} {
		if !categories[want] {
			t.Fatalf("manifest = %+v, want a %s entry", manifest.Entries, want)
		}
	}
	// The adopted instance still exists, so the post-deletion recheck keeps it.
	if !listed(manifest.Entries, LeftoverInstance, "kept") {
		t.Fatalf("manifest = %+v, want the surviving adopted instance", manifest.Entries)
	}
}

// TestUninstaller__stopsAtAnUnreadableClassList pins the first step: an
// uninstall that cannot know the installed classes fails before removing
// anything, and a configured fallback lets it continue.
func TestUninstaller__stopsAtAnUnreadableClassList(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), installFlowGVRs)
	client.PrependReactor("list", "systemcomponents", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("declaration store unavailable")
	})
	uninstaller, err := NewUninstaller(UninstallConfig{
		Namespace:     "kos-system",
		RetainData:    true,
		Kube:          kubernetesfake.NewSimpleClientset(),
		Dynamic:       client,
		APIExtensions: apiextensionsfake.NewSimpleClientset(),
		Discovery:     flowDiscovery(),
		Artifacts:     failingArtifacts{},
	})
	if err != nil {
		t.Fatalf("build the uninstaller: %v", err)
	}
	if _, err := uninstaller.Uninstall(context.Background()); err == nil || !strings.Contains(err.Error(), "system components") {
		t.Fatalf("uninstall = %v, want the class read failure", err)
	}

	uninstaller.config.ExtensionClasses = []schema.GroupKind{{Group: "widgets.example.test", Kind: "Widget"}}
	uninstaller.config.Artifacts = nil
	if _, err := uninstaller.Uninstall(context.Background()); err != nil {
		t.Fatalf("uninstall with a configured class list: %v", err)
	}
}
