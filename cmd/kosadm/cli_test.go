package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/extension"
)

// testKube is the clients a command reads through when a case needs discovery
// to answer with chosen resources.
type testKube struct {
	*kubernetesfake.Clientset
	discovery discovery.DiscoveryInterfaces
}

// Discovery implements kubernetes.Interface.
func (k testKube) Discovery() discovery.DiscoveryInterfaces { return k.discovery }

// commandFakes is the wired command of one case.
type commandFakes struct {
	command    *cli
	kube       *testKube
	dynamic    *dynamicfake.FakeDynamicClient
	extensions *apiextensionsfake.Clientset
}

// systemComponentGVR is the kernel class the status report lists.
var systemComponentGVR = schema.GroupVersionResource{
	Group: api.Group, Version: "v1beta1", Resource: "systemcomponents",
}

// newCommandFakes builds a command over fake clients; the discovery answers
// exactly resources, and the dynamic client knows listKinds.
func newCommandFakes(t *testing.T, resources []*metav1.APIResourceList, listKinds map[schema.GroupVersionResource]string, objects ...runtime.Object) *commandFakes {
	t.Helper()
	scheme := runtime.NewScheme()
	for gvr, listKind := range listKinds {
		scheme.AddKnownTypeWithName(gvr.GroupVersion().WithKind(strings.TrimSuffix(listKind, "List")), &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvr.GroupVersion().WithKind(listKind), &unstructured.UnstructuredList{})
	}
	kubeClient := kubernetesfake.NewSimpleClientset()
	fakeDiscovery := &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}}
	fakeDiscovery.Resources = resources
	wrapped := &testKube{
		Clientset: kubeClient,
		discovery: preferredResources{FakeDiscovery: fakeDiscovery, resources: resources},
	}
	fakes := &commandFakes{
		kube:       wrapped,
		dynamic:    dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, objects...),
		extensions: apiextensionsfake.NewSimpleClientset(),
	}
	fakes.command = &cli{
		loadConfig: func(string) (*rest.Config, error) { return &rest.Config{}, nil },
		newClients: func(*rest.Config) (clients, error) {
			return clients{dynamic: fakes.dynamic, kube: fakes.kube, extended: fakes.extensions}, nil
		},
		definitions: func(string) (install.DefinitionSource, error) {
			return nil, errors.New("this case serves no definitions")
		},
	}
	return fakes
}

// preferredResources is a discovery that answers with chosen resources.
type preferredResources struct {
	*discoveryfake.FakeDiscovery
	resources []*metav1.APIResourceList
}

// ServerPreferredResources implements discovery.DiscoveryInterface.
func (p preferredResources) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	return p.resources, nil
}

