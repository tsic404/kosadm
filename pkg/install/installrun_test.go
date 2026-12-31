package install

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/identity"
)

// fixtureCaller is the API server identity the installation writes as.
const fixtureCaller = "system:serviceaccount:kos-system:kos-installer"

// fixtureOneTimePassword is the credential the fixture account services hand
// out; every surface scan looks for exactly this string.
const fixtureOneTimePassword = "prepared-one-time-secret"

// renderedGVRs are the classes Render writes into a cluster.
var renderedGVRs = map[schema.GroupVersionResource]string{
	{Version: "v1", Resource: "namespaces"}:                                              "NamespaceList",
	{Version: "v1", Resource: "serviceaccounts"}:                                         "ServiceAccountList",
	{Version: "v1", Resource: "services"}:                                                "ServiceList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}:        "ClusterRoleList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}: "ClusterRoleBindingList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}:               "RoleList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}:        "RoleBindingList",
	{Group: "apps", Version: "v1", Resource: "deployments"}:                              "DeploymentList",
	{Group: "apps", Version: "v1", Resource: "daemonsets"}:                               "DaemonSetList",
	{Version: "v1", Resource: "configmaps"}:                                              "ConfigMapList",
	{Version: "v1", Resource: "secrets"}:                                                 "SecretList",
}

// renderedGVR resolves one rendered class by its resource name.
func renderedGVR(resource string) schema.GroupVersionResource {
	for gvr := range renderedGVRs {
		if gvr.Resource == resource {
			return gvr
		}
	}
	panic("no rendered resource " + resource)
}

// classScheme registers one unstructured type per stored class.
func classScheme(listKinds map[schema.GroupVersionResource]string) *runtime.Scheme {
	scheme := runtime.NewScheme()
	register := func(gvk schema.GroupVersionKind) {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	for gvr, listKind := range listKinds {
		register(gvr.GroupVersion().WithKind(strings.TrimSuffix(listKind, "List")))
	}
	for _, kind := range api.Kinds() {
		register(schema.GroupVersionKind{Group: api.Group, Version: "v1beta1", Kind: kind})
	}
	return scheme
}

// preferredDiscovery is the discovery a settling test needs: the resources it
// lists decide which objects the install window waits for.
type preferredDiscovery struct {
	*discoveryfake.FakeDiscovery
	resources []*metav1.APIResourceList
}

// ServerPreferredResources implements discovery.DiscoveryInterface.
func (d preferredDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	return d.resources, nil
}

// fixtureKube lets a test choose what the installation's discovery sees.
type fixtureKube struct {
	*kubernetesfake.Clientset
	discovery discovery.DiscoveryInterfaces
}

// Discovery implements kubernetes.Interface.
func (k fixtureKube) Discovery() discovery.DiscoveryInterfaces { return k.discovery }

// fixtureAccounts answers the existing-cluster form's first-Owner creation.
type fixtureAccounts struct {
	mutex           sync.Mutex
	OneTimePassword string
	calls           int
	err             error
}

// BootstrapOwner implements Accounts.
func (a *fixtureAccounts) BootstrapOwner(_ context.Context, username string) (identity.Bootstrap, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	a.calls++
	if a.err != nil {
		return identity.Bootstrap{}, a.err
	}
	return identity.Bootstrap{Username: username, Created: true, OneTimePassword: a.OneTimePassword}, nil
}

// fixtureExternalAccounts answers the external form's first-Owner preparation
// and its claim window.
type fixtureExternalAccounts struct {
	mutex         sync.Mutex
	username      string
	preparedOwner string
	password      string
	prepareErr    error
	openErr       error
	prepares      int
	opens         int
	openedOwner   string
	openedAt      time.Time
}

// PrepareFirstOwner implements ExternalAccounts.
func (a *fixtureExternalAccounts) PrepareFirstOwner(_ context.Context, username string) (identity.Bootstrap, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	a.prepares++
	if a.prepareErr != nil {
		return identity.Bootstrap{}, a.prepareErr
	}
	owner := a.username
	if owner == "" {
		owner = username
	}
	a.preparedOwner = owner
	return identity.Bootstrap{Username: owner, OneTimePassword: a.password}, nil
}

// OpenBootstrapWindow implements ExternalAccounts.
func (a *fixtureExternalAccounts) OpenBootstrapWindow(context.Context) error {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	a.opens++
	if a.openErr != nil {
		return a.openErr
	}
	// The account service opens the window once and never moves its deadline:
	// a re-install over the retained database leaves the record as it was.
	if a.openedAt.IsZero() {
		a.openedAt = time.Now()
		a.openedOwner = a.preparedOwner
	}
	return nil
}

// windowState reports the claim window the service holds, so a retained-database
// re-install can be judged by the state instead of by call counts.
func (a *fixtureExternalAccounts) windowState() (time.Time, string) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return a.openedAt, a.openedOwner
}

