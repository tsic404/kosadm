package authorization

import (
	"context"
	"testing"

	"github.com/tsic404/kosd/pkg/controllerbackend"
	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosadm/tests/integration/harness"
)

// TestControllerBackendGrants__LandInApprovedNamespaces pins KOSD-C-107 on a
// real API server: a namespaced class is granted in the installation namespace
// and in every declared application namespace, and nowhere else. A single Role
// in the backend's own namespace would leave the application namespaces it
// actually writes unauthorized.
func TestControllerBackendGrants__LandInApprovedNamespaces(t *testing.T) {
	cluster := harness.Start(t)
	ctx := context.Background()
	for _, name := range []string{namespace, "team-a", "unapproved"} {
		cluster.EnsureNamespace(t, name)
	}
	cluster.InstallCRD(t, "widgets.example.test", "v1", "Widget", "widgets", true)

	spec := controllerbackend.Spec{
		Namespace:    namespace,
		Install:      "install-1",
		Applications: []string{"team-a"},
		Backends: []controllerbackend.Backend{{
			Component:      "kos-notification",
			Identifier:     "kos-notification",
			Controller:     "delivery",
			Image:          "registry.kos.tsic.top/system/kos-notification-controller@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Endpoint:       "https://kos-notification-controller." + namespace + ".svc:8443",
			ServiceAccount: "kos-notification-controller",
			Namespace:      namespace,
			Manages: []controllerbackend.Class{{
				Group: "widgets.example.test", Kind: "Widget", Resource: "widgets", Namespaced: true, Exclusive: true,
			}},
		}},
	}
	documents, err := controllerbackend.Documents(spec)
	if err != nil {
		t.Fatalf("render the controller backend: %v", err)
	}
	// Apply the backend's own identity and grants, as the install path does.
	for _, document := range documents {
		switch document.Object.GetKind() {
		case "ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding":
		default:
			continue
		}
		var client dynamic.ResourceInterface = cluster.Dynamic.Resource(document.GVR)
		if target := document.Object.GetNamespace(); target != "" {
			client = cluster.Dynamic.Resource(document.GVR).Namespace(target)
		}
		if _, err := client.Create(ctx, document.Object, metav1.CreateOptions{}); err != nil {
			t.Fatalf("apply %s %s: %v", document.Object.GetKind(), document.Object.GetName(), err)
		}
	}
	if _, err := cluster.Kube.CoreV1().ServiceAccounts(namespace).Get(ctx, "kos-notification-controller", metav1.GetOptions{}); err != nil {
		t.Fatalf("read the backend service account: %v", err)
	}

	backend := harness.ServiceAccountUser(namespace, "kos-notification-controller")
	for _, target := range []string{namespace, "team-a"} {
		if !allowed(t, cluster, backend, "widgets.example.test", "widgets", "create", target) {
			t.Fatalf("the backend account cannot create the declared class in %s", target)
		}
	}
	if allowed(t, cluster, backend, "widgets.example.test", "widgets", "create", "unapproved") {
		t.Fatal("the backend account was granted an approved-class write outside every approved namespace")
	}
	// The grant is bounded to the declared class: another class of the same
	// group stays refused (KOSD-C-108).
	if allowed(t, cluster, backend, "widgets.example.test", "gadgets", "create", "team-a") {
		t.Fatal("the backend account was granted an undeclared class")
	}
}

// allowed asks the API server whether user may act on one resource.
func allowed(t *testing.T, cluster *harness.Cluster, user, group, resource, verb, target string) bool {
	t.Helper()
	review, err := cluster.Kube.AuthorizationV1().SubjectAccessReviews().Create(context.Background(),
		&authv1.SubjectAccessReview{Spec: authv1.SubjectAccessReviewSpec{
			User: user,
			ResourceAttributes: &authv1.ResourceAttributes{
				Group: group, Resource: resource, Verb: verb, Namespace: target,
			},
		}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("ask about %s %s in %s: %v", verb, resource, target, err)
	}
	return review.Status.Allowed
}