// runCommand runs one command line and returns its code and streams.
func runCommand(t *testing.T, command *cli, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := command.main(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// writeBaseline records how many actions every API client the command holds
// had recorded, so a refusal is judged over all of them: the dynamic client,
// the typed Kubernetes client and the apiextensions client can each write.
type writeBaseline struct {
	dynamic, kube, extensions int
}

// baselineOf records the write baseline of one case after its own seeding.
func baselineOf(fakes *commandFakes) writeBaseline {
	return writeBaseline{
		dynamic:    len(fakes.dynamic.Actions()),
		kube:       len(fakes.kube.Clientset.Actions()),
		extensions: len(fakes.extensions.Actions()),
	}
}

// assertNothingWritten fails when any client recorded a write after the
// baseline: a refused command must attempt none of them.
func (b writeBaseline) assertNothingWritten(t *testing.T, fakes *commandFakes, refused string) {
	t.Helper()
	check := func(client string, actions []clienttesting.Action, from int) {
		if from > len(actions) {
			from = len(actions)
		}
		for _, action := range actions[from:] {
			switch action.GetVerb() {
			case "create", "update", "patch", "delete", "deletecollection":
				t.Fatalf("refused %s wrote %s %s on the %s client",
					refused, action.GetVerb(), action.GetResource().Resource, client)
			}
		}
	}
	check("dynamic", fakes.dynamic.Actions(), b.dynamic)
	check("kubernetes", fakes.kube.Clientset.Actions(), b.kube)
	check("apiextensions", fakes.extensions.Actions(), b.extensions)
}

// TestCommand__answersHelpAndRefusesUnknownFormsWithoutTheCluster pins the
// dispatch surface: help succeeds, and a missing or unknown subcommand is a
// usage error that never reaches a client.
func TestCommand__answersHelpAndRefusesUnknownFormsWithoutTheCluster(t *testing.T) {
	command := &cli{}
	code, stdout, _ := runCommand(t, command, "help")
	if code != 0 || !strings.Contains(stdout, "kosadm install") {
		t.Fatalf("help = %d, %q; want the usage on stdout", code, stdout)
	}
	code, _, stderr := runCommand(t, command)
	if code != 2 || !strings.Contains(stderr, "no subcommand") {
		t.Fatalf("no subcommand = %d, %q; want exit 2 and the reason", code, stderr)
	}
	code, _, stderr = runCommand(t, command, "frobnicate")
	if code != 2 || !strings.Contains(stderr, `unknown subcommand "frobnicate"`) {
		t.Fatalf("unknown subcommand = %d, %q; want exit 2 and the name", code, stderr)
	}
	code, _, stderr = runCommand(t, command, "upgrade")
	if code != 2 || !strings.Contains(stderr, "platform or extension") {
		t.Fatalf("bare upgrade = %d, %q; want exit 2 naming the forms", code, stderr)
	}
	code, stdout, _ = runCommand(t, command, "upgrade", "help")
	if code != 0 || !strings.Contains(stdout, "upgrade platform") {
		t.Fatalf("upgrade help = %d, %q; want the upgrade usage", code, stdout)
	}
}

// TestCommand__refusesIncompleteUsageBeforeAnyClient pins the flag checks that
// run before any cluster is read: a command that cannot name its definitions,
// database or form fails with the usage code and never touches a client.
func TestCommand__refusesIncompleteUsageBeforeAnyClient(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "install without definitions",
			args: []string{"install"},
			want: "--definitions is required",
		},
		{
			name: "install without a database",
			args: []string{"install", "--definitions", "defs"},
			want: "--identity-database is required",
		},
		{
			name: "install naming the external flags without --external",
			args: []string{"install", "--definitions", "defs", "--identity-database", "db", "--address", "host"},
			want: "belong to --external",
		},
		{
			name: "install --external without a control-plane kubeconfig",
			args: []string{"install", "--definitions", "defs", "--identity-database", "db", "--external"},
			want: "--external needs --control-plane-kubeconfig",
		},
		{
			name: "platform upgrade without definitions",
			args: []string{"upgrade", "platform"},
			want: "--definitions is required",
		},
		{
			name: "platform upgrade without installed frameworks",
			args: []string{"upgrade", "platform", "--definitions", "defs"},
			want: "--installed-framework is required",
		},
		{
			name: "platform upgrade naming a version without a node",
			args: []string{"upgrade", "platform", "--definitions", "defs", "--installed-framework", "kos.tsic.top/v1beta1", "--version", "v2"},
			want: "--version names the node upgrade",
		},
		{
			name: "platform upgrade naming a node without a version",
			args: []string{"upgrade", "platform", "--definitions", "defs", "--installed-framework", "kos.tsic.top/v1beta1", "--node", "kos-a"},
			want: "--version is required with --node",
		},
		{
			name: "platform upgrade naming a node without a database",
			args: []string{"upgrade", "platform", "--definitions", "defs", "--installed-framework", "kos.tsic.top/v1beta1", "--node", "kos-a", "--version", "v2"},
			want: "--identity-database is required with --node",
		},
		{
			name: "platform upgrade naming external flags without --external",
			args: []string{"upgrade", "platform", "--definitions", "defs", "--installed-framework", "kos.tsic.top/v1beta1", "--managed-server", "host"},
			want: "belong to --external",
		},
		{
			name: "platform upgrade without a target image",
			args: []string{"upgrade", "platform", "--definitions", "defs", "--installed-framework", "kos.tsic.top/v1beta1"},
			want: "--image is required",
		},
		{
			name: "platform upgrade with a tag-only target image",
			args: []string{"upgrade", "platform", "--definitions", "defs", "--installed-framework", "kos.tsic.top/v1beta1", "--image", "ghcr.io/kos/kos-control-plane:v0.1.0"},
			want: "--image must pin",
		},
		{
			name: "uninstall naming the external form without its kubeconfig",
			args: []string{"uninstall", "--mode", "external-control-plane"},
			want: "--mode external-control-plane needs --control-plane-kubeconfig",
		},
		{
			name: "uninstall naming a control-plane kubeconfig for another form",
			args: []string{"uninstall", "--mode", "existing-cluster", "--control-plane-kubeconfig", "cfg"},
			want: "belongs to --mode external-control-plane",
		},
		{
			name: "uninstall with an unknown retention",
			args: []string{"uninstall", "--data", "purge"},
			want: "is not a retention option",
		},
		{
			name: "uninstall deleting data",
			args: []string{"uninstall", "--data", "delete"},
			want: "cannot remove data",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			code, _, stderr := runCommand(t, &cli{}, testCase.args...)
			if code != 2 {
				t.Fatalf("code = %d, want 2; stderr %q", code, stderr)
			}
			if !strings.Contains(stderr, testCase.want) {
				t.Fatalf("stderr = %q, want %q", stderr, testCase.want)
			}
		})
	}
}