// opened reports how often the claim window was opened.
func (a *fixtureExternalAccounts) opened() int {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return a.opens
}

// fixtureDefinitions serves the release's object definitions.
type fixtureDefinitions struct{ items []*unstructured.Unstructured }

// Definitions implements DefinitionSource.
func (d fixtureDefinitions) Definitions(context.Context) ([]*unstructured.Unstructured, error) {
	return d.items, nil
}

// fixtureAudit is one run's audit answer.
type fixtureAudit struct {
	events []AuditEvent
	err    error
}

// Events implements AuditSource.
func (a fixtureAudit) Events(context.Context, time.Time, time.Time) ([]AuditEvent, error) {
	return a.events, a.err
}

// fixtureProvisioner records the bootstrap provision step.
type fixtureProvisioner struct{ nodes int }

// Provision implements Provisioner.
func (p *fixtureProvisioner) Provision(_ context.Context, nodes int) error {
	p.nodes = nodes
	return nil
}

// fixtureNodes reports the bootstrap's joined nodes.
type fixtureNodes struct{ names []string }

// ReadyNodes implements NodeSource.
func (n fixtureNodes) ReadyNodes(context.Context) ([]string, error) {
	return n.names, nil
}

// installFixture is one installation wired over fake clients.
type installFixture struct {
	objects            []runtime.Object
	listKinds          map[schema.GroupVersionResource]string
	discoveryResources []*metav1.APIResourceList
	accounts           *fixtureAccounts
	external           *fixtureExternalAccounts
	definitions        fixtureDefinitions
	audit              AuditSource
	injections         []Injection
	extensionClasses   []schema.GroupKind
	controlPlane       *Cluster
	noNodeAgent        bool
	nodeAgentTimeout   time.Duration
	settleTimeout      time.Duration
	ready              Ready
	provisioner        *fixtureProvisioner
	nodes              fixtureNodes
	stateRoot          string
	assetTLS           bool
	assetTimeout       time.Duration
	assetPoll          time.Duration

	dynamic    *dynamicfake.FakeDynamicClient
	kube       *fixtureKube
	kubeClient *kubernetesfake.Clientset
	extensions *apiextensionsfake.Clientset
}

// newInstallFixture builds the fakes of one installation.
func newInstallFixture(t *testing.T) *installFixture {
	t.Helper()
	fixture := &installFixture{
		accounts:         &fixtureAccounts{OneTimePassword: fixtureOneTimePassword},
		external:         &fixtureExternalAccounts{password: fixtureOneTimePassword},
		definitions:      fixtureDefinitions{items: []*unstructured.Unstructured{applicationDefinition()}},
		audit:            fixtureAudit{},
		noNodeAgent:      true,
		settleTimeout:    50 * time.Millisecond,
		nodeAgentTimeout: 50 * time.Millisecond,
		nodes:            fixtureNodes{names: []string{"node-a", "node-b", "node-c"}},
		stateRoot:        t.TempDir(),
	}
	fixture.listKinds = map[schema.GroupVersionResource]string{}
	for gvr, listKind := range renderedGVRs {
		fixture.listKinds[gvr] = listKind
	}
	return fixture
}

