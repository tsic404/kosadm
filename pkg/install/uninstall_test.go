package install

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/adoption"
	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/markers"
)

var (
	daemonSetGVR  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}
	deploymentGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	serviceGVR    = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	secretGVR     = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

	// persistentGVRs are the lists the data collection reads.
	persistentGVRs = map[schema.GroupVersionResource]string{
		claimResource:  "PersistentVolumeClaimList",
		volumeResource: "PersistentVolumeList",
	}
	// workloadGVRs are the lists the control-plane stop reads and deletes.
	workloadGVRs = map[schema.GroupVersionResource]string{
		daemonSetGVR:           "DaemonSetList",
		deploymentGVR:          "DeploymentList",
		serviceGVR:             "ServiceList",
		secretGVR:              "SecretList",
		serviceAccountResource: "ServiceAccountList",
	}
)

// TestUninstallRefusesUnreadableExtensionClasses pins C-54: a leftover list
// that cannot know the installed extension classes fails instead of silently
// dropping the adopted extension instances; an explicitly configured list is
// the fallback.
func TestUninstallRefusesUnreadableExtensionClasses(t *testing.T) {
	resource := schema.GroupVersionResource{Group: api.Group, Version: "v1beta1", Resource: "systemcomponents"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{resource: "SystemComponentList"},
	)
	client.PrependReactor("list", "systemcomponents", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("declaration store unavailable")
	})
	uninstaller := &Uninstaller{config: UninstallConfig{
		Dynamic:   client,
		Artifacts: extension.MemoryArtifacts{},
	}}
	if _, err := uninstaller.extensionClasses(context.Background()); err == nil {
		t.Fatal("an unreadable declaration store was accepted without a fallback")
	}

	uninstaller.config.ExtensionClasses = []schema.GroupKind{{Group: "widgets.example.test", Kind: "Widget"}}
	classes, err := uninstaller.extensionClasses(context.Background())
	if err != nil {
		t.Fatalf("configured classes were not used as the fallback: %v", err)
	}
	if len(classes) != 1 || classes[0].Kind != "Widget" {
		t.Fatalf("classes = %v, want the configured fallback", classes)
	}
}

// TestUninstallStampsTheFinishTime pins C-54's manifest time: the manifest
// names when the uninstall stopped, not when it began. The disposal moves the
// clock the uninstaller reads, so a value taken before the work is visible.
func TestUninstallStampsTheFinishTime(t *testing.T) {
	start := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	clock := start
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{
		RetainData: false,
		Dispose: disposerFunc(func(context.Context) error {
			clock = clock.Add(time.Hour)
			return nil
		}),
		Now: func() time.Time { return clock },
	})
	manifest, err := uninstaller.Uninstall(context.Background())
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if want := start.Add(time.Hour); !manifest.GeneratedAt.Equal(want) {
		t.Fatalf("GeneratedAt = %s, want the finish time %s", manifest.GeneratedAt, want)
	}
}

// TestUninstallKeepsCollectedEntriesOnFailure pins the failed-run contract: the
// manifest reports what the run had found before it stopped and still carries a
// time, so an operator reads a partial record instead of an empty one.
func TestUninstallKeepsCollectedEntriesOnFailure(t *testing.T) {
	kube := kubernetesfake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "adoption-snapshot-legacy", Namespace: DefaultNamespace,
			Labels: map[string]string{adoption.RecordLabel: adoption.RecordValue},
		},
	})
	extensions := apiextensionsfake.NewSimpleClientset()
	extensions.PrependReactor("list", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("definition store unavailable")
	})
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{
		RetainData:    true,
		Kube:          kube,
		APIExtensions: extensions,
	})
	manifest, err := uninstaller.Uninstall(context.Background())
	if err == nil {
		t.Fatal("an unreadable definition store was reported as a finished uninstall")
	}
	if !namesLeftover(manifest.Entries, LeftoverAdoptionSnapshot, "adoption-snapshot-legacy") {
		t.Fatalf("entries = %+v, want the snapshot collected before the failure", manifest.Entries)
	}
	if manifest.GeneratedAt.IsZero() {
		t.Fatal("a failed run carries no time")
	}
}

