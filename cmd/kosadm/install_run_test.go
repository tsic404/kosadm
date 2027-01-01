package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosd/api"
)

// renderedListKinds are the classes the renderer writes, with the list kind the
// fake dynamic client needs to read them.
var renderedListKinds = map[schema.GroupVersionResource]string{
	{Version: "v1", Resource: "namespaces"}:                                              "NamespaceList",
	{Version: "v1", Resource: "serviceaccounts"}:                                         "ServiceAccountList",
	{Version: "v1", Resource: "services"}:                                                "ServiceList",
	{Version: "v1", Resource: "configmaps"}:                                              "ConfigMapList",
	{Version: "v1", Resource: "secrets"}:                                                 "SecretList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}:        "ClusterRoleList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}: "ClusterRoleBindingList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}:               "RoleList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}:        "RoleBindingList",
	{Group: "apps", Version: "v1", Resource: "deployments"}:                              "DeploymentList",
	{Group: "apps", Version: "v1", Resource: "daemonsets"}:                               "DaemonSetList",
	{Group: api.Group, Version: "v1beta1", Resource: "systemcomponents"}:                 "SystemComponentList",
	{Group: api.Group, Version: "v1beta1", Resource: "applications"}:                     "ApplicationList",
	{Group: api.Group, Version: "v1beta1", Resource: "volumes"}:                          "VolumeList",
	{Version: "v1", Resource: "persistentvolumeclaims"}:                                  "PersistentVolumeClaimList",
	{Version: "v1", Resource: "persistentvolumes"}:                                       "PersistentVolumeList",
}

// runDiscoveryResources names the classes the commands resolve kinds from.
func runDiscoveryResources() []*metav1.APIResourceList {
	return []*metav1.APIResourceList{
		{
			GroupVersion: api.Group + "/v1beta1",
			APIResources: []metav1.APIResource{
				{Name: "applications", Kind: "Application", Namespaced: true},
				{Name: "systemcomponents", Kind: "SystemComponent", Namespaced: false},
				{Name: "volumes", Kind: "Volume", Namespaced: true},
			},
		},
		{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "namespaces", Kind: "Namespace"},
				{Name: "serviceaccounts", Kind: "ServiceAccount", Namespaced: true},
				{Name: "services", Kind: "Service", Namespaced: true},
				{Name: "persistentvolumeclaims", Kind: "PersistentVolumeClaim", Namespaced: true},
				{Name: "nodes", Kind: "Node"},
			},
		},
		{
			GroupVersion: "apps/v1",
			APIResources: []metav1.APIResource{
				{Name: "deployments", Kind: "Deployment", Namespaced: true},
				{Name: "daemonsets", Kind: "DaemonSet", Namespaced: true},
			},
		},
	}
}

// runDefinitions serves one release definition.
type runDefinitions struct{ items []*unstructured.Unstructured }

// Definitions implements install.DefinitionSource.
func (d runDefinitions) Definitions(context.Context) ([]*unstructured.Unstructured, error) {
	return d.items, nil
}

// releaseDefinition is the object definition the fixture release ships.
func releaseDefinition() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": "applications." + api.Group},
		"spec": map[string]any{
			"group": api.Group,
			"names": map[string]any{"kind": "Application", "plural": "applications", "singular": "application"},
			"scope": "Namespaced",
			"versions": []any{map[string]any{
				"name": "v1beta1", "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object"}},
			}},
		},
	}}
}