// newFakeCluster builds one more cluster's clients for the external form.
func newFakeCluster(t *testing.T) *Cluster {
	t.Helper()
	listKinds := map[schema.GroupVersionResource]string{}
	for gvr, listKind := range renderedGVRs {
		listKinds[gvr] = listKind
	}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(classScheme(listKinds), listKinds)
	var uidCounter int64
	dynamicClient.PrependReactor("create", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if ok && object.GetUID() == "" {
			uidCounter++
			object.SetUID(types.UID(fmt.Sprintf("fixture-control-uid-%s-%s-%d", object.GetKind(), object.GetName(), uidCounter)))
		}
		return false, nil, nil
	})
	return &Cluster{
		Dynamic:       dynamicClient,
		Kube:          &fixtureKube{Clientset: kubernetesfake.NewSimpleClientset(), discovery: preferredDiscovery{FakeDiscovery: &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}}}},
		APIExtensions: apiextensionsfake.NewSimpleClientset(),
	}
}

// build wires the installation and its clients.
func (f *installFixture) build(t *testing.T, plan Plan) *Installer {
	t.Helper()
	f.dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(classScheme(f.listKinds), f.listKinds, f.objects...)
	var uidCounter int64
	f.dynamic.PrependReactor("create", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if ok && object.GetUID() == "" {
			uidCounter++
			object.SetUID(types.UID(fmt.Sprintf("fixture-uid-%s-%s-%d", object.GetKind(), object.GetName(), uidCounter)))
		}
		return false, nil, nil
	})
	f.kubeClient = kubernetesfake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: CoreDNSConfigMap, Namespace: CoreDNSNamespace, UID: "coredns-uid", ResourceVersion: "1"}, Data: map[string]string{CoreDNSField: ".:53 {\n    kubernetes cluster.local in-addr.arpa ip6.arpa {\n        pods insecure\n    }\n}\n"}},
	)
	f.kubeClient.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectReview{Status: authv1.SelfSubjectReviewStatus{
			UserInfo: authv1.UserInfo{Username: fixtureCaller},
		}}, nil
	})
	f.kubeClient.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authzv1.SelfSubjectAccessReview).DeepCopy()
		review.Status.Allowed = true
		return true, review, nil
	})
	f.kubeClient.PrependReactor("create", "serviceaccounts", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		return true, &authv1.TokenRequest{Status: authv1.TokenRequestStatus{
			Token:               "managed-cluster-token",
			ExpirationTimestamp: metav1.NewTime(time.Now().Add(24 * time.Hour)),
		}}, nil
	})
	f.kube = &fixtureKube{
		Clientset: f.kubeClient,
		discovery: preferredDiscovery{FakeDiscovery: &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}}, resources: f.discoveryResources},
	}
	f.extensions = apiextensionsfake.NewSimpleClientset()
	f.extensions.PrependReactor("create", "customresourcedefinitions", func(action clienttesting.Action) (bool, runtime.Object, error) {
		// The API server reports a definition as Established once it serves it;
		// mutate the created object and let the tracker store it.
		created := action.(clienttesting.CreateAction).GetObject().(*apiextensionsv1.CustomResourceDefinition)
		if created.UID == "" {
			created.UID = types.UID("fixture-crd-uid-" + created.Name)
		}
		created.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{{
			Type:   apiextensionsv1.Established,
			Status: apiextensionsv1.ConditionTrue,
		}}
		return false, nil, nil
	})
	runner, err := New(Config{
		Plan:                  plan,
		Dynamic:               f.dynamic,
		Kube:                  f.kube,
		APIExtensions:         f.extensions,
		Definitions:           f.definitions,
		Accounts:              f.accounts,
		ExternalAccounts:      f.external,
		ControlPlaneCluster:   f.controlPlane,
		Audit:                 f.audit,
		ExtensionClasses:      f.extensionClasses,
		Injections:            f.injections,
		Ready:                 f.ready,
		Provisioner:           f.provisioner,
		Nodes:                 f.nodes,
		QuietWindow:           10 * time.Millisecond,
		SettleTimeout:         f.settleTimeout,
		NodeAgentTimeout:      f.nodeAgentTimeout,
		NoNodeAgentController: f.noNodeAgent,
		StateRoot:             f.stateRoot,
		AssetTLS:              f.assetTLS,
		AssetReadbackTimeout:  f.assetTimeout,
		AssetReadbackPoll:     f.assetPoll,
	})
	if err != nil {
		t.Fatalf("build the installer: %v", err)
	}
	return runner
}

