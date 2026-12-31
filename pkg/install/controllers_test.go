package install

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"

	"github.com/tsic404/kosd/pkg/extension"
)

// TestRenderControllerCredentialEntry verifies KOSD-C-116 at the install seam:
// the private entry material exists before any backend does, so the control
// plane mounts it and a late backend can be approved against it. The entry
// material is the three credential Secrets, both registration documents with
// empty arrays, and the control-plane workload and service wired to it.
func TestRenderControllerCredentialEntry(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, name := range []string{CredentialServerSecret, KernelClientSecret, CredentialClientCASecret} {
		document := documentByName(t, documents, "Secret", name)
		if document.GetLabels()[ControllerBackendLabel] != "true" {
			t.Fatalf("secret %s labels = %v, want the revocation label", name, document.GetLabels())
		}
	}
	for _, registration := range []struct{ name, key string }{
		{ControllerRuntimeConfigMap, ControllerRuntimeConfigKey},
		{CredentialBindingConfigMap, CredentialBindingConfigKey},
	} {
		document := documentByName(t, documents, "ConfigMap", registration.name)
		if document.GetLabels()[ControllerBackendLabel] != "true" {
			t.Fatalf("config map %s labels = %v, want the revocation label", registration.name, document.GetLabels())
		}
		var entries []map[string]any
		if err := json.Unmarshal([]byte(document.Object["data"].(map[string]any)[registration.key].(string)), &entries); err != nil {
			t.Fatalf("decode %s: %v", registration.name, err)
		}
		if len(entries) != 0 {
			t.Fatalf("%s = %+v, want no entry before a backend is approved", registration.name, entries)
		}
	}

	controlPlane := documentByName(t, documents, "Deployment", ControlPlaneName)
	controlPlaneArgs := containerArgs(t, controlPlane)
	for _, flag := range []string{"-credential-address", "-credential-cert-file", "-credential-key-file", "-credential-client-ca-file"} {
		if !containsString(controlPlaneArgs, flag) {
			t.Fatalf("control-plane args %v miss %s", controlPlaneArgs, flag)
		}
	}

	service := documentByName(t, documents, "Service", ControlPlaneName)
	ports, _, err := unstructuredNestedSlice(service.Object, "spec", "ports")
	if err != nil {
		t.Fatalf("read the control-plane service ports: %v", err)
	}
	served := false
	for _, port := range ports {
		if port.(map[string]any)["name"] == "channel-credential" {
			served = true
		}
	}
	if !served {
		t.Fatalf("the control-plane service ports %v expose no channel-credential port", ports)
	}
}

// TestRenderWindowVerificationEntry verifies the install seam of KOSD-C-131:
// the private window-token check has its own registration document, authority
// and serving certificate before any backend is approved, and the control
// plane is wired to them independently of the channel credential entry.
func TestRenderWindowVerificationEntry(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, name := range []string{WindowVerificationClientCASecret, WindowVerificationServerSecret} {
		documentByName(t, documents, "Secret", name)
	}
	registration := documentByName(t, documents, "ConfigMap", WindowVerificationBindingsConfigMap)
	var entries []map[string]any
	if err := json.Unmarshal([]byte(registration.Object["data"].(map[string]any)[WindowVerificationBindingsKey].(string)), &entries); err != nil {
		t.Fatalf("decode %s: %v", WindowVerificationBindingsConfigMap, err)
	}
	if len(entries) != 0 {
		t.Fatalf("%s = %+v, want no binding before an operator approves one", WindowVerificationBindingsConfigMap, entries)
	}
	controlPlane := documentByName(t, documents, "Deployment", ControlPlaneName)
	controlPlaneArgs := containerArgs(t, controlPlane)
	for _, flag := range []string{
		"-window-verification-address", "-window-verification-cert-file",
		"-window-verification-key-file", "-window-verification-client-ca-file",
	} {
		if !containsString(controlPlaneArgs, flag) {
			t.Fatalf("control-plane args %v miss %s", controlPlaneArgs, flag)
		}
	}
	service := documentByName(t, documents, "Service", ControlPlaneName)
	ports, _, err := unstructuredNestedSlice(service.Object, "spec", "ports")
	if err != nil {
		t.Fatalf("read the control-plane service ports: %v", err)
	}
	served := false
	for _, port := range ports {
		if port.(map[string]any)["name"] == "window-verification" {
			served = true
		}
	}
	if !served {
		t.Fatalf("the control-plane service ports %v expose no window-verification port", ports)
	}
}