// newRunCommand wires the installation command over fake clusters and a real
// account database in a temporary file.
func newRunCommand(t *testing.T) *commandFakes {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	originalHost := hostName
	t.Cleanup(func() { hostName = originalHost })
	hostName = func() (string, error) { return "kos-a", nil }
	fakes := newCommandFakes(t, runDiscoveryResources(), renderedListKinds)
	fakes.command.loadConfig = func(string) (*rest.Config, error) {
		return &rest.Config{Host: "https://kube.example.test:6443", CAData: []byte("authority")}, nil
	}
	fakes.command.awaitCluster = func(context.Context, string, time.Duration) (*rest.Config, error) {
		return &rest.Config{Host: "https://kube.example.test:6443"}, nil
	}
	fakes.command.definitions = func(string) (install.DefinitionSource, error) {
		return runDefinitions{items: []*unstructured.Unstructured{releaseDefinition()}}, nil
	}
	fakes.command.openAccounts = openAccounts

	fakes.kube.Clientset = nil
	fakes.kube.Clientset = kubernetesClients(fakes)
	fakes.dynamic.PrependReactor("create", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if ok && object.GetUID() == "" {
			object.SetUID(types.UID("fixture-" + object.GetKind() + "-" + object.GetName()))
		}
		return false, nil, nil
	})
	fakes.kube.Clientset.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		review.Status.Allowed = true
		return true, review, nil
	})
	fakes.extensions = apiextensionsClients(fakes)

	// The API server reports who this installation writes as (C-15).
	fakes.kube.Clientset.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectReview{Status: authv1.SelfSubjectReviewStatus{
			UserInfo: authv1.UserInfo{Username: "system:serviceaccount:kos-system:kos-installer"},
		}}, nil
	})
	// The node-agent controller observes the rollout the installation asks for.
	fakes.kube.Clientset.PrependReactor("get", "daemonsets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: install.NodeAgentName, Namespace: "kos-system", Generation: 1},
			Status: appsv1.DaemonSetStatus{
				ObservedGeneration:     1,
				DesiredNumberScheduled: 1,
				NumberReady:            1,
			},
		}, nil
	})
	// The API server reports a definition as Established once it serves it.
	fakes.extensions.PrependReactor("create", "customresourcedefinitions", func(action clienttesting.Action) (bool, runtime.Object, error) {
		created := action.(clienttesting.CreateAction).GetObject().(*apiextensionsv1.CustomResourceDefinition)
		if created.UID == "" {
			created.UID = types.UID("fixture-crd-" + created.Name)
		}
		created.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{{
			Type:   apiextensionsv1.Established,
			Status: apiextensionsv1.ConditionTrue,
		}}
		return false, nil, nil
	})
	return fakes
}

// kubernetesClients seeds the node this host is and the namespace the fixture
// application lives in.
func kubernetesClients(fakes *commandFakes) *kubernetesfake.Clientset {
	return kubernetesfake.NewSimpleClientset(
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "kos-a",
				Labels: map[string]string{corev1.LabelHostname: "kos-a"},
			},
		},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: install.CoreDNSConfigMap, Namespace: install.CoreDNSNamespace, UID: "coredns-uid", ResourceVersion: "1"}, Data: map[string]string{install.CoreDNSField: ".:53 {\n    kubernetes cluster.local in-addr.arpa ip6.arpa {\n        pods insecure\n    }\n}\n"}},
	)
}

// seedRunRegistration seeds the run registration an installed release keeps
// before approvals are migrated into it.
func seedRunRegistration(t *testing.T, fakes *commandFakes) {
	t.Helper()
	registration := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      install.ControllerRuntimeConfigMap,
			"namespace": install.DefaultNamespace,
		},
		"data": map[string]any{"controllers": "[]"},
	}}
	_, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace(install.DefaultNamespace).Create(context.Background(), registration, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("seed the run registration: %v", err)
	}
}

// apiextensionsClients seeds an empty definition store.
func apiextensionsClients(fakes *commandFakes) *apiextensionsfake.Clientset {
	return apiextensionsfake.NewSimpleClientset()
}