// objectsOf lists one resource the fixture's dynamic client holds. An empty
// namespace lists every namespace.
func (f *installFixture) objectsOf(t *testing.T, gvr schema.GroupVersionResource, namespace string) []unstructured.Unstructured {
	t.Helper()
	client := f.dynamic.Resource(gvr)
	var lister interface {
		List(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error)
	} = client
	if gvr.Resource != "namespaces" && namespace != "" {
		lister = client.Namespace(namespace)
	}
	list, err := lister.List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list %s: %v", gvr.Resource, err)
	}
	return list.Items
}

// existingPlan is the existing-cluster form every fixture starts from.
func existingPlan() Plan {
	return Plan{Mode: ModeExisting, Namespace: "kos-system", Owner: "admin", Applications: []string{"shop"}}
}

// externalPlan is the external-control-plane form.
func externalPlan() Plan {
	return Plan{
		Mode:         ModeExternal,
		Namespace:    "kos-system",
		Owner:        "admin",
		Applications: []string{"shop"},
		Managed: ManagedEndpoint{
			Server:    "https://managed.example.test:6443",
			Authority: []byte("managed-authority"),
		},
	}
}

// applicationDefinition is the object definition every fixture release ships.
func applicationDefinition() *unstructured.Unstructured {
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

// TestInstall__existingClusterDeliversNamespaceDefinitionsControlPlaneAndCredential
// pins the install steps of the existing-cluster form: the namespace, the
// definitions, the rendered permissions, the node agent, the control plane and
// its service, then the first Owner and its one-time password.
func TestInstall__existingClusterDeliversNamespaceDefinitionsControlPlaneAndCredential(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	result, err := fixture.build(t, plan).Install(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !result.Completed || result.StoppedAt != "" {
		t.Fatalf("result = %+v, want a completed run", result)
	}
	wantSteps := []string{StepPreflight, StepNamespace, StepDefinitions, StepPermissions, StepNodeAgent, StepControlPlane, StepReadGrant, StepFirstOwner}
	if strings.Join(result.Steps, ",") != strings.Join(wantSteps, ",") {
		t.Fatalf("steps = %v, want %v", result.Steps, wantSteps)
	}
	if result.Owner != "admin" || result.OneTimePassword != fixtureOneTimePassword {
		t.Fatalf("result owner and one-time credential = %q, want the first Owner and its credential", result.Owner)
	}
	if len(fixture.objectsOf(t, renderedGVR("namespaces"), "")) == 0 {
		t.Fatal("the installation's namespace was not delivered")
	}
	if len(fixture.objectsOf(t, renderedGVR("serviceaccounts"), "kos-system")) == 0 {
		t.Fatal("the control-plane service account was not delivered")
	}
	if len(fixture.objectsOf(t, renderedGVR("clusterroles"), "")) == 0 {
		t.Fatal("the rendered cluster role was not delivered")
	}
	if len(fixture.objectsOf(t, renderedGVR("daemonsets"), "kos-system")) == 0 {
		t.Fatal("the node agent was not delivered")
	}
	if len(fixture.objectsOf(t, renderedGVR("deployments"), "kos-system")) == 0 {
		t.Fatal("the control plane was not delivered")
	}
	if len(fixture.objectsOf(t, renderedGVR("services"), "kos-system")) == 0 {
		t.Fatal("the control-plane service was not delivered")
	}
	if definitions, err := fixture.extensions.ApiextensionsV1().CustomResourceDefinitions().List(context.Background(), metav1.ListOptions{}); err != nil || len(definitions.Items) == 0 {
		t.Fatalf("object definitions = %d (%v), want the release's definition", len(definitions.Items), err)
	}
}

// TestInstall__cleanClusterWindowPassesAndDeliversTheCredential pins the C-15
// observation: a run whose audit recorded no unwelcome write measures and
// passes the window, and the first Owner's credential is delivered.
func TestInstall__cleanClusterWindowPassesAndDeliversTheCredential(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	result, err := fixture.build(t, plan).Install(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !result.Window.Measured || !result.Window.Passed {
		t.Fatalf("window = %+v, want a measured and passed window", result.Window)
	}
	if result.OneTimePassword != fixtureOneTimePassword {
		t.Fatalf("one-time credential = %q, want the first Owner's credential", result.OneTimePassword)
	}
	if result.OwnerClaim.URL != "" {
		t.Fatalf("owner claim = %+v, want none for the existing-cluster form", result.OwnerClaim)
	}
}

// widgetObject builds one extension instance with the given reconcile state.
func widgetObject(name string, reconciled bool) *unstructured.Unstructured {
	status := "True"
	if !reconciled {
		status = "False"
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "widgets.example.test/v1",
		"kind":       "Widget",
		"metadata":   map[string]any{"name": name, "namespace": "shop"},
		"status": map[string]any{"conditions": []any{map[string]any{
			"type": "Reconciled", "status": status,
		}}},
	}}
}

// widgetsInTheWindow makes the window wait for one installed extension class.
func widgetsInTheWindow(fixture *installFixture, widget *unstructured.Unstructured) {
	gvr := schema.GroupVersionResource{Group: "widgets.example.test", Version: "v1", Resource: "widgets"}
	fixture.listKinds[gvr] = "WidgetList"
	fixture.extensionClasses = []schema.GroupKind{{Group: "widgets.example.test", Kind: "Widget"}}
	fixture.discoveryResources = []*metav1.APIResourceList{{
		GroupVersion: "widgets.example.test/v1",
		APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: []string{"list"}}},
	}}
	fixture.objects = append(fixture.objects, widget)
}