// TestUninstallKeepsCollectedEntriesWhenThePruneReadFails pins the last step of
// the manifest: an unreadable leftover while pruning instances must not wipe
// what the collection phase already found, or the CLI would print an empty
// "incomplete" manifest exactly when an operator needs the record.
func TestUninstallKeepsCollectedEntriesWhenThePruneReadFails(t *testing.T) {
	application := schema.GroupVersionResource{Group: api.Group, Version: "v1beta1", Resource: "applications"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			application:    "ApplicationList",
			claimResource:  "PersistentVolumeClaimList",
			volumeResource: "PersistentVolumeList",
		},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/v1beta1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name": "legacy", "namespace": DefaultNamespace,
				"labels": map[string]any{
					markers.AdoptedBy:      "owner",
					markers.AdoptionReason: "pre-existing",
				},
			},
		}},
	)
	client.PrependReactor("get", "applications", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(
			schema.GroupResource{Group: api.Group, Resource: "applications"}, "legacy", errors.New("denied"))
	})
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{
		RetainData: true,
		Dynamic:    client,
		Discovery: stubDiscovery{lists: []*metav1.APIResourceList{{
			GroupVersion: api.Group + "/v1beta1",
			APIResources: []metav1.APIResource{
				{Name: "applications", Kind: "Application", Namespaced: true, Verbs: []string{"list"}},
			},
		}}},
	})
	manifest, err := uninstaller.Uninstall(context.Background())
	if err == nil {
		t.Fatal("an unreadable leftover was reported as a finished uninstall")
	}
	if !namesLeftover(manifest.Entries, LeftoverInstance, "legacy") {
		t.Fatalf("entries = %+v, want the instance collected before the prune failed", manifest.Entries)
	}
	if manifest.GeneratedAt.IsZero() {
		t.Fatal("a failed run carries no time")
	}
}

// TestUninstallRemovesEveryIdentityOfTheExternalForm pins the ownership of the
// two clusters: the control-plane workload, its identity and its credential go
// from the control-plane cluster; the node agent and its identity go from the
// managed cluster; and the control-plane identity Render writes into the
// managed cluster goes too.
func TestUninstallRemovesEveryIdentityOfTheExternalForm(t *testing.T) {
	managed := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), workloadGVRs,
		namespacedObject("v1", "ServiceAccount", ControlPlaneServiceAccount),
		namespacedObject("v1", "ServiceAccount", NodeAgentName),
		namespacedObject("apps/v1", "DaemonSet", NodeAgentName),
	)
	controlPlane := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), workloadGVRs,
		namespacedObject("v1", "ServiceAccount", ControlPlaneServiceAccount),
		namespacedObject("apps/v1", "Deployment", ControlPlaneName),
		namespacedObject("v1", "Service", ControlPlaneName),
		namespacedObject("v1", "Secret", ManagedCredentialSecret),
	)
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{
		Mode:       ModeExternal,
		RetainData: true,
		Dynamic:    managed,
		ControlPlaneCluster: &Cluster{
			Dynamic:       controlPlane,
			Kube:          kubernetesfake.NewSimpleClientset(),
			APIExtensions: apiextensionsfake.NewSimpleClientset(),
		},
	})
	ctx := context.Background()
	if err := uninstaller.stopControlPlane(ctx); err != nil {
		t.Fatalf("stop the control plane: %v", err)
	}
	managedObjects := []struct {
		resource schema.GroupVersionResource
		name     string
	}{
		{serviceAccountResource, ControlPlaneServiceAccount},
		{serviceAccountResource, NodeAgentName},
		{daemonSetGVR, NodeAgentName},
	}
	for _, object := range managedObjects {
		_, err := managed.Resource(object.resource).Namespace(DefaultNamespace).Get(ctx, object.name, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("the managed cluster still holds %s %s: %v", object.resource.Resource, object.name, err)
		}
	}
	controlPlaneObjects := []struct {
		resource schema.GroupVersionResource
		name     string
	}{
		{serviceAccountResource, ControlPlaneServiceAccount},
		{deploymentGVR, ControlPlaneName},
		{serviceGVR, ControlPlaneName},
		{secretGVR, ManagedCredentialSecret},
	}
	for _, object := range controlPlaneObjects {
		_, err := controlPlane.Resource(object.resource).Namespace(DefaultNamespace).Get(ctx, object.name, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("the control-plane cluster still holds %s %s: %v", object.resource.Resource, object.name, err)
		}
	}
}