// TestExternalControlPlaneCarriesNoCredentialEntry verifies KOSD-C-106's other
// half at the install seam: the external form does not run controller backends,
// so neither the managed-cluster documents nor the control-plane side carry the
// private entry, the registration documents or the credential port. The entry
// exists exactly where the installation runs the backends.
func TestExternalControlPlaneCarriesNoCredentialEntry(t *testing.T) {
	plan := Plan{Mode: ModeExternal, Owner: "owner",
		Managed: ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")}}
	forms := map[string]func(Plan) ([]Document, error){"managed": Render, "control-plane": RenderControlPlane}
	for name, render := range forms {
		documents, err := render(plan)
		if err != nil {
			t.Fatalf("%s: render: %v", name, err)
		}
		for kind, names := range map[string][]string{
			"Secret":    {CredentialServerSecret, KernelClientSecret, CredentialClientCASecret, WindowVerificationServerSecret, WindowVerificationClientCASecret},
			"ConfigMap": {ControllerRuntimeConfigMap, CredentialBindingConfigMap, WindowVerificationBindingsConfigMap},
		} {
			for _, object := range names {
				for _, document := range documents {
					if document.Object.GetKind() == kind && document.Object.GetName() == object {
						t.Fatalf("%s: the external form rendered %s %s", name, kind, object)
					}
				}
			}
		}
		for _, document := range documents {
			if document.Object.GetKind() != "Deployment" {
				continue
			}
			for _, flag := range []string{"-credential-address", "-credential-cert-file", "-credential-key-file", "-credential-client-ca-file", "-window-verification-address"} {
				if containsString(containerArgs(t, document.Object), flag) {
					t.Fatalf("%s: %s passed %s to the control plane", name, document.Object.GetName(), flag)
				}
			}
		}
	}
}

// TestInstallerRoleCarriesTheBackendWrites pins ADR-051's whitelist for the
// identity the resident loop runs as: it creates and revokes the backends it
// renders in its own namespace, writes the two registration documents by name,
// reads the certificates it issued without listing Secrets, and asks the API
// server for a backend account's effective permissions before registering it
// (KOSD-C-115, KOSD-C-107).
func TestInstallerRoleCarriesTheBackendWrites(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"shop"}})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	role := documentByName(t, documents, "Role", InstallerServiceAccount)
	namespaced := map[string]map[string]any{}
	for _, raw := range nestedSlice(t, role, "rules") {
		entry := raw.(map[string]any)
		for _, resource := range stringsOf(entry["resources"]) {
			namespaced[resource] = entry
		}
	}
	for _, resource := range []string{"deployments", "services", "serviceaccounts"} {
		entry, found := namespaced[resource]
		if !found {
			t.Fatalf("installer role rules miss %s", resource)
		}
		if verbs := stringsOf(entry["verbs"]); !containsAll(verbs, "get", "list", "watch", "create", "update", "patch", "delete") {
			t.Fatalf("%s verbs = %v, want the full set the loop applies and revokes with", resource, verbs)
		}
	}
	secrets := namespaced["secrets"]
	if secrets == nil {
		t.Fatalf("installer role rules miss secrets")
	}
	if verbs := stringsOf(secrets["verbs"]); !containsAll(verbs, "get", "create", "update", "patch", "delete") {
		t.Fatalf("secret verbs = %v", verbs)
	} else if containsAny(verbs, "list", "watch") {
		t.Fatalf("secret verbs = %v, want no list or watch: the installation reads its own certificates by name", verbs)
	}
	registrations := namespaced["configmaps"]
	if registrations == nil {
		t.Fatalf("installer role rules miss configmaps")
	}
	// Three named documents: the two registration documents and the read-grant
	// handoff. Nothing lists or watches the namespace's ConfigMaps (KOSD-C-115).
	if names := stringsOf(registrations["resourceNames"]); len(names) != 3 ||
		!(names[0] == ControllerRuntimeConfigMap && names[1] == CredentialBindingConfigMap && names[2] == extension.ReadGroupsConfigMap) {
		t.Fatalf("configmap rule names = %v, want the two registrations and the read-grant handoff", registrations["resourceNames"])
	}
	if verbs := stringsOf(registrations["verbs"]); !containsAll(verbs, "get", "update", "patch") {
		t.Fatalf("configmap verbs = %v", verbs)
	} else if containsAny(verbs, "list", "watch") {
		t.Fatalf("configmap verbs = %v, want the named documents only", verbs)
	}

	clusterRole := documentByName(t, documents, "ClusterRole", InstallerServiceAccount)
	checked := false
	for _, raw := range nestedSlice(t, clusterRole, "rules") {
		entry := raw.(map[string]any)
		if groups := stringsOf(entry["apiGroups"]); len(groups) != 1 || groups[0] != "authorization.k8s.io" {
			continue
		}
		checked = containsAll(stringsOf(entry["verbs"]), "create")
	}
	if !checked {
		t.Fatalf("installer cluster role cannot create subject access reviews")
	}
}