// TestInstall__volumeAndExtensionWindowPasses pins the positive extension case
// (TC-21): a run that installs an application with a volume and an extension
// whose instances reconciled passes the window.
func TestInstall__volumeAndExtensionWindowPasses(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	widgetsInTheWindow(fixture, widgetObject("shop-widget", true))
	result, err := fixture.build(t, plan).Install(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !result.Completed {
		t.Fatalf("result = %+v, want a completed run", result)
	}
	if !result.Window.Measured || !result.Window.Passed {
		t.Fatalf("window = %+v, want the extension class whitelisted and the window passed", result.Window)
	}
}

// TestInstall__unreconciledExtensionBlocksTheWindowAndNamesIt pins the negative
// extension case (TC-21): an instance the kernel has not reconciled keeps the
// window open, and the failure names the class and its Reconciled state.
func TestInstall__unreconciledExtensionBlocksTheWindowAndNamesIt(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	fixture.settleTimeout = 30 * time.Millisecond
	widgetsInTheWindow(fixture, widgetObject("shop-widget", false))
	result, err := fixture.build(t, plan).Install(context.Background())
	if err == nil {
		t.Fatalf("install succeeded with an unreconciled extension: %+v", result)
	}
	if !strings.Contains(err.Error(), "Widget") || !strings.Contains(err.Error(), "Reconciled=False") {
		t.Fatalf("error = %v, want the extension class and its Reconciled state named", err)
	}
	if result.Completed {
		t.Fatalf("result = %+v, want the run reported as incomplete", result)
	}
}

// TestInstall__missingApplicationNamespaceStopsAtPreflightWithoutWriting pins
// C-54: installation never creates a namespace an application declared, and the
// refusal happens before anything is written.
func TestInstall__missingApplicationNamespaceStopsAtPreflightWithoutWriting(t *testing.T) {
	plan := existingPlan()
	plan.Applications = []string{"missing"}
	fixture := newInstallFixture(t)
	result, err := fixture.build(t, plan).Install(context.Background())
	if err == nil {
		t.Fatalf("install succeeded with a missing application namespace: %+v", result)
	}
	if !strings.Contains(err.Error(), `"missing"`) {
		t.Fatalf("error = %v, want the missing namespace named", err)
	}
	if result.StoppedAt != StepPreflight || !result.RolledBack {
		t.Fatalf("result = %+v, want a stopped preflight and a clean rollback", result)
	}
	if len(result.Steps) != 0 {
		t.Fatalf("steps = %v, want none before the refusal", result.Steps)
	}
	for gvr := range renderedGVRs {
		if items := fixture.objectsOf(t, gvr, ""); len(items) != 0 {
			t.Fatalf("%s = %d objects, want nothing written before preflight passed", gvr.Resource, len(items))
		}
	}
}

// TestInstall__injectedFailureStopsTwiceAtTheSameStep pins C-58: the injection
// list is part of the installation, so two runs stop at the same step.
func TestInstall__injectedFailureStopsTwiceAtTheSameStep(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	fixture.injections = []Injection{{Point: StepControlPlane, Hit: 1}}
	runner := fixture.build(t, plan)
	first, firstErr := runner.Install(context.Background())
	firstSteps := append([]string{}, first.Steps...)
	second, secondErr := runner.Install(context.Background())
	if firstErr == nil || secondErr == nil {
		t.Fatalf("injected runs returned %v / %v, want both to fail", firstErr, secondErr)
	}
	if first.StoppedAt != StepControlPlane || second.StoppedAt != StepControlPlane {
		t.Fatalf("stopped at %q / %q, want both at %q", first.StoppedAt, second.StoppedAt, StepControlPlane)
	}
	if strings.Join(firstSteps, ",") != strings.Join(second.Steps, ",") {
		t.Fatalf("first run steps %v, second %v; want the same steps", firstSteps, second.Steps)
	}
	if !first.RolledBack || !second.RolledBack {
		t.Fatalf("rolled back = %t / %t, want both runs complete", first.RolledBack, second.RolledBack)
	}
}

// TestInstall__injectedFailureRollsBackEveryCreatedObject pins C-58: a failure
// after every step ran removes what this run created, in both clusters.
func TestInstall__injectedFailureRollsBackEveryCreatedObject(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	fixture.injections = []Injection{{Point: StepFirstOwner, Hit: 1}}
	result, err := fixture.build(t, plan).Install(context.Background())
	if err == nil {
		t.Fatalf("the injected run succeeded: %+v", result)
	}
	if !result.RolledBack || result.Completed {
		t.Fatalf("result = %+v, want a rolled-back incomplete run", result)
	}
	// The fixture's kube client holds no namespace of its own, so the
	// installation's namespace object is the one deletion the split fake
	// trackers cannot mirror; every other created class must be gone.
	for gvr := range renderedGVRs {
		if gvr.Resource == "namespaces" {
			continue
		}
		if items := fixture.objectsOf(t, gvr, ""); len(items) != 0 {
			t.Fatalf("%s = %d objects after rollback, want none", gvr.Resource, len(items))
		}
	}
	if definitions, err := fixture.extensions.ApiextensionsV1().CustomResourceDefinitions().List(context.Background(), metav1.ListOptions{}); err != nil || len(definitions.Items) != 0 {
		t.Fatalf("object definitions = %d (%v), want none after rollback", len(definitions.Items), err)
	}
}

// TestInstallExternal__freshDatabaseOpensTheWindow pins C-68: a completed
// external installation prepares the first Owner without a credential and opens
// the claim window exactly once.
func TestInstallExternal__freshDatabaseOpensTheWindow(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	runner := fixture.build(t, plan)
	result, err := runner.InstallExternal(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !result.Completed {
		t.Fatalf("result = %+v, want a completed run", result)
	}
	if fixture.external.opened() != 1 {
		t.Fatalf("claim window opened %d times, want once", fixture.external.opened())
	}
	if result.OwnerClaim.URL != runner.Plan().Address+identity.BootstrapOwnerPath {
		t.Fatalf("owner claim = %+v, want the claim endpoint", result.OwnerClaim)
	}
	if result.OneTimePassword != "" {
		t.Fatalf("one-time credential = %q, want none in the external form", result.OneTimePassword)
	}
}

// TestInstallExternal__keptDatabaseReusesTheFirstOwnerWithoutANewWindow pins
// the retained-database half of TC-129 as far as the run can observe it: the
// prepared Owner is reused and the run asks for the claim window once, which
// the account service answers without moving an existing deadline.
func TestInstallExternal__keptDatabaseReusesTheFirstOwnerWithoutANewWindow(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	runner := fixture.build(t, plan)
	first, err := runner.InstallExternal(context.Background())
	if err != nil {
		t.Fatalf("first install: %v", err)
	}
	openedAt, openedOwner := fixture.external.windowState()
	if openedAt.IsZero() || openedOwner != "admin" {
		t.Fatalf("claim window = %s by %q, want it opened for the first Owner", openedAt, openedOwner)
	}

	// The database is retained: the second run reuses the Owner and the
	// service answers the open request without moving the window it already
	// holds. The assertion is the stored window state, not the call count.
	second, err := runner.InstallExternal(context.Background())
	if err != nil {
		t.Fatalf("second install: %v", err)
	}
	againOpenedAt, againOpenedOwner := fixture.external.windowState()
	if !againOpenedAt.Equal(openedAt) || againOpenedOwner != openedOwner {
		t.Fatalf("re-install moved the claim window from %s by %q to %s by %q", openedAt, openedOwner, againOpenedAt, againOpenedOwner)
	}
	for name, result := range map[string]Result{"first": first, "second": second} {
		if !result.Completed || result.Owner != "admin" || result.OneTimePassword != "" {
			t.Fatalf("%s run = %+v, want the retained Owner and no credential", name, result)
		}
	}
}

// TestInstallExternal__printsTheClaimInstructionInsteadOfTheCredential pins
// C-68: the external form prints where to claim the first Owner's credential,
// never the credential itself.
func TestInstallExternal__printsTheClaimInstructionInsteadOfTheCredential(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	runner := fixture.build(t, plan)
	result, err := runner.InstallExternal(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if result.OneTimePassword != "" {
		t.Fatalf("one-time credential = %q, want none", result.OneTimePassword)
	}
	if !strings.Contains(result.OwnerClaim.URL, identity.BootstrapOwnerPath) || result.OwnerClaim.Instruction == "" {
		t.Fatalf("owner claim = %+v, want the endpoint and the instruction", result.OwnerClaim)
	}
	if strings.Contains(mustJSON(t, result), fixtureOneTimePassword) {
		t.Fatal("the install result carries the prepared credential")
	}
}

// TestInstallExternal__neverWritesTheCredentialToAnyInstallSurface pins
// ADM-AC-63's kosadm half: an account service that hands out a real one-time
// credential is not what the installation prints, stores or leaves behind.
func TestInstallExternal__neverWritesTheCredentialToAnyInstallSurface(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	runner := fixture.build(t, plan)
	result, err := runner.InstallExternal(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if strings.Contains(mustJSON(t, result), fixtureOneTimePassword) {
		t.Fatal("the install result carries the prepared credential")
	}
	for gvr := range renderedGVRs {
		for _, object := range fixture.objectsOf(t, gvr, "") {
			if strings.Contains(mustJSON(t, object.Object), fixtureOneTimePassword) {
				t.Fatalf("%s %s carries the credential", gvr.Resource, object.GetName())
			}
		}
	}
	control := fixture.controlPlane
	secrets, err := control.Kube.CoreV1().Secrets("").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("read the control-plane secrets: %v", err)
	}
	for _, secret := range secrets.Items {
		if strings.Contains(stringData(secret.Data), fixtureOneTimePassword) {
			t.Fatalf("secret %s carries the credential", secret.Name)
		}
	}
	// The control-plane cluster holds the workload, its service and the
	// credential Secret; every object it lists is a scanned surface.
	for gvr := range renderedGVRs {
		list, err := control.Dynamic.Resource(gvr).Namespace(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatalf("read %s from the control-plane cluster: %v", gvr.Resource, err)
		}
		for _, object := range list.Items {
			if strings.Contains(mustJSON(t, object.Object), fixtureOneTimePassword) {
				t.Fatalf("%s %s carries the credential", gvr.Resource, object.GetName())
			}
		}
	}
}

// TestInstallExternal__failedRunRollsBackAndLeavesNoWindow pins C-68's failure
// half: a run that did not finish opens no claim window and points at none.
func TestInstallExternal__failedRunRollsBackAndLeavesNoWindow(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	fixture.settleTimeout = 30 * time.Millisecond
	// The Owner is prepared in its step; the window is opened only after the
	// settle wait, so an extension that never reconciles fails the run at the
	// point the old case observed: Owner present, no claim window, rollback.
	widgetsInTheWindow(fixture, widgetObject("shop-widget", false))
	result, err := fixture.build(t, plan).InstallExternal(context.Background())
	if err == nil {
		t.Fatalf("the run with an unreconciled extension succeeded: %+v", result)
	}
	if fixture.external.prepares != 1 {
		t.Fatalf("prepared %d owners, want the first Owner before the settle wait failed", fixture.external.prepares)
	}
	if openedAt, _ := fixture.external.windowState(); !openedAt.IsZero() || fixture.external.opened() != 0 {
		t.Fatalf("claim window opened %d times at %s, want none after a failed run", fixture.external.opened(), openedAt)
	}
	if result.Owner == "" {
		t.Fatalf("result = %+v, want the prepared Owner reported", result)
	}
	if result.OwnerClaim.URL != "" || !result.RolledBack || result.Completed {
		t.Fatalf("result = %+v, want a rolled-back run with no claim instruction", result)
	}
}

// TestInstallExternal__keepsTheControlPlaneOutOfTheManagedCluster pins TC-94:
// the managed cluster receives the definitions, the identity and the node
// agent, while the workload, its service and the credential live in the
// control-plane cluster.
func TestInstallExternal__keepsTheControlPlaneOutOfTheManagedCluster(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	controlPlane := newFakeCluster(t)
	fixture.controlPlane = controlPlane
	result, err := fixture.build(t, plan).InstallExternal(context.Background())
	if err != nil || !result.Completed {
		t.Fatalf("install = %+v, %v", result, err)
	}
	if items := fixture.objectsOf(t, renderedGVR("deployments"), ""); len(items) != 0 {
		t.Fatalf("managed cluster holds %d Deployments, want none", len(items))
	}
	if items := fixture.objectsOf(t, renderedGVR("services"), ""); len(items) != 0 {
		t.Fatalf("managed cluster holds %d Services, want none", len(items))
	}
	controlDynamic := controlPlane.Dynamic
	deployments, err := controlDynamic.Resource(renderedGVR("deployments")).Namespace("kos-system").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(deployments.Items) == 0 {
		t.Fatalf("control-plane cluster deployments = %d (%v), want the workload", len(deployments.Items), err)
	}
	services, err := controlDynamic.Resource(renderedGVR("services")).Namespace("kos-system").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(services.Items) == 0 {
		t.Fatalf("control-plane cluster services = %d (%v), want the service", len(services.Items), err)
	}
	if _, err := controlPlane.Kube.CoreV1().Secrets("kos-system").Get(context.Background(), ManagedCredentialSecret, metav1.GetOptions{}); err != nil {
		t.Fatalf("control-plane credential: %v", err)
	}
	if items := fixture.objectsOf(t, renderedGVR("daemonsets"), "kos-system"); len(items) == 0 {
		t.Fatal("the managed cluster holds no node agent")
	}
	if items := fixture.objectsOf(t, renderedGVR("clusterroles"), ""); len(items) == 0 {
		t.Fatal("the managed cluster holds no rendered permissions")
	}
}

// TestBootstrap__reportsTheDeclaredNodesAndTheCommitment pins C-54's bootstrap
// form: the provision and node steps run first, and the result reports the
// declared node count and a ready control plane.
func TestBootstrap__reportsTheDeclaredNodesAndTheCommitment(t *testing.T) {
	plan := Plan{Mode: ModeBootstrap, Namespace: "kos-system", Owner: "admin", Nodes: 3, Applications: []string{"shop"}}
	fixture := newInstallFixture(t)
	fixture.provisioner = &fixtureProvisioner{}
	fixture.ready = func(context.Context) error { return nil }
	result, err := fixture.build(t, plan).Bootstrap(context.Background())
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if !result.Completed || result.Nodes != 3 || !result.ControlPlaneReady {
		t.Fatalf("result = %+v, want three nodes and a ready control plane", result)
	}
	if len(result.Steps) < 2 || result.Steps[0] != StepProvision || result.Steps[1] != StepNodes {
		t.Fatalf("steps = %v, want the provision and node steps first", result.Steps)
	}
	if fixture.provisioner.nodes != 3 {
		t.Fatalf("provisioned %d nodes, want 3", fixture.provisioner.nodes)
	}
}

// mustJSON serialises one value for a surface scan.
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode value: %v", err)
	}
	return string(encoded)
}

// stringData reads every secret value as one string for a surface scan.
func stringData(data map[string][]byte) string {
	builder := strings.Builder{}
	for _, value := range data {
		builder.Write(value)
	}
	return builder.String()
}
