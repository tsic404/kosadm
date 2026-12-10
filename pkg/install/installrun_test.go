package install

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/identity"
)

// installCaller is the identity the fake API server reports for this run, so
// the invariant judges the installation's own writes (C-15).
const installCaller = "system:serviceaccount:kos-system:kos-installer"

// emptyDefinitions is a release with no object definitions: the unit run
// exercises the installation steps without the CRD establishment wait, which
// the integration case owns.
type emptyDefinitions struct{}

// Definitions implements DefinitionSource.
func (emptyDefinitions) Definitions(context.Context) ([]*unstructured.Unstructured, error) {
	return nil, nil
}

// runAccounts records the first-Owner calls of one run and returns a one-time password.
type runAccounts struct {
	username string
	oneTime  string
	created  bool
	opened   bool
}

// BootstrapOwner implements Accounts.
func (a *runAccounts) BootstrapOwner(context.Context, string) (identity.Bootstrap, error) {
	return identity.Bootstrap{Created: a.created, Username: a.username, OneTimePassword: a.oneTime}, nil
}

// PrepareFirstOwner implements ExternalAccounts.
func (a *runAccounts) PrepareFirstOwner(context.Context, string) (identity.Bootstrap, error) {
	return identity.Bootstrap{Created: a.created, Username: a.username}, nil
}

// OpenBootstrapWindow implements ExternalAccounts.
func (a *runAccounts) OpenBootstrapWindow(context.Context) error {
	a.opened = true
	return nil
}

// fixedSnapshots answers the two install observation points.
type fixedSnapshots struct {
	calls int
	at    time.Time
}

// Take implements SnapshotSource.
func (s *fixedSnapshots) Take(context.Context) (*Snapshot, error) {
	s.calls++
	return &Snapshot{At: s.at, Objects: map[ObjectKey]ObjectState{}}, nil
}

// sequenceAudit answers the audit calls of one run in order; the last answer
// repeats, so the quiet wait and the final judgment can see different writes.
type sequenceAudit struct {
	calls  int
	events [][]AuditEvent
}

// Events implements AuditSource.
func (a *sequenceAudit) Events(context.Context, time.Time, time.Time) ([]AuditEvent, error) {
	index := a.calls
	a.calls++
	if len(a.events) == 0 {
		return nil, nil
	}
	if index >= len(a.events) {
		index = len(a.events) - 1
	}
	return a.events[index], nil
}

// installWorld carries the fakes one unit installation writes through.
type installWorld struct {
	kube       *k8sfake.Clientset
	dynamic    *dynamicfake.FakeDynamicClient
	extensions *apiextensionsfake.Clientset
	accounts   *runAccounts
	audit      *sequenceAudit
	snapshots  *fixedSnapshots
}

// newInstallWorld builds one hermetic installation. configure runs after the
// defaults so a case can change the plan or the observations.
func newInstallWorld(t *testing.T, configure func(*Config)) (Config, *installWorld) {
	t.Helper()
	kube := k8sfake.NewSimpleClientset()
	kube.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectReview{Status: authv1.SelfSubjectReviewStatus{
			UserInfo: authv1.UserInfo{Username: installCaller},
		}}, nil
	})
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{})
	// The installer creates its namespace through the dynamic client and the
	// rollback deletes it through the typed one. One API server backs both in a
	// real cluster, so bridge the create into the typed tracker.
	dynamic.PrependReactor("create", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if !ok {
			return false, nil, nil
		}
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: object.GetName(), Labels: object.GetLabels()}}
		if _, err := kube.CoreV1().Namespaces().Create(context.Background(), namespace, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return true, nil, err
		}
		return true, object, nil
	})
	world := &installWorld{
		kube:       kube,
		dynamic:    dynamic,
		extensions: apiextensionsfake.NewSimpleClientset(),
		accounts:   &runAccounts{username: "owner", oneTime: "one-time-password", created: true},
		audit:      &sequenceAudit{},
		snapshots:  &fixedSnapshots{at: time.Now()},
	}
	config := Config{
		Plan: Plan{
			Mode:      ModeExisting,
			Namespace: DefaultNamespace,
			Owner:     "owner",
		},
		Dynamic:               dynamic,
		Kube:                  kube,
		APIExtensions:         world.extensions,
		Definitions:           emptyDefinitions{},
		Accounts:              world.accounts,
		Audit:                 world.audit,
		Snapshotter:           world.snapshots,
		QuietWindow:           10 * time.Millisecond,
		SettleTimeout:         10 * time.Millisecond,
		NoNodeAgentController: true,
	}
	if configure != nil {
		configure(&config)
	}
	return config, world
}

// getDynamic reads one object the installation writes through the dynamic
func getDynamic(t *testing.T, client *dynamicfake.FakeDynamicClient, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	t.Helper()
	resource := client.Resource(gvr)
	var reader dynamic.ResourceInterface = resource
	if namespace != "" {
		reader = resource.Namespace(namespace)
	}
	return reader.Get(context.Background(), name, metav1.GetOptions{})
}

