package install

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// failingArtifacts is an artifact source that cannot read a package.
type failingArtifacts struct{}

// Fetch implements extension.ArtifactSource.
func (failingArtifacts) Fetch(context.Context, string) ([]byte, error) {
	return nil, errors.New("package store unavailable")
}

// TestInstaller__refusesAFormItWasNotBuiltFor pins the three entry points: each
// runs only the installation form it was built for.
func TestInstaller__refusesAFormItWasNotBuiltFor(t *testing.T) {
	existing := &Installer{plan: Plan{Mode: ModeExisting}}
	if _, err := existing.Bootstrap(context.Background()); err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Fatalf("Bootstrap on the existing form = %v, want the form refusal", err)
	}
	if _, err := existing.InstallExternal(context.Background()); err == nil || !strings.Contains(err.Error(), "external") {
		t.Fatalf("InstallExternal on the existing form = %v, want the form refusal", err)
	}
	external := &Installer{plan: Plan{Mode: ModeExternal}}
	if _, err := external.Install(context.Background()); err == nil || !strings.Contains(err.Error(), "existing-cluster") {
		t.Fatalf("Install on the external form = %v, want the form refusal", err)
	}
}

// TestWaitNodes__reportsAnUnreadableOrShortNodeSource pins the bootstrap node
// wait: a read failure surfaces, and a count short of the declaration fails
// after the timeout instead of reporting a smaller installation.
func TestWaitNodes__reportsAnUnreadableOrShortNodeSource(t *testing.T) {
	failing := &Installer{
		config: Config{Nodes: failingNodes{}},
		plan:   Plan{Mode: ModeBootstrap, Nodes: 3},
	}
	if err := failing.waitNodes(context.Background()); err == nil || !strings.Contains(err.Error(), "bootstrap nodes") {
		t.Fatalf("waitNodes = %v, want the read failure", err)
	}

	short := &Installer{
		config: Config{Nodes: fixtureNodes{names: []string{"a", "b"}}, NodeTimeout: 10 * time.Millisecond},
		plan:   Plan{Mode: ModeBootstrap, Nodes: 3},
	}
	err := short.waitNodes(context.Background())
	if err == nil || !strings.Contains(err.Error(), "declares 3 nodes") || !strings.Contains(err.Error(), "reports 2") {
		t.Fatalf("waitNodes = %v, want the short count reported", err)
	}
}

// failingNodes is a node source that cannot answer.
type failingNodes struct{}

// ReadyNodes implements NodeSource.
func (failingNodes) ReadyNodes(context.Context) ([]string, error) {
	return nil, errors.New("kernel unavailable")
}

// TestWaitNodeAgent__reportsARolloutTheControllerNeverObserved pins C-54's
// agent wait: an unobserved DaemonSet's zeros are not a finished rollout, and a
// read failure stops the wait.
func TestWaitNodeAgent__reportsARolloutTheControllerNeverObserved(t *testing.T) {
	kube := kubernetesfake.NewSimpleClientset(&appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: NodeAgentName, Namespace: "kos-system", Generation: 2},
		Status:     appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 2, NumberReady: 2},
	})
	installer := &Installer{
		config: Config{Kube: kube, NodeAgentTimeout: 10 * time.Millisecond},
		plan:   Plan{Namespace: "kos-system", NodeAgentImage: "agent:1"},
	}
	err := installer.waitNodeAgent(context.Background())
	if err == nil || !strings.Contains(err.Error(), "observed: false") {
		t.Fatalf("waitNodeAgent = %v, want the unobserved rollout named", err)
	}

	kube.PrependReactor("get", "daemonsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("workload store unavailable")
	})
	if err := installer.waitNodeAgent(context.Background()); err == nil || !strings.Contains(err.Error(), "read the node agent") {
		t.Fatalf("waitNodeAgent = %v, want the read failure", err)
	}
}

// TestAuditEvents__reportsAMissingSourceAsUnavailable pins the window read: an
// installation without an audit source leaves the window unmeasured.
func TestAuditEvents__reportsAMissingSourceAsUnavailable(t *testing.T) {
	installer := &Installer{config: Config{}}
	_, err := installer.auditEvents(context.Background(), time.Now(), time.Now())
	if !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("auditEvents = %v, want ErrAuditUnavailable", err)
	}
}