// TestDeletePermissionsKeepsUnlabelledNamesakes pins the ownership rule: the
// installer labels what it writes, so a same-named object without the marker
// belongs to someone else and must survive the uninstall.
func TestDeletePermissionsKeepsUnlabelledNamesakes(t *testing.T) {
	managed := map[string]string{markers.ManagedBy: "kosd"}
	kube := kubernetesfake.NewSimpleClientset(
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: ControlPlaneName}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: ControlPlaneName, Namespace: "other"}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ControlPlaneName, Namespace: "other"}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: NodeAgentName, Labels: managed}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: NodeAgentName, Labels: managed}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "kos-reader", Namespace: "other", Labels: managed}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "kos-reader", Namespace: "other", Labels: managed}},
	)
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{RetainData: true, Kube: kube})
	ctx := context.Background()
	if err := uninstaller.deletePermissions(ctx); err != nil {
		t.Fatalf("delete permissions: %v", err)
	}
	if _, err := kube.RbacV1().ClusterRoles().Get(ctx, ControlPlaneName, metav1.GetOptions{}); err != nil {
		t.Fatalf("the unlabelled cluster role was deleted: %v", err)
	}
	if _, err := kube.RbacV1().Roles("other").Get(ctx, ControlPlaneName, metav1.GetOptions{}); err != nil {
		t.Fatalf("the unlabelled role was deleted: %v", err)
	}
	if _, err := kube.RbacV1().RoleBindings("other").Get(ctx, ControlPlaneName, metav1.GetOptions{}); err != nil {
		t.Fatalf("the unlabelled role binding was deleted: %v", err)
	}
	for _, missing := range []struct {
		resource, namespace, name string
	}{
		{"clusterroles", "", NodeAgentName},
		{"clusterrolebindings", "", NodeAgentName},
		{"roles", "other", "kos-reader"},
		{"rolebindings", "other", "kos-reader"},
	} {
		if err := deleted(kube, ctx, missing.resource, missing.namespace, missing.name); err != nil {
			t.Fatal(err)
		}
	}
}

// deleted reports whether the named RBAC object is gone.
func deleted(kube *kubernetesfake.Clientset, ctx context.Context, resource, namespace, name string) error {
	var err error
	switch resource {
	case "clusterroles":
		_, err = kube.RbacV1().ClusterRoles().Get(ctx, name, metav1.GetOptions{})
	case "clusterrolebindings":
		_, err = kube.RbacV1().ClusterRoleBindings().Get(ctx, name, metav1.GetOptions{})
	case "roles":
		_, err = kube.RbacV1().Roles(namespace).Get(ctx, name, metav1.GetOptions{})
	case "rolebindings":
		_, err = kube.RbacV1().RoleBindings(namespace).Get(ctx, name, metav1.GetOptions{})
	}
	if !apierrors.IsNotFound(err) {
		return errors.New(resource + " " + name + " survived the labelled cleanup")
	}
	return nil
}

// disposerFunc adapts a function to DataDisposer.
type disposerFunc func(context.Context) error

// Dispose implements DataDisposer.
func (f disposerFunc) Dispose(ctx context.Context) error { return f(ctx) }

// newUninstallerUnderTest builds an uninstaller over the given piece and fills
// every client the case leaves out with a fake that holds nothing.
func newUninstallerUnderTest(t *testing.T, config UninstallConfig) *Uninstaller {
	t.Helper()
	if config.Dynamic == nil {
		config.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), persistentGVRs)
	}
	if config.Kube == nil {
		config.Kube = kubernetesfake.NewSimpleClientset()
	}
	if config.APIExtensions == nil {
		config.APIExtensions = apiextensionsfake.NewSimpleClientset()
	}
	if config.Discovery == nil {
		config.Discovery = &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{}}
	}
	uninstaller, err := NewUninstaller(config)
	if err != nil {
		t.Fatalf("build uninstaller: %v", err)
	}
	return uninstaller
}

// namespacedObject is one installation object as the cluster stores it.
func namespacedObject(apiVersion, kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": DefaultNamespace},
	}}
}

// namesLeftover reports one entry of one category.
func namesLeftover(entries []Leftover, category, name string) bool {
	for _, entry := range entries {
		if entry.Category == category && entry.Object.Name == name {
			return true
		}
	}
	return false
}