// TestRunRescue__printsNativeViewsWithoutWriting pins C-54's rescue mode: the
// command lists the resources discovery serves and never writes to the cluster.
func TestRunRescue__printsNativeViewsWithoutWriting(t *testing.T) {
	resources := []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"list"}}},
	}}
	configMap := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "notes", "namespace": "shop"},
	}}
	fakes := newCommandFakes(t, resources, map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}, configMap)
	code, stdout, stderr := runCommand(t, fakes.command, "rescue")
	if code != 0 {
		t.Fatalf("rescue = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "v1/configmaps: 1 object(s)") {
		t.Fatalf("stdout = %q, want the configmap count", stdout)
	}
	// Run the explicit-resource path too: it names the object the operator reads.
	code, stdout, stderr = runCommand(t, fakes.command, "rescue", "--resource", "v1/configmaps", "--namespace", "shop")
	if code != 0 {
		t.Fatalf("rescue with a resource = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "shop/notes") {
		t.Fatalf("stdout = %q, want the object named", stdout)
	}
	if code, _, stderr := runCommand(t, fakes.command, "rescue", "--resource", "a/b/c/d"); code != 2 || !strings.Contains(stderr, "not group/version/resource") {
		t.Fatalf("malformed resource = %d, %q; want exit 2", code, stderr)
	}
	for _, action := range fakes.dynamic.Actions() {
		switch action.GetVerb() {
		case "create", "update", "patch", "delete", "deletecollection":
			t.Fatalf("rescue issued a %s action", action.GetVerb())
		}
	}
}

// TestRunRescue__reportsOmittedDeprecatedCoreResources pins the default rescue
// output: deprecated v1 Endpoints and v1 ComponentStatus are not listed, each
// is named as omitted with the flag that reads it, EndpointSlices are counted,
// and the explicit --resource path still reads the omitted resources.
func TestRunRescue__reportsOmittedDeprecatedCoreResources(t *testing.T) {
	resources := []*metav1.APIResourceList{
		{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "componentstatuses", Kind: "ComponentStatus", Verbs: []string{"list"}},
				{Name: "endpoints", Kind: "Endpoints", Namespaced: true, Verbs: []string{"list"}},
			},
		},
		{
			GroupVersion: "discovery.k8s.io/v1",
			APIResources: []metav1.APIResource{
				{Name: "endpointslices", Kind: "EndpointSlice", Namespaced: true, Verbs: []string{"list"}},
			},
		},
	}
	endpoints := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Endpoints",
		"metadata": map[string]any{"name": "web", "namespace": "shop"},
	}}
	componentStatus := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ComponentStatus",
		"metadata": map[string]any{"name": "scheduler"},
	}}
	endpointSlice := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
		"metadata": map[string]any{"name": "web", "namespace": "shop"},
	}}
	fakes := newCommandFakes(t, resources, map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "componentstatuses"}:                         "ComponentStatusList",
		{Version: "v1", Resource: "endpoints"}:                                 "EndpointsList",
		{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}: "EndpointSliceList",
	}, endpoints, componentStatus, endpointSlice)
	code, stdout, stderr := runCommand(t, fakes.command, "rescue")
	if code != 0 {
		t.Fatalf("rescue = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "discovery.k8s.io/v1/endpointslices: 1 object(s)") {
		t.Fatalf("stdout = %q, want the EndpointSlice count", stdout)
	}
	for _, want := range []string{
		"v1/componentstatuses: omitted (deprecated); read with --resource v1/componentstatuses",
		"v1/endpoints: omitted (deprecated); read with --resource v1/endpoints",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout = %q, want %q", stdout, want)
		}
	}
	if strings.Contains(stdout, "v1/endpoints: 1 object(s)") || strings.Contains(stdout, "v1/componentstatuses: 1 object(s)") {
		t.Fatalf("stdout = %q, want the deprecated resources omitted from the counts", stdout)
	}
	listed := map[string]int{}
	for _, action := range fakes.dynamic.Actions() {
		if action.GetVerb() == "list" {
			listed[action.GetResource().Resource]++
		}
	}
	if listed["endpoints"] != 0 || listed["componentstatuses"] != 0 || listed["endpointslices"] != 1 {
		t.Fatalf("list actions = %v, want only endpointslices listed", listed)
	}

	code, stdout, stderr = runCommand(t, fakes.command, "rescue", "--resource", "v1/endpoints")
	if code != 0 {
		t.Fatalf("rescue --resource v1/endpoints = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "v1/endpoints: 1 object(s)") || !strings.Contains(stdout, "shop/web") {
		t.Fatalf("stdout = %q, want the Endpoints object read explicitly", stdout)
	}
	code, stdout, stderr = runCommand(t, fakes.command, "rescue", "--resource", "v1/componentstatuses")
	if code != 0 {
		t.Fatalf("rescue --resource v1/componentstatuses = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "v1/componentstatuses: 1 object(s)") || !strings.Contains(stdout, "scheduler") {
		t.Fatalf("stdout = %q, want the ComponentStatus object read explicitly", stdout)
	}
}

// TestRunStatus__reportsAnAbsentAndAnInstalledControlPlane pins the read-only
// status command: a missing installation is reported, not failed, and an
// installed one reports its workload, definitions and components.
func TestRunStatus__reportsAnAbsentAndAnInstalledControlPlane(t *testing.T) {
	empty := newCommandFakes(t, nil, map[schema.GroupVersionResource]string{systemComponentGVR: "SystemComponentList"})
	code, stdout, stderr := runCommand(t, empty.command, "status")
	if code != 0 {
		t.Fatalf("status of a missing installation = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "Namespace: kos-system (absent)") || !strings.Contains(stdout, "kos-control-plane absent") {
		t.Fatalf("stdout = %q, want the absent installation reported", stdout)
	}

	replicas := int32(1)
	component := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1beta1",
		"kind":       "SystemComponent",
		"metadata":   map[string]any{"name": "demo"},
		"status": map[string]any{"phase": extension.PhaseReady, "conditions": []any{map[string]any{
			"type": api.ConditionReconciled, "status": "True",
		}}},
	}}
	fakes := newCommandFakes(t, nil, map[schema.GroupVersionResource]string{systemComponentGVR: "SystemComponentList"}, component)
	seedRunRegistration(t, fakes)
	fakes.kube.Clientset = kubernetesfake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kos-system"}},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: install.ControlPlaneName, Namespace: "kos-system"},
			Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
			Status:     appsv1.DeploymentStatus{ReadyReplicas: 1},
		},
	)
	code, stdout, stderr = runCommand(t, fakes.command, "status")
	if code != 0 {
		t.Fatalf("status of an installed control plane = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "Namespace: kos-system (installed)") {
		t.Fatalf("stdout = %q, want the installation reported", stdout)
	}
	if !strings.Contains(stdout, "kos-control-plane 1/1 ready") {
		t.Fatalf("stdout = %q, want the workload rollout", stdout)
	}
	if !strings.Contains(stdout, "demo ready") {
		t.Fatalf("stdout = %q, want the component ready", stdout)
	}
}