// TestExtensionClasses__reportsAnUnreadableDeclarationStore pins the scope
// read: a class list that cannot be read fails the window instead of shrinking
// the whitelist silently.
func TestExtensionClasses__reportsAnUnreadableDeclarationStore(t *testing.T) {
	installer := &Installer{config: Config{
		Dynamic:   componentClient(t, "demo", "test://demo"),
		Artifacts: failingArtifacts{},
	}}
	if _, err := installer.extensionClasses(context.Background()); err == nil || !strings.Contains(err.Error(), "installed extension classes") {
		t.Fatalf("extensionClasses = %v, want the declaration-store failure", err)
	}
}

// TestSubjects__deduplicatesAndSortsTheJudgedIdentities pins the writer set:
// configured subjects and the caller are deduplicated, empties are dropped and
// the result is ordered.
func TestSubjects__deduplicatesAndSortsTheJudgedIdentities(t *testing.T) {
	installer := &Installer{
		config: Config{Subjects: []string{"z", "", "a", "z"}},
		plan:   Plan{Namespace: "kos-system"},
		caller: "m",
	}
	subjects := installer.subjects()
	seen := map[string]bool{}
	previous := ""
	for _, subject := range subjects {
		if subject == "" {
			t.Fatalf("subjects = %v, want no empty identity", subjects)
		}
		if seen[subject] {
			t.Fatalf("subjects = %v, want each identity once", subjects)
		}
		if subject < previous {
			t.Fatalf("subjects = %v, want them sorted", subjects)
		}
		seen[subject] = true
		previous = subject
	}
	for _, want := range []string{"a", "m", "z", "system:serviceaccount:kos-system:kos-control-plane", "system:serviceaccount:kos-system:kos-installer", "system:serviceaccount:kos-system:kos-node"} {
		if !seen[want] {
			t.Fatalf("subjects = %v, want %q", subjects, want)
		}
	}
}

// TestNow__usesTheConfiguredClock pins the window timestamp source.
func TestNow__usesTheConfiguredClock(t *testing.T) {
	moment := time.Date(2027, 3, 4, 5, 6, 7, 0, time.FixedZone("test", 3600))
	installer := &Installer{config: Config{Clock: func() time.Time { return moment }}}
	if got := installer.now(); !got.Equal(moment.UTC()) {
		t.Fatalf("now = %s, want %s", got, moment.UTC())
	}
}

// TestDecodeInto__refusesAnObjectItsTargetCannotHold pins the definition
// conversion: a manifest whose fields do not fit the typed object is an error,
// not a zero-value definition.
func TestDecodeInto__refusesAnObjectItsTargetCannotHold(t *testing.T) {
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "kos-a"},
		"spec":       map[string]any{"unschedulable": "not a boolean"},
	}}
	target := &struct {
		Spec struct {
			Unschedulable bool `json:"unschedulable"`
		} `json:"spec"`
	}{}
	if err := decodeInto(object, target); err == nil {
		t.Fatal("decodeInto accepted an object the target cannot hold")
	}
}

// TestRollback__reportsADeletionItCannotComplete pins the rollback contract:
// every created object is attempted, and a refused deletion is reported
// instead of being hidden behind a successful removal.
func TestRollback__reportsADeletionItCannotComplete(t *testing.T) {
	kube := kubernetesfake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kos-system"}})
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(classScheme(renderedGVRs), renderedGVRs, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ServiceAccount",
		"metadata": map[string]any{"name": "kos-control-plane", "namespace": "kos-system", "uid": "sa-uid"},
	}})
	installer := &Installer{
		config: Config{Kube: kube, Dynamic: dynamicClient},
		created: []createdObject{
			{gvr: serviceAccountResource, namespace: "kos-system", name: "kos-control-plane", uid: "sa-uid"},
		},
	}
	installer.config.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("delete", "serviceaccounts", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("write path unavailable")
	})
	if err := installer.rollback(context.Background()); err == nil {
		t.Fatal("a refused deletion was hidden by the rollback")
	}

	// A namespace the installation created is deleted through the kube client;
	// a fake cluster that removes it immediately is the ordinary path.
	clean := &Installer{config: Config{Kube: kubernetesfake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kos-system"}})}}
	if err := clean.deleteNamespace(context.Background(), &Cluster{Kube: clean.config.Kube}, "kos-system"); err != nil {
		t.Fatalf("delete the namespace: %v", err)
	}
}