// TestUninstall__manifestListsAllSixCategories pins the record itself: one
// object of every kind the manifest names produces a non-empty entry in each
// of the six categories, including the ones a run leaves empty (C-54).
func TestUninstall__manifestListsAllSixCategories(t *testing.T) {
	application := schema.GroupVersionResource{Group: api.Group, Version: "v1beta1", Resource: "applications"}
	listKinds := uninstallTestListKinds()
	listKinds[application] = "ApplicationList"
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds,
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": map[string]any{
				"name": "kept-data", "namespace": DefaultNamespace,
				"labels": map[string]any{markers.Released: "true"},
			},
			"spec": map[string]any{"volumeName": "pv-kept"},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolume",
			"metadata": map[string]any{"name": "pv-kept"},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/v1beta1", "kind": "Application",
			"metadata": map[string]any{
				"name": "legacy", "namespace": DefaultNamespace,
				"labels": map[string]any{
					markers.AdoptedBy:      "owner",
					markers.AdoptionReason: "pre-existing",
				},
			},
		}},
	)
	residuals, err := extension.EncodeResiduals([]extension.Residual{{
		Object:      v1beta1.ObjectRef{Version: "v1", Kind: "ConfigMap", Namespace: DefaultNamespace, Name: "widget-data"},
		Disposition: extension.ResidualRetained,
	}})
	if err != nil {
		t.Fatalf("encode the residual manifest: %v", err)
	}
	managed := map[string]string{markers.ManagedBy: "kosd"}
	kube := kubernetesfake.NewSimpleClientset(
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "kos-reader", Labels: managed}},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "outside-binding"},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "kos-reader"},
		},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: "adoption-snapshot-legacy", Namespace: DefaultNamespace,
			Labels: map[string]string{adoption.RecordLabel: adoption.RecordValue},
		}},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: "kos-extension-residual-uid", Namespace: DefaultNamespace,
				Labels: map[string]string{extension.ResidualLabel: "uid"},
			},
			Data: map[string]string{extension.ResidualKey: residuals},
		},
	)
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{
		RetainData: true,
		Dynamic:    dynamic,
		Kube:       kube,
		Discovery: stubDiscovery{lists: []*metav1.APIResourceList{{
			GroupVersion: api.Group + "/v1beta1",
			APIResources: []metav1.APIResource{
				{Name: "applications", Kind: "Application", Namespaced: true, Verbs: []string{"list"}},
			},
		}}},
	})
	manifest, err := uninstaller.Uninstall(context.Background())
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	for _, category := range Categories() {
		if entries := manifest.ByCategory(category); len(entries) == 0 {
			t.Errorf("category %q names no leftover; entries = %+v", category, manifest.Entries)
		}
	}
}