// TestInstall__existingClusterDeliversTheNamespaceDefinitionsControlPlaneAndCredential
// pins the existing-cluster completion: the namespace, the rendered control
// plane and node agent exist, the first Owner and its one-time password are
// delivered, and the window is measured as passed (ADM-AC-70, ADM-TC-131).
func TestInstall__existingClusterDeliversTheNamespaceDefinitionsControlPlaneAndCredential(t *testing.T) {
	config, world := newInstallWorld(t, nil)
	runner, err := New(config)
	if err != nil {
		t.Fatalf("build the installation: %v", err)
	}
	result, err := runner.Install(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !result.Completed || result.StoppedAt != "" {
		t.Fatalf("result = %+v, want a completed run", result)
	}
	if !result.Window.Measured || !result.Window.Passed || len(result.Window.Violations) != 0 {
		t.Fatalf("window = %+v, want a measured pass", result.Window)
	}
	if result.Owner != "owner" || result.OneTimePassword != "one-time-password" {
		t.Fatalf("result = %+v, want the first Owner and its credential", result)
	}
	if result.Steps[0] != StepPreflight || result.Steps[len(result.Steps)-1] != StepFirstOwner {
		t.Fatalf("steps = %v, want preflight first and the first Owner last", result.Steps)
	}

	if _, err := world.kube.CoreV1().Namespaces().Get(context.Background(), DefaultNamespace, metav1.GetOptions{}); err != nil {
		t.Fatalf("the installation left no namespace: %v", err)
	}
	checks := []struct {
		gvr       schema.GroupVersionResource
		namespace string
		name      string
	}{
		{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, DefaultNamespace, ControlPlaneName},
		{schema.GroupVersionResource{Version: "v1", Resource: "services"}, DefaultNamespace, ControlPlaneName},
		{schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}, DefaultNamespace, ControlPlaneServiceAccount},
		{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}, DefaultNamespace, NodeAgentName},
		{schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}, "", ControlPlaneName},
	}
	for _, check := range checks {
		if _, err := getDynamic(t, world.dynamic, check.gvr, check.namespace, check.name); err != nil {
			t.Fatalf("the installation delivered no %s %s: %v", check.gvr.Resource, check.name, err)
		}
	}
	if !world.accounts.created {
		t.Fatal("the installation did not create the first Owner")
	}
}

// TestInstall__missingApplicationNamespaceStopsAtPreflightWithoutWriting pins
// the namespace precondition: a declared namespace the cluster does not hold
// rejects the run at preflight, names it, and writes nothing (ADM-AC-70,
// ADM-TC-132).
func TestInstall__missingApplicationNamespaceStopsAtPreflightWithoutWriting(t *testing.T) {
	const missing = "tenant-missing"
	config, world := newInstallWorld(t, func(config *Config) {
		config.Plan.Applications = []string{missing}
	})
	runner, err := New(config)
	if err != nil {
		t.Fatalf("build the installation: %v", err)
	}
	result, err := runner.Install(context.Background())
	if err == nil {
		t.Fatal("the installation accepted a namespace the cluster does not hold")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("install error = %v, want it to name %q", err, missing)
	}
	if result.StoppedAt != StepPreflight {
		t.Fatalf("stopped at %q, want the preflight step", result.StoppedAt)
	}
	if _, err := world.kube.CoreV1().Namespaces().Get(context.Background(), DefaultNamespace, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the refused installation created its own namespace: %v", err)
	}
	if len(result.Steps) != 0 {
		t.Fatalf("steps = %v, want none before the refusal", result.Steps)
	}
}

// TestInstall__injectedFailureStopsTwiceAtTheSameStep pins C-58: the same
// injection list stops two runs at the same step, and each run starts over
// from the same list.
func TestInstall__injectedFailureStopsTwiceAtTheSameStep(t *testing.T) {
	config, _ := newInstallWorld(t, func(config *Config) {
		config.Injections = []Injection{{Point: StepControlPlane, Hit: 1}}
	})
	runner, err := New(config)
	if err != nil {
		t.Fatalf("build the installation: %v", err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		result, err := runner.Install(context.Background())
		if err == nil {
			t.Fatalf("attempt %d installed despite the injection", attempt)
		}
		var injected *InjectedFailure
		if !errors.As(err, &injected) || injected.Point != StepControlPlane {
			t.Fatalf("attempt %d failed with %v, want the control-plane injection", attempt, err)
		}
		if result.StoppedAt != StepControlPlane {
			t.Fatalf("attempt %d stopped at %q, want %q", attempt, result.StoppedAt, StepControlPlane)
		}
	}
}

// TestInstall__injectedFailureRollsBackEveryCreatedObject pins ADM-AC-10: the
// failed run removes the namespace and every object it created, and reports
// the rollback as done.
func TestInstall__injectedFailureRollsBackEveryCreatedObject(t *testing.T) {
	config, world := newInstallWorld(t, func(config *Config) {
		config.Injections = []Injection{{Point: StepControlPlane, Hit: 1}}
	})
	runner, err := New(config)
	if err != nil {
		t.Fatalf("build the installation: %v", err)
	}
	result, err := runner.Install(context.Background())
	if err == nil {
		t.Fatal("the injected run installed")
	}
	if !result.RolledBack {
		t.Fatalf("result = %+v, want a completed rollback", result)
	}
	if _, err := world.kube.CoreV1().Namespaces().Get(context.Background(), DefaultNamespace, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the install namespace survived the rollback: %v", err)
	}
	removed := []struct {
		gvr       schema.GroupVersionResource
		namespace string
		name      string
	}{
		{schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}, "", ControlPlaneName},
		{schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}, "", ControlPlaneName},
		{schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}, DefaultNamespace, ControlPlaneServiceAccount},
		{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}, DefaultNamespace, NodeAgentName},
		{schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}, "", NodeAgentName},
	}
	for _, check := range removed {
		if _, err := getDynamic(t, world.dynamic, check.gvr, check.namespace, check.name); !apierrors.IsNotFound(err) {
			t.Fatalf("%s %s survived the rollback: %v", check.gvr.Resource, check.name, err)
		}
	}
}

