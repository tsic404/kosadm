package admauthorization

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/write"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosadm/tests/acceptance/harness"
)

// desktopClass and channelClass are the two scopes ADR-048 must cover.
func desktopClass() extension.ObjectClass {
	return extension.ObjectClass{
		Group: "desktop.kos.tsic.top", Kind: "DesktopEntry", Resource: "desktopentries",
		Versions: []string{"v1"}, Namespaced: true,
	}
}

func channelClass() extension.ObjectClass {
	return extension.ObjectClass{
		Group: "notification.kos.tsic.top", Kind: "Channel", Resource: "channels",
		Versions: []string{"v1"},
	}
}

// TestRestrictedInstaller__CreatesTheDedicatedWriteGrants acts as the installer
// service account under exactly the rendered permissions: the dedicated write
// roles grant the executor more than the installer holds, so the creation is
// only admitted with the escalate verb the installation renders (ADR-048,
// KOSD-C-103).
func TestRestrictedInstaller__CreatesTheDedicatedWriteGrants(t *testing.T) {
	cluster := harness.Start(t)
	ctx := context.Background()
	if _, err := cluster.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the KOS namespace: %v", err)
	}
	if _, err := cluster.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "shop"},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the application namespace: %v", err)
	}
	for _, account := range []string{install.InstallerServiceAccount, install.WriteExecutorServiceAccount} {
		if _, err := cluster.Kube.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: account},
		}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("create service account %s: %v", account, err)
		}
	}
	documents, err := install.Render(install.Plan{
		Mode: install.ModeExisting, Owner: "owner", Namespace: namespace,
		Applications: []string{"shop"},
	})
	if err != nil {
		t.Fatalf("render the installation: %v", err)
	}
	// Only the installation identity's own permissions, as the install path
	// applies them.
	for _, document := range documents {
		if document.Object.GetKind() != "ClusterRole" && document.Object.GetKind() != "ClusterRoleBinding" {
			continue
		}
		if document.Object.GetName() != install.InstallerServiceAccount {
			continue
		}
		if _, err := cluster.Dynamic.Resource(document.GVR).Create(ctx, document.Object, metav1.CreateOptions{}); err != nil {
			t.Fatalf("apply %s %s: %v", document.Object.GetKind(), document.Object.GetName(), err)
		}
	}

	installer := harness.ServiceAccountUser(namespace, install.InstallerServiceAccount)
	restricted := cluster.DynamicAs(t, installer)
	component := extension.InstalledComponent{
		Name: "kos-dashboard", UID: "uid-dashboard", Phase: extension.PhaseReady, Digest: "sha256:dashboard",
		Loaded: extension.Loaded{
			Identifier:    "kos-dashboard",
			Contributions: extension.Contributions{ObjectClasses: []extension.ObjectClass{desktopClass()}},
			Permissions: []extension.Permission{{
				Contribution: "DesktopEntry", ObjectWriters: extension.RoleSet{write.RoleOwner},
			}},
		},
	}
	notification := extension.InstalledComponent{
		Name: "kos-notification", UID: "uid-notification", Phase: extension.PhaseReady, Digest: "sha256:notification",
		Loaded: extension.Loaded{
			Identifier:    "kos-notification",
			Contributions: extension.Contributions{ObjectClasses: []extension.ObjectClass{channelClass()}},
			Permissions: []extension.Permission{{
				Contribution: "Channel", ObjectWriters: extension.RoleSet{write.RoleOwner},
			}},
		},
	}
	if err := extension.ReconcileWriteGrants(ctx, restricted, []extension.InstalledComponent{component, notification},
		extension.WriteGrantOptions{Namespaces: []string{namespace, "shop"}, ExecutorNamespace: namespace}); err != nil {
		t.Fatalf("the restricted installation identity cannot create the dedicated write grants: %v", err)
	}

	roles := schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	for _, target := range []string{namespace, "shop"} {
		if _, err := cluster.Dynamic.Resource(roles).Namespace(target).
			Get(ctx, "kos-writer-kos-dashboard", metav1.GetOptions{}); err != nil {
			t.Fatalf("no dedicated namespaced grant in %s: %v", target, err)
		}
	}
	clusterRoles := schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	if _, err := cluster.Dynamic.Resource(clusterRoles).Get(ctx, "kos-writer-kos-notification", metav1.GetOptions{}); err != nil {
		t.Fatalf("no dedicated cluster grant: %v", err)
	}

	// The control plane identity gains neither the grant write nor the
	// extension write (KOSD-C-04, ADR-048).
	controlPlane := harness.ServiceAccountUser(namespace, install.ControlPlaneServiceAccount)
	if _, err := cluster.DynamicAs(t, controlPlane).Resource(roles).Namespace(namespace).
		Create(ctx, dedicatedRole(), metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
		t.Fatalf("the control-plane identity created a write grant: %v", err)
	}
}

// dedicatedRole is a role that would grant extension writes.
func dedicatedRole() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "Role",
		"metadata":   map[string]any{"name": "probe", "namespace": namespace},
		"rules": []any{map[string]any{
			"apiGroups": []any{"desktop.kos.tsic.top"},
			"resources": []any{"desktopentries"},
			"verbs":     []any{"create"},
		}},
	}}
}