// TestUninstall__removesTheInstallationAndItsObjects pins what an uninstall
// removes: the control plane and its service, the node agent, the identities
// and the app-namespace Role and Binding the installation rendered, and the
// object definitions, while same-kind objects of other owners stay (C-54).
func TestUninstall__removesTheInstallationAndItsObjects(t *testing.T) {
	ctx := context.Background()
	plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"apps"}}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render the installation: %v", err)
	}
	type applied struct {
		resource  schema.GroupVersionResource
		namespace string
		name      string
	}
	var workloads []runtime.Object
	var workloadObjects []applied
	var permissions []runtime.Object
	var permissionObjects []applied
	for _, document := range documents {
		object := document.Object
		name := object.GetName()
		record := applied{resource: document.GVR, namespace: object.GetNamespace(), name: name}
		switch document.GVR.Resource {
		case "serviceaccounts":
			if name != ControlPlaneServiceAccount && name != NodeAgentName {
				continue
			}
			workloads = append(workloads, object)
			workloadObjects = append(workloadObjects, record)
		case "deployments", "services", "daemonsets":
			if name != ControlPlaneName && name != NodeAgentName {
				continue
			}
			workloads = append(workloads, object)
			workloadObjects = append(workloadObjects, record)
		case "clusterroles":
			if name != ControlPlaneName && name != NodeAgentName {
				continue
			}
			permissions = append(permissions, uninstallTestTyped(t, object, &rbacv1.ClusterRole{}))
			permissionObjects = append(permissionObjects, record)
		case "clusterrolebindings":
			if name != ControlPlaneName && name != NodeAgentName {
				continue
			}
			permissions = append(permissions, uninstallTestTyped(t, object, &rbacv1.ClusterRoleBinding{}))
			permissionObjects = append(permissionObjects, record)
		case "roles":
			if name != ControlPlaneName {
				continue
			}
			permissions = append(permissions, uninstallTestTyped(t, object, &rbacv1.Role{}))
			permissionObjects = append(permissionObjects, record)
		case "rolebindings":
			if name != ControlPlaneName {
				continue
			}
			permissions = append(permissions, uninstallTestTyped(t, object, &rbacv1.RoleBinding{}))
			permissionObjects = append(permissionObjects, record)
		}
	}
	unrelatedWorkloads := []struct {
		resource schema.GroupVersionResource
		object   *unstructured.Unstructured
	}{
		{deploymentGVR, namespacedObject("apps/v1", "Deployment", "other-workload")},
		{serviceGVR, namespacedObject("v1", "Service", "other-workload")},
		{daemonSetGVR, namespacedObject("apps/v1", "DaemonSet", "other-workload")},
		{serviceAccountResource, namespacedObject("v1", "ServiceAccount", "other-workload")},
	}
	for _, unrelated := range unrelatedWorkloads {
		workloads = append(workloads, unrelated.object)
	}
	kube := kubernetesfake.NewSimpleClientset(append(permissions,
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "other-role"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "other-role"}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "other-role", Namespace: "apps"}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "other-role", Namespace: "apps"}},
	)...)
	definition := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "applications." + api.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: api.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "applications", Kind: "Application"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1beta1", Served: true, Storage: true},
			},
		},
	}
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), uninstallTestListKinds(), workloads...)
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{
		RetainData:    true,
		Dynamic:       dynamic,
		Kube:          kube,
		APIExtensions: apiextensionsfake.NewSimpleClientset(definition),
		Discovery:     stubDiscovery{},
	})
	if _, err := uninstaller.Uninstall(ctx); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	for _, object := range workloadObjects {
		_, err := dynamic.Resource(object.resource).Namespace(object.namespace).Get(ctx, object.name, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			t.Errorf("%s %s survived the uninstall: %v", object.resource.Resource, object.name, err)
		}
	}
	for _, object := range permissionObjects {
		if err := deleted(kube, ctx, object.resource.Resource, object.namespace, object.name); err != nil {
			t.Error(err)
		}
	}
	if _, err := kube.RbacV1().ClusterRoles().Get(ctx, "other-role", metav1.GetOptions{}); err != nil {
		t.Fatalf("the other owner's cluster role was moved: %v", err)
	}
	if _, err := kube.RbacV1().ClusterRoleBindings().Get(ctx, "other-role", metav1.GetOptions{}); err != nil {
		t.Fatalf("the other owner's cluster role binding was moved: %v", err)
	}
	if _, err := kube.RbacV1().Roles("apps").Get(ctx, "other-role", metav1.GetOptions{}); err != nil {
		t.Fatalf("the other owner's role was moved: %v", err)
	}
	if _, err := kube.RbacV1().RoleBindings("apps").Get(ctx, "other-role", metav1.GetOptions{}); err != nil {
		t.Fatalf("the other owner's role binding was moved: %v", err)
	}
	for _, unrelated := range unrelatedWorkloads {
		if _, err := dynamic.Resource(unrelated.resource).Namespace(DefaultNamespace).Get(
			ctx, unrelated.object.GetName(), metav1.GetOptions{}); err != nil {
			t.Errorf("unrelated %s %s was removed: %v", unrelated.resource.Resource, unrelated.object.GetName(), err)
		}
	}
	if _, err := uninstaller.config.APIExtensions.ApiextensionsV1().CustomResourceDefinitions().Get(
		ctx, definition.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the object definition survived the uninstall: %v", err)
	}
}