// TestUninstallerRevokesControllerBackends verifies KOSD-C-111's revocation
// half: uninstall removes every labelled backend object, including the
// cluster-wide grant a cluster-scoped class needs, so a stopped installation
// cannot keep writing or keep an old credential usable.
func TestUninstallerRevokesControllerBackends(t *testing.T) {
	labels := map[string]string{ControllerBackendLabel: "true", "app.kubernetes.io/managed-by": "kosd"}
	kube := kubernetesfake.NewSimpleClientset(
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "kos-system", Labels: labels}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "kos-system", Labels: labels}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "kos-system", Labels: labels}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "backend-client", Namespace: "kos-system", Labels: labels}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: ControllerRuntimeConfigMap, Namespace: "kos-system", Labels: labels}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "kos-system", Labels: labels}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "kos-system", Labels: labels}},
		// A namespaced class is granted in the application namespaces too, so
		// revocation has to reach outside the installation namespace.
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "team-a", Labels: labels}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "team-a", Labels: labels}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "backend", Labels: labels}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "backend", Labels: labels}},
	)
	uninstaller := &Uninstaller{config: UninstallConfig{Namespace: "kos-system", Kube: kube}}
	if err := uninstaller.revokeControllerBackends(context.Background()); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	deployments, _ := kube.AppsV1().Deployments("kos-system").List(context.Background(), metav1.ListOptions{})
	secrets, _ := kube.CoreV1().Secrets("kos-system").List(context.Background(), metav1.ListOptions{})
	configMaps, _ := kube.CoreV1().ConfigMaps("kos-system").List(context.Background(), metav1.ListOptions{})
	roles, _ := kube.RbacV1().Roles(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
	clusterRoles, _ := kube.RbacV1().ClusterRoles().List(context.Background(), metav1.ListOptions{})
	clusterBindings, _ := kube.RbacV1().ClusterRoleBindings().List(context.Background(), metav1.ListOptions{})
	if len(deployments.Items)+len(secrets.Items)+len(configMaps.Items)+len(roles.Items) != 0 {
		t.Fatalf("controller backend objects survived revocation: %d/%d/%d/%d",
			len(deployments.Items), len(secrets.Items), len(configMaps.Items), len(roles.Items))
	}
	if len(clusterRoles.Items)+len(clusterBindings.Items) != 0 {
		t.Fatalf("the cluster-wide grant survived revocation: %d/%d",
			len(clusterRoles.Items), len(clusterBindings.Items))
	}
}

// containerArgs returns the first container's argument list.
func containerArgs(t *testing.T, deployment *unstructured.Unstructured) []string {
	t.Helper()
	containers, _, err := unstructuredNestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || len(containers) == 0 {
		t.Fatalf("deployment %s has no containers: %v", deployment.GetName(), err)
	}
	raw := containers[0].(map[string]any)["args"].([]any)
	args := make([]string, 0, len(raw))
	for _, value := range raw {
		args = append(args, value.(string))
	}
	return args
}

// unstructuredNestedSlice reads one nested slice from an object.
func unstructuredNestedSlice(object map[string]any, fields ...string) ([]any, bool, error) {
	return unstructured.NestedSlice(object, fields...)
}

// TestInstallerRoleBindsOnlyOnRoles verifies ADR-051's placement rule: bind
// and escalate are judged on the Role or ClusterRole a binding references, so
// the binding rules must carry neither. The refusal is asserted, not just the
// presence of the role rules: an ineffective grant is still a grant outside
// the table the decision signed (KOSD-C-115).
func TestInstallerRoleBindsOnlyOnRoles(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, kind := range []string{"Role", "ClusterRole"} {
		object := documentByName(t, documents, kind, InstallerServiceAccount)
		for _, raw := range nestedSlice(t, object, "rules") {
			entry := raw.(map[string]any)
			resources := stringsOf(entry["resources"])
			binding := false
			for _, resource := range resources {
				if strings.HasSuffix(resource, "bindings") {
					binding = true
				}
			}
			if !binding {
				continue
			}
			verbs := stringsOf(entry["verbs"])
			if containsAny(verbs, "bind", "escalate") {
				t.Fatalf("%s binding rule %v carries %v, want neither bind nor escalate", kind, resources, verbs)
			}
		}
	}
}