// TestInstall__windowPassesWhenOnlyKOSSubjectsWrite keeps the measured pass on
// a run whose subjects wrote nothing outside the whitelist.
func TestInstall__windowPassesWhenOnlyKOSSubjectsWrite(t *testing.T) {
	config, _ := newInstallWorld(t, nil)
	runner, err := New(config)
	if err != nil {
		t.Fatalf("build the installation: %v", err)
	}
	result, err := runner.Install(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !result.Window.Measured || !result.Window.Passed {
		t.Fatalf("window = %+v, want a measured pass", result.Window)
	}
}

// TestInstall__windowFailsNamingTheObjectAndRequester pins the negative
// judgment: a write by the installation's own identity to an unlabelled
// kube-system object fails the window and names both the object and the
// requester (ADM-AC-9, KOSD-C-15).
func TestInstall__windowFailsNamingTheObjectAndRequester(t *testing.T) {
	config, _ := newInstallWorld(t, func(config *Config) {
		config.Audit = &sequenceAudit{events: [][]AuditEvent{
			nil,
			{{
				Verb: "create",
				User: installCaller,
				At:   time.Now(),
				Object: v1beta1.ObjectRef{
					Version: "v1", Kind: "ConfigMap", Namespace: "kube-system", Name: "probe",
				},
			}},
		}}
	})
	runner, err := New(config)
	if err != nil {
		t.Fatalf("build the installation: %v", err)
	}
	result, err := runner.Install(context.Background())
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !result.Window.Measured {
		t.Fatalf("window = %+v, want a measured window", result.Window)
	}
	if result.Window.Passed {
		t.Fatal("the installer's unlabelled write passed the window")
	}
	if len(result.Window.Violations) != 1 {
		t.Fatalf("violations = %+v, want the one write", result.Window.Violations)
	}
	violation := result.Window.Violations[0]
	if violation.Object.Name != "probe" || violation.Object.Namespace != "kube-system" {
		t.Fatalf("violation = %+v, want kube-system/probe", violation)
	}
	if violation.Requester != installCaller || violation.Verb != "create" {
		t.Fatalf("violation = %+v, want the create by %q", violation, installCaller)
	}
}

// bootstrapProvisioner reports a provisioned run kernel.
type bootstrapProvisioner struct {
	nodes int
}

// Provision implements Provisioner.
func (p *bootstrapProvisioner) Provision(context.Context, int) error { return nil }

// bootstrapNodes reports the declared nodes as joined.
type bootstrapNodes struct {
	nodes []string
}

// ReadyNodes implements NodeSource.
func (n bootstrapNodes) ReadyNodes(context.Context) ([]string, error) { return n.nodes, nil }

// TestBootstrap__reportsTheDeclaredNodesAndTheCommitment pins the bootstrap
// form: the declared node count is observed, the run completes, and the
// commitment promises one replica without automatic migration (ADM-AC-45,
// ADM-TC-90, ADM-TC-93).
func TestBootstrap__reportsTheDeclaredNodesAndTheCommitment(t *testing.T) {
	provisioner := &bootstrapProvisioner{}
	nodes := bootstrapNodes{nodes: []string{"node-a", "node-b", "node-c"}}
	config, _ := newInstallWorld(t, func(config *Config) {
		config.Plan.Mode = ModeBootstrap
		config.Plan.Nodes = 3
		config.Provisioner = provisioner
		config.Nodes = nodes
		config.NodeTimeout = time.Second
	})
	runner, err := New(config)
	if err != nil {
		t.Fatalf("build the bootstrap installation: %v", err)
	}
	result, err := runner.Bootstrap(context.Background())
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if !result.Completed {
		t.Fatalf("result = %+v, want a completed bootstrap", result)
	}
	if result.Nodes != 3 {
		t.Fatalf("nodes = %d, want the declared three", result.Nodes)
	}
	commitment := runner.Plan().Commitment()
	if commitment.Replicas != 1 || commitment.AutomaticMigration {
		t.Fatalf("commitment = %+v, want one replica without automatic migration", commitment)
	}
	if !strings.Contains(commitment.Notice, "3") {
		t.Fatalf("notice = %q, want it to name the declared node count", commitment.Notice)
	}
}