// TestRunRescue__reportsTheResourcesItCouldNotRead pins the partial view: a
// resource the server refuses is printed with its reason and the command exits
// non-zero instead of passing as a clean count.
func TestRunRescue__reportsTheResourcesItCouldNotRead(t *testing.T) {
	resources := []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"list"}}},
	}}
	fakes := newCommandFakes(t, resources, map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	})
	fakes.dynamic.PrependReactor("list", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("store unavailable")
	})
	code, stdout, _ := runCommand(t, fakes.command, "rescue")
	if code != 1 {
		t.Fatalf("rescue = %d, want the unreadable-resource failure", code)
	}
	if !strings.Contains(stdout, "Unreadable: 1 resource(s)") || !strings.Contains(stdout, "v1/configmaps") {
		t.Fatalf("stdout = %q, want the unreadable resource and its reason", stdout)
	}
}

// TestPrintResult__externalPrintsTheClaimInsteadOfTheCredential pins C-68's
// and ADM-AC-63's command output: the external form names the claim endpoint
// and prints no credential, so a non-empty one-time credential in the result
// must never reach the output bytes the command writes.
func TestPrintResult__externalPrintsTheClaimInsteadOfTheCredential(t *testing.T) {
	const credential = "one-time-4v7kq2mnpz3xwt6"
	var out bytes.Buffer
	printResult(&out, install.Plan{Mode: install.ModeExternal, Owner: "owner"}, install.Result{
		Mode:            install.ModeExternal,
		Completed:       true,
		Owner:           "owner",
		OneTimePassword: credential,
		OwnerClaim: install.OwnerClaim{
			URL:         "http://control-plane.example.test/api/v1/bootstrap/owner",
			Instruction: "claim the first Owner",
		},
	})
	printed := out.String()
	if !strings.Contains(printed, "Claim endpoint: http://control-plane.example.test/api/v1/bootstrap/owner") {
		t.Fatalf("stdout = %q, want the claim endpoint", printed)
	}
	if strings.Contains(printed, "One-time") || strings.Contains(printed, "first sign-in must replace") {
		t.Fatalf("stdout = %q, want no credential line for the external form", printed)
	}
	if strings.Contains(printed, credential) {
		t.Fatalf("stdout = %q carries the one-time credential", printed)
	}
}