// TestRunInstall__deliversTheInstallationAndPrintsWhatItLeft pins the command
// entry over fake clusters: the existing-cluster form reaches every step, the
// one-time credential is printed, and the window is reported unmeasured without
// an audit source.
func TestRunInstall__deliversTheInstallationAndPrintsWhatItLeft(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newRunCommand(t)
	database := filepath.Join(t.TempDir(), "kos.db")
	args := []string{
		"--definitions", t.TempDir(),
		"--identity-database", database,
		"--application", "shop",
	}
	code, stdout, stderr := runCommand(t, fakes.command, append([]string{"install"}, args...)...)
	if code != 0 {
		t.Fatalf("install = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "Mode: existing-cluster") || !strings.Contains(stdout, "Install window: unmeasured") {
		t.Fatalf("stdout = %q, want the mode and an unmeasured window", stdout)
	}
	if !strings.Contains(stdout, "First Owner: owner") || !strings.Contains(stdout, "One-time") || !strings.Contains(stdout, "The first sign-in must replace it.") {
		t.Fatalf("stdout = %q, want the first Owner and its one-time credential", stdout)
	}
	if _, err := os.Stat(database); err != nil {
		t.Fatalf("the account database was not created: %v", err)
	}
}

// TestRunInstall__reportsTheWindowItMeasured pins the audit wiring: a command
// pointed at an audit log measures the window and prints the judgment.
func TestRunInstall__reportsTheWindowItMeasured(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newRunCommand(t)
	audit := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(audit, nil, 0o600); err != nil {
		t.Fatalf("write the audit log: %v", err)
	}
	code, stdout, stderr := runCommand(t, fakes.command,
		"install",
		"--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
		"--audit-log", audit,
		"--quiet-window", "1ms")
	if code != 0 {
		t.Fatalf("install = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "Install window: passed") {
		t.Fatalf("stdout = %q, want the measured window", stdout)
	}
}

// TestRunInstall__printsAFailedRunWithoutACredential pins the failure output:
// an injected failure stops at the same step, rolls back, and prints no
// credential; the command exits non-zero.
func TestRunInstall__printsAFailedRunWithoutACredential(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newRunCommand(t)
	code, stdout, stderr := runCommand(t, fakes.command,
		"install",
		"--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
		"--inject", "control-plane=1")
	if code != 1 {
		t.Fatalf("install = %d, stderr %q; want the failure code", code, stderr)
	}
	if !strings.Contains(stdout, "Stopped at: control-plane (rolled back: true)") {
		t.Fatalf("stdout = %q, want the stopped step and the rollback", stdout)
	}
	if strings.Contains(stdout, "One-time") {
		t.Fatalf("stdout = %q, want no credential from a failed run", stdout)
	}
}

// TestRunBootstrap__provisionsThenInstallsTheDeclaredNodes pins the bootstrap
// entry: the provisioning command runs, the joined node count is reported, and
// the installation completes.
func TestRunBootstrap__provisionsThenInstallsTheDeclaredNodes(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newRunCommand(t)
	code, stdout, stderr := runCommand(t, fakes.command,
		"bootstrap",
		"--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
		"--provision-command", "true",
		"--nodes", "1")
	if code != 0 {
		t.Fatalf("bootstrap = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "Mode: bootstrap") || !strings.Contains(stdout, "Nodes: 1") {
		t.Fatalf("stdout = %q, want the bootstrap form and the node count", stdout)
	}
	if !strings.Contains(stdout, "Steps: provision, nodes, preflight") {
		t.Fatalf("stdout = %q, want the provision and node steps first", stdout)
	}
}

// TestRunBootstrap__refusesAProvisioningFailure pins the first bootstrap step:
// a command that cannot bring the run kernel up stops before any cluster call.
func TestRunBootstrap__refusesAProvisioningFailure(t *testing.T) {
	fakes := newRunCommand(t)
	code, _, stderr := runCommand(t, fakes.command,
		"bootstrap",
		"--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
		"--provision-command", "exit 3",
		"--nodes", "1")
	if code != 1 || !strings.Contains(stderr, "provision the run kernel") {
		t.Fatalf("bootstrap = %d, %q; want the provisioning failure", code, stderr)
	}
}

// TestRunInstall__refusesAnInjectionListItCannotParse pins the last setup check
// before a run: a malformed injection list is a usage error.
func TestRunInstall__refusesAnInjectionListItCannotParse(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newRunCommand(t)
	code, _, stderr := runCommand(t, fakes.command,
		"install",
		"--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
		"--inject", "control-plane")
	if code != 2 || !strings.Contains(stderr, "injection") {
		t.Fatalf("install = %d, %q; want the injection usage error", code, stderr)
	}
}

// renderedResource resolves one rendered class by resource name.
func renderedResource(resource string) schema.GroupVersionResource {
	for gvr := range renderedListKinds {
		if gvr.Resource == resource {
			return gvr
		}
	}
	panic("no rendered resource " + resource)
}

// withNodes replaces the fixture's nodes and restores the reactors the command
// reads through.
func withNodes(t *testing.T, fakes *commandFakes, nodes ...*corev1.Node) {
	t.Helper()
	objects := make([]runtime.Object, 0, len(nodes)+1)
	for _, node := range nodes {
		objects = append(objects, node)
	}
	objects = append(objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})
	objects = append(objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: install.CoreDNSConfigMap, Namespace: install.CoreDNSNamespace, UID: "coredns-uid", ResourceVersion: "1"}, Data: map[string]string{install.CoreDNSField: ".:53 {\n    kubernetes cluster.local in-addr.arpa ip6.arpa {\n        pods insecure\n    }\n}\n"}})
	fakes.kube.Clientset = kubernetesfake.NewSimpleClientset(objects...)
	fakes.kube.Clientset.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectReview{Status: authv1.SelfSubjectReviewStatus{
			UserInfo: authv1.UserInfo{Username: "system:serviceaccount:kos-system:kos-installer"},
		}}, nil
	})
	fakes.kube.Clientset.PrependReactor("get", "daemonsets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: install.NodeAgentName, Namespace: "kos-system", Generation: 1},
			Status:     appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 1, NumberReady: 1},
		}, nil
	})
	fakes.kube.Clientset.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		review.Status.Allowed = true
		return true, review, nil
	})
}

