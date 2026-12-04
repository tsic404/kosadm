// Package admauthorization proves the control-plane read grant on a real API
// server: the installation renders get/list/watch on the API groups installed
// classes declare, and the control-plane identity cannot write the
// cluster-scoped role that carries it (KOSD-C-04, KOSD-C-79).
package admauthorization

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosadm/tests/acceptance/harness"
)

const (
	namespace = "kos-system"
	apiGroup  = "widgets-readaccess.example.test"
)

// TestControlPlaneReadsInstalledExtensionGroups renders the control-plane
// permissions the installation writes, then acts as the control-plane service
// account: listing the extension class must succeed, and replacing the
// cluster-scoped read role must be forbidden.
func TestControlPlaneReadsInstalledExtensionGroups(t *testing.T) {
	cluster := harness.Start(t)
	ctx := context.Background()

	if _, err := cluster.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the KOS namespace: %v", err)
	}
	if _, err := cluster.Kube.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: install.ControlPlaneServiceAccount},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the control-plane service account: %v", err)
	}
	if _, err := cluster.Kube.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: install.InstallerServiceAccount},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the installer service account: %v", err)
	}

	createDefinition(t, cluster)

	documents, err := install.Render(install.Plan{
		Mode:            install.ModeExisting,
		Owner:           "owner",
		Namespace:       namespace,
		ExtensionGroups: []string{apiGroup},
	})
	if err != nil {
		t.Fatalf("render the installation: %v", err)
	}
	for _, document := range documents {
		if document.Object.GetKind() != "ClusterRole" && document.Object.GetKind() != "ClusterRoleBinding" {
			continue
		}
		if _, err := cluster.Dynamic.Resource(document.GVR).Create(ctx, document.Object, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create %s %s: %v", document.Object.GetKind(), document.Object.GetName(), err)
		}
	}

	controlPlane := harness.ServiceAccountUser(namespace, install.ControlPlaneServiceAccount)
	resource := schema.GroupVersionResource{Group: apiGroup, Version: "v1", Resource: "widgets"}
	if _, err := cluster.DynamicAs(t, controlPlane).Resource(resource).List(ctx, metav1.ListOptions{}); err != nil {
		t.Fatalf("the control-plane identity cannot list the installed extension class: %v", err)
	}

	role, err := cluster.Kube.RbacV1().ClusterRoles().Get(ctx, install.ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the rendered control-plane role: %v", err)
	}
	role.Rules = append(role.Rules, rbacv1.PolicyRule{
		APIGroups: []string{apiGroup},
		Resources: []string{"*"},
		Verbs:     []string{"get", "list", "watch"},
	})
	if _, err := cluster.KubeAs(t, controlPlane).RbacV1().ClusterRoles().Update(ctx, role, metav1.UpdateOptions{}); !apierrors.IsForbidden(err) {
		t.Fatalf("the control-plane identity replaced its own cluster role: %v", err)
	}
	installer := harness.ServiceAccountUser(namespace, install.InstallerServiceAccount)
	if _, err := cluster.KubeAs(t, installer).RbacV1().ClusterRoles().Update(ctx, role, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("the installer identity cannot write the control-plane role: %v", err)
	}
}

// TestInstallWritesTheReadGrantAfterTheKernelPublishesIt drives the install
// sequence itself: the permissions step runs before the control plane, the
// simulated kernel publishes its handoff when it answers, and the read-grant
// step must then put the declared group into the control-plane role. Rendering
// a plan by hand cannot catch that ordering defect.
func TestInstallWritesTheReadGrantAfterTheKernelPublishesIt(t *testing.T) {
	cluster := harness.Start(t)
	installerIdentity := harness.InstallerIdentity()
	cluster.GrantClusterAdmin(t, installerIdentity)
	identityStore := harness.OpenIdentity(t, nil, nil)
	clients := cluster.InstallClients(t, installerIdentity)
	createDefinition(t, cluster)

	runner, err := install.New(install.Config{
		Plan: install.Plan{
			Mode:      install.ModeExisting,
			Owner:     "owner",
			Namespace: namespace,
		},
		Dynamic:               clients.Dynamic,
		Kube:                  clients.Kube,
		APIExtensions:         clients.APIExtensions,
		Definitions:           harness.Definitions(t),
		Accounts:              identityStore.Service,
		NoNodeAgentController: true,
		QuietWindow:           100 * time.Millisecond,
		SettleTimeout:         30 * time.Second,
		ReadGrantTimeout:      5 * time.Second,
		Ready: func(ctx context.Context) error {
			_, err := clients.Kube.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "kos-extension-read-groups", Namespace: namespace},
				Data:       map[string]string{"groups": `["` + apiGroup + `"]`},
			}, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				return nil
			}
			return err
		},
	})
	if err != nil {
		t.Fatalf("build the installer: %v", err)
	}
	if _, err := runner.Install(context.Background()); err != nil {
		t.Fatalf("install: %v", err)
	}

	role, err := cluster.Kube.RbacV1().ClusterRoles().Get(context.Background(), install.ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the rendered control-plane role: %v", err)
	}
	granted := false
	for _, rule := range role.Rules {
		if !contains(rule.APIGroups, apiGroup) {
			continue
		}
		if contains(rule.Verbs, "list") && contains(rule.Verbs, "get") && contains(rule.Verbs, "watch") {
			granted = true
		}
	}
	if !granted {
		t.Fatalf("the control-plane role does not grant list on %s after the install: %v", apiGroup, role.Rules)
	}
}

// contains reports whether values includes want.
func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// createDefinition installs the extension class the case lists.
func createDefinition(t *testing.T, cluster *harness.Cluster) {
	t.Helper()
	preserve := true
	definition := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets." + apiGroup},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: apiGroup,
			Scope: apiextensionsv1.ClusterScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "widgets",
				Singular: "widget",
				Kind:     "Widget",
				ListKind: "WidgetList",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name:    "v1",
				Served:  true,
				Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type:                   "object",
						XPreserveUnknownFields: &preserve,
					},
				},
			}},
		},
	}
	if _, err := cluster.APIExtensions.ApiextensionsV1().CustomResourceDefinitions().Create(context.Background(), definition, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the extension definition: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		served, err := cluster.APIExtensions.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), definition.Name, metav1.GetOptions{})
		if err == nil {
			for _, condition := range served.Status.Conditions {
				if condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the extension definition was not established")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