// TestUninstall__keepsAnotherOwnersObjects pins the ownership boundary: an
// unlabelled Role and Binding of another owner survive even when the
// installation's own permission objects are removed (C-54).
func TestUninstall__keepsAnotherOwnersObjects(t *testing.T) {
	ctx := context.Background()
	managed := map[string]string{markers.ManagedBy: "kosd"}
	kube := kubernetesfake.NewSimpleClientset(
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: ControlPlaneName, Labels: managed}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ControlPlaneName, Labels: managed}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "other-owner"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "other-owner"}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "other-owner", Namespace: "apps"}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "other-owner", Namespace: "apps"}},
	)
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{
		RetainData: true,
		Kube:       kube,
		Discovery:  stubDiscovery{},
	})
	if _, err := uninstaller.Uninstall(ctx); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	for _, removed := range []struct{ resource, namespace, name string }{
		{"clusterroles", "", ControlPlaneName},
		{"clusterrolebindings", "", ControlPlaneName},
	} {
		if err := deleted(kube, ctx, removed.resource, removed.namespace, removed.name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := kube.RbacV1().ClusterRoles().Get(ctx, "other-owner", metav1.GetOptions{}); err != nil {
		t.Fatalf("the other owner's cluster role was removed: %v", err)
	}
	if _, err := kube.RbacV1().ClusterRoleBindings().Get(ctx, "other-owner", metav1.GetOptions{}); err != nil {
		t.Fatalf("the other owner's cluster role binding was removed: %v", err)
	}
	if _, err := kube.RbacV1().Roles("apps").Get(ctx, "other-owner", metav1.GetOptions{}); err != nil {
		t.Fatalf("the other owner's role was removed: %v", err)
	}
	if _, err := kube.RbacV1().RoleBindings("apps").Get(ctx, "other-owner", metav1.GetOptions{}); err != nil {
		t.Fatalf("the other owner's role binding was removed: %v", err)
	}
}

// TestUninstall__disposedDataLeavesNoClaimsOrVolumes pins the disposed path:
// once the disposer removed the claims and volumes, the manifest reports no
// leftover of the data categories and the objects are gone (C-54).
func TestUninstall__disposedDataLeavesNoClaimsOrVolumes(t *testing.T) {
	ctx := context.Background()
	const (
		claimName  = "kos-control-plane-data"
		volumeName = "pv-data"
	)
	managed := map[string]any{markers.ManagedBy: "kosd"}
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), persistentGVRs,
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": map[string]any{"name": claimName, "namespace": DefaultNamespace, "labels": managed},
			"spec":     map[string]any{"volumeName": volumeName},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolume",
			"metadata": map[string]any{"name": volumeName, "labels": managed},
		}},
	)
	disposed := false
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{
		RetainData: false,
		Dispose: disposerFunc(func(ctx context.Context) error {
			disposed = true
			if err := dynamic.Resource(claimResource).Namespace(DefaultNamespace).Delete(ctx, claimName, metav1.DeleteOptions{}); err != nil {
				return err
			}
			return dynamic.Resource(volumeResource).Delete(ctx, volumeName, metav1.DeleteOptions{})
		}),
		Dynamic:   dynamic,
		Discovery: stubDiscovery{},
	})
	manifest, err := uninstaller.Uninstall(ctx)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if !disposed {
		t.Fatal("the uninstall removed no data")
	}
	for _, category := range []string{LeftoverReleasedClaim, LeftoverPersistentVolume} {
		if entries := manifest.ByCategory(category); len(entries) != 0 {
			t.Errorf("category %q still names disposed data: %+v", category, entries)
		}
	}
	if _, err := dynamic.Resource(claimResource).Namespace(DefaultNamespace).Get(ctx, claimName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the disposed claim survived: %v", err)
	}
	if _, err := dynamic.Resource(volumeResource).Get(ctx, volumeName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the disposed volume survived: %v", err)
	}
}

// uninstallTestListKinds registers the lists the uninstall reads.
func uninstallTestListKinds() map[schema.GroupVersionResource]string {
	listKinds := make(map[schema.GroupVersionResource]string, len(persistentGVRs)+len(workloadGVRs))
	for resource, listKind := range persistentGVRs {
		listKinds[resource] = listKind
	}
	for resource, listKind := range workloadGVRs {
		listKinds[resource] = listKind
	}
	return listKinds
}

// uninstallTestTyped converts one rendered document into the typed object its
// client stores.
func uninstallTestTyped(t *testing.T, document *unstructured.Unstructured, target any) runtime.Object {
	t.Helper()
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(document.Object, target); err != nil {
		t.Fatalf("convert %s %s: %v", document.GetKind(), document.GetName(), err)
	}
	object, ok := target.(runtime.Object)
	if !ok {
		t.Fatalf("%T is not a runtime object", target)
	}
	return object
}