// pinOf reads the node the rendered control-plane Deployment is pinned to.
func pinOf(t *testing.T, fakes *commandFakes) string {
	t.Helper()
	deployment, err := fakes.dynamic.Resource(renderedResource("deployments")).Namespace("kos-system").
		Get(context.Background(), install.ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the control-plane deployment: %v", err)
	}
	terms, found, err := unstructured.NestedSlice(deployment.Object,
		"spec", "template", "spec", "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	if err != nil || !found || len(terms) != 1 {
		t.Fatalf("deployment affinity = %v (%v), want one required term", terms, err)
	}
	term, _ := terms[0].(map[string]any)
	fields, _ := term["matchFields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("deployment selector = %v, want one matchField", fields)
	}
	field, _ := fields[0].(map[string]any)
	values, _ := field["values"].([]any)
	if field["key"] != "metadata.name" || len(values) != 1 {
		t.Fatalf("deployment selector = %v, want the node name", field)
	}
	return values[0].(string)
}

// assertNoClusterWrites fails when any API client recorded a write after the
// baseline a case took once it seeded its cluster.
func assertNoClusterWrites(t *testing.T, fakes *commandFakes, since writeBaseline) {
	t.Helper()
	since.assertNothingWritten(t, fakes, "installation")
}

// TestRunInstall__pinsTheControlPlaneToTheNodeItInfers pins ADM-C-70's CLI
// path: with one node reporting this host, the rendered workload is pinned to
// it; an explicit node is honoured; a zero or multiple match is refused with
// exit 2 and no cluster write.
func TestRunInstall__pinsTheControlPlaneToTheNodeItInfers(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	hostName = func() (string, error) { return "kos-a", nil }

	// One node reports the host: the command identifies and pins it.
	fakes := newRunCommand(t)
	withNodes(t, fakes, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kos-a", Labels: map[string]string{corev1.LabelHostname: "kos-a"}}})
	if code, _, stderr := runCommand(t, fakes.command,
		"install", "--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db")); code != 0 {
		t.Fatalf("automatic pin = %d, stderr %q", code, stderr)
	}
	if pin := pinOf(t, fakes); pin != "kos-a" {
		t.Fatalf("deployment pin = %q, want the inferred node", pin)
	}

	// An explicit node the cluster holds is honoured even when it does not
	// report this host.
	explicit := newRunCommand(t)
	withNodes(t, explicit,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kos-a", Labels: map[string]string{corev1.LabelHostname: "some-other-host"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kos-b", Labels: map[string]string{corev1.LabelHostname: "third-host"}}})
	if code, _, stderr := runCommand(t, explicit.command,
		"install", "--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
		"--control-plane-node", "kos-b"); code != 0 {
		t.Fatalf("explicit pin = %d, stderr %q", code, stderr)
	}
	if pin := pinOf(t, explicit); pin != "kos-b" {
		t.Fatalf("deployment pin = %q, want the explicit node", pin)
	}

	// A host no node reports is refused before anything is written.
	zero := newRunCommand(t)
	withNodes(t, zero, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kos-a", Labels: map[string]string{corev1.LabelHostname: "elsewhere"}}})
	beforeZero := baselineOf(zero)
	code, _, stderr := runCommand(t, zero.command,
		"install", "--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"))
	if code != 2 || !strings.Contains(stderr, "--control-plane-node") {
		t.Fatalf("zero match = %d, %q; want exit 2 naming the flag", code, stderr)
	}
	assertNoClusterWrites(t, zero, beforeZero)

	// Two nodes claim the host: the command refuses instead of guessing.
	multi := newRunCommand(t)
	withNodes(t, multi,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kos-a", Labels: map[string]string{corev1.LabelHostname: "kos-a"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kos-b", Labels: map[string]string{corev1.LabelHostname: "kos-a"}}})
	beforeMulti := baselineOf(multi)
	code, _, stderr = runCommand(t, multi.command,
		"install", "--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"))
	if code != 2 || !strings.Contains(stderr, "--control-plane-node") {
		t.Fatalf("multiple match = %d, %q; want exit 2 naming the flag", code, stderr)
	}
	assertNoClusterWrites(t, multi, beforeMulti)
}
