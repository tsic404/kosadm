package install

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/approval"
)

const embeddedIndexDigest = "sha256:f5bb6c29ded90c73ec5cb4607f1c53f4853f1c30208ac072ea301686f55b0427"

func digestOf(char string) string { return "sha256:" + strings.Repeat(char, 64) }

func approvalEntry(namespace, component, controller, resource, digest string) approval.Entry {
	return approval.Entry{
		Component:     component,
		PackageDigest: digest,
		Controller:    controller,
		Group:         "widgets.example.test",
		Resource:      resource,
		Namespace:     namespace,
	}
}

func approvalConfigMap(data map[string]string) *unstructured.Unstructured {
	object := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      ControllerRuntimeConfigMap,
			"namespace": DefaultNamespace,
		},
	}
	if data != nil {
		values := map[string]any{}
		for key, value := range data {
			values[key] = value
		}
		object["data"] = values
	}
	return &unstructured.Unstructured{Object: object}
}

func approvalClients(t *testing.T, deployment *appsv1.Deployment, registration map[string]string) (*kubernetesfake.Clientset, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	kube := kubernetesfake.NewSimpleClientset()
	if deployment != nil {
		kube = kubernetesfake.NewSimpleClientset(deployment)
	}
	objects := []runtime.Object{}
	if registration != nil {
		objects = append(objects, approvalConfigMap(registration))
	}
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{{Version: "v1", Resource: "configmaps"}: "ConfigMapList"}, objects...)
	return kube, dynamic
}

func approvalDeployment(image string, extra ...corev1.Container) *appsv1.Deployment {
	containers := []corev1.Container{{Name: ControlPlaneName, Image: image}}
	containers = append(containers, extra...)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: ControlPlaneName, Namespace: DefaultNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: containers},
			},
		},
	}
}

func validLedgerData(t *testing.T, revision string, entries []approval.Entry, states map[string]string, diagnostics []approval.Diagnostic) map[string]string {
	t.Helper()
	data, err := approval.LedgerData(approval.Ledger{
		LastAcceptedRevision: revision,
		Entries:              entries,
		States:               states,
		Bindings:             []approval.Binding{},
	})
	if err != nil {
		t.Fatalf("render ledger data: %v", err)
	}
	data[approval.DiagnosticsKey] = approval.DiagnosticsJSON(diagnostics)
	return data
}

func corruptLedgerData() map[string]string {
	return map[string]string{
		ControllerRuntimeConfigKey: "[]",
		approval.RevisionKey:       "1",
		approval.EntriesKey:        "{",
		approval.StatesKey:         "{}",
		approval.BindingsKey:       "[]",
		approval.DiagnosticsKey:    "[]",
	}
}

func capabilitiesJSON(t *testing.T, records ...map[string]any) []byte {
	t.Helper()
	encoded, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("encode capability index: %v", err)
	}
	return encoded
}

func capabilityRecord(digest string, value bool) map[string]any {
	return map[string]any{"digest": digest, CapabilitySharedClassDelete: value}
}

func clusterWrites(kube *kubernetesfake.Clientset, dynamic *dynamicfake.FakeDynamicClient, kubeFrom, dynamicFrom int) int {
	writes := 0
	check := func(actions []clienttesting.Action, from int) {
		if from > len(actions) {
			from = len(actions)
		}
		for _, action := range actions[from:] {
			switch action.GetVerb() {
			case "create", "update", "patch", "delete", "deletecollection":
				writes++
			}
		}
	}
	check(kube.Actions(), kubeFrom)
	check(dynamic.Actions(), dynamicFrom)
	return writes
}

func installerDeploymentArgs(t *testing.T, plan Plan) []string {
	t.Helper()
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render plan: %v", err)
	}
	for _, document := range documents {
		if document.Object.GetKind() != "Deployment" || document.Object.GetName() != InstallerServiceAccount {
			continue
		}
		containers, found, err := unstructured.NestedSlice(document.Object.Object, "spec", "template", "spec", "containers")
		if err != nil || !found || len(containers) != 1 {
			t.Fatalf("installer containers = %v (%v), want one", containers, err)
		}
		rawArgs, found, err := unstructured.NestedStringSlice(containers[0].(map[string]any), "args")
		if err != nil || !found {
			t.Fatalf("installer args = %v (%v)", rawArgs, err)
		}
		return rawArgs
	}
	t.Fatal("render produced no installer Deployment")
	return nil
}

func renderedRegistrationData(t *testing.T, plan Plan) map[string]string {
	t.Helper()
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render plan: %v", err)
	}
	for _, document := range documents {
		if document.Object.GetKind() == "ConfigMap" && document.Object.GetName() == ControllerRuntimeConfigMap {
			data, _, err := unstructured.NestedStringMap(document.Object.Object, "data")
			if err != nil {
				t.Fatalf("decode registration data: %v", err)
			}
			return data
		}
	}
	t.Fatal("render produced no run registration")
	return nil
}

func approvalArgumentFromArgs(args []string) (string, bool) {
	const prefix = "-shared-class-delete-approvals="
	for _, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			return strings.TrimPrefix(arg, prefix), true
		}
	}
	return "", false
}

func TestCapabilityIndexParsing__mapsSupportedUnsupportedAndUnknownDigests(t *testing.T) {
	supported := digestOf("a")
	unsupported := digestOf("b")
	conflicting := digestOf("c")
	index := ParseCapabilityIndex(capabilitiesJSON(t,
		capabilityRecord(supported, true),
		capabilityRecord(unsupported, false),
		capabilityRecord(supported, true),
		capabilityRecord(conflicting, true),
		capabilityRecord(conflicting, false),
	))
	if got := index.Support(supported); got != ControllerSupported {
		t.Fatalf("duplicate equal record support = %q, want supported", got)
	}
	if got := index.Support(unsupported); got != ControllerUnsupported {
		t.Fatalf("false record support = %q, want unsupported", got)
	}
	if got := index.Support(conflicting); got != ControllerUnknown {
		t.Fatalf("conflicting record support = %q, want unknown", got)
	}
	if got := index.Support(digestOf("d")); got != ControllerUnknown {
		t.Fatalf("missing digest support = %q, want unknown", got)
	}

	invalidCases := []struct {
		name string
		raw  []byte
	}{
		{"malformed JSON", []byte(`[{"digest":`)},
		{"non-UTF-8", []byte{0xff}},
		{"missing capability", capabilitiesJSON(t, map[string]any{"digest": supported})},
		{"invalid digest", capabilitiesJSON(t, capabilityRecord("sha256:not-a-digest", true))},
		{"null record", []byte(`[null]`)},
	}
	for _, testCase := range invalidCases {
		t.Run(testCase.name, func(t *testing.T) {
			parsed := ParseCapabilityIndex(testCase.raw)
			if got := parsed.Support(supported); got != ControllerUnknown {
				t.Fatalf("support = %q, want unknown for %s", got, testCase.name)
			}
		})
	}
	if got := (CapabilityIndex{}).Support(supported); got != ControllerUnknown {
		t.Fatalf("zero index support = %q, want unknown", got)
	}
	embedded := EmbeddedCapabilityIndex()
	if got := embedded.Support(embeddedIndexDigest); got != ControllerSupported {
		t.Fatalf("embedded fixture digest support = %q, want supported", got)
	}
}

func TestCapabilityIndexParsing__countsRecordsAndExportsTheEmbeddedBytes(t *testing.T) {
	supported := digestOf("a")
	conflicting := digestOf("c")
	index := ParseCapabilityIndex(capabilitiesJSON(t,
		capabilityRecord(supported, true),
		capabilityRecord(supported, true),
		capabilityRecord(conflicting, true),
		capabilityRecord(conflicting, false),
	))
	if !index.Valid() {
		t.Fatal("valid index reported invalid")
	}
	if got := index.RecordCount(supported); got != 2 {
		t.Fatalf("supported record count = %d, want 2", got)
	}
	if got := index.RecordCount(conflicting); got != 2 {
		t.Fatalf("conflicting record count = %d, want 2", got)
	}
	if got := index.RecordCount(digestOf("d")); got != 0 {
		t.Fatalf("missing record count = %d, want 0", got)
	}
	if (CapabilityIndex{}).Valid() {
		t.Fatal("zero index reported valid")
	}
	if ParseCapabilityIndex([]byte(`[{"digest":`)).Valid() {
		t.Fatal("malformed index reported valid")
	}

	onDisk, err := os.ReadFile("capability_index.json")
	if err != nil {
		t.Fatalf("read embedded index file: %v", err)
	}
	document, err := EmbeddedCapabilityIndexDocument()
	if err != nil {
		t.Fatalf("export embedded index: %v", err)
	}
	if !reflect.DeepEqual(document, onDisk) {
		t.Fatalf("exported bytes differ from the embedded file:\n got %q\nwant %q", document, onDisk)
	}
	document[0] = 'x'
	again, err := EmbeddedCapabilityIndexDocument()
	if err != nil {
		t.Fatalf("export embedded index again: %v", err)
	}
	if again[0] != onDisk[0] {
		t.Fatal("mutating the exported document changed the embedded constant")
	}
}

func TestDeploymentImageDigest__readsOnlyTheFixedControlPlaneContainerDigest(t *testing.T) {
	mainDigest := digestOf("a")
	sidecarDigest := digestOf("b")
	cases := []struct {
		name       string
		deployment *appsv1.Deployment
		want       string
	}{
		{
			name: "main container with sidecar",
			deployment: approvalDeployment("ghcr.io/tsic404/kos-control-plane@"+mainDigest,
				corev1.Container{Name: "sidecar", Image: "ghcr.io/example/sidecar@" + sidecarDigest}),
			want: mainDigest,
		},
		{
			name:       "tag and digest is digest pinned",
			deployment: approvalDeployment("ghcr.io/tsic404/kos-control-plane:v1@" + mainDigest),
			want:       mainDigest,
		},
		{
			name:       "tag only",
			deployment: approvalDeployment("ghcr.io/tsic404/kos-control-plane:v1"),
			want:       "",
		},
		{
			name: "wrong container name",
			deployment: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "other", Image: "ghcr.io/tsic404/kos-control-plane@" + mainDigest},
			}}}}},
			want: "",
		},
		{
			name: "duplicate fixed containers",
			deployment: &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: ControlPlaneName, Image: "ghcr.io/a@" + mainDigest},
				{Name: ControlPlaneName, Image: "ghcr.io/b@" + sidecarDigest},
			}}}}},
			want: "",
		},
		{
			name:       "uppercase digest",
			deployment: approvalDeployment("ghcr.io/a@sha256:" + strings.Repeat("A", 64)),
			want:       "",
		},
		{
			name:       "malformed reference",
			deployment: approvalDeployment("ghcr.io/a b@" + mainDigest),
			want:       "",
		},
		{
			name:       "missing deployment",
			deployment: nil,
			want:       "",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := DeploymentImageDigest(testCase.deployment); got != testCase.want {
				t.Fatalf("DeploymentImageDigest = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestImageReferenceDigest__validatesNameAndTagBeforeTheDigestSuffix(t *testing.T) {
	digest := digestOf("a")
	valid := []string{
		"ghcr.io/owner/kos-control-plane@" + digest,
		"ghcr.io/owner/kos-control-plane:v0.1.0@" + digest,
		"localhost:5000/owner/repo@" + digest,
		"registry.example.test:443/owner/repo:tag@" + digest,
		"library/ubuntu@" + digest,
		"ubuntu@" + digest,
		"ubuntu:24.04@" + digest,
		"[2001:db8::1]:5000/owner/repo@" + digest,
		"[::1]:5000/owner/repo@" + digest,
		"[2001:db8::1]/owner/repo@" + digest,
		"[::ffff:192.0.2.1]:5000/owner/repo@" + digest,
	}
	for _, reference := range valid {
		t.Run("valid "+reference, func(t *testing.T) {
			if got := ImageReferenceDigest(reference); got != digest {
				t.Fatalf("ImageReferenceDigest(%q) = %q, want %q", reference, got, digest)
			}
		})
	}
	invalid := []string{
		"@" + digest,
		"ghcr.io/@" + digest,
		"ghcr.io//repo@" + digest,
		"ghcr.io/owner/repo/@" + digest,
		"ghcr.io/UPPER/repo@" + digest,
		"ghcr.io/owner/repo:tag:extra@" + digest,
		"ghcr.io/owner/repo:@" + digest,
		"ghcr.io/owner/repo:-bad@" + digest,
		"ghcr.io:70000/owner/repo@" + digest,
		"ghcr.io:bad/owner/repo@" + digest,
		"ghcr.io/owner/re..po@" + digest,
		"ghcr.io/owner/re__po__@" + digest,
		"ghcr.io/owner/-repo@" + digest,
		"ghcr.io/owner/repo@" + strings.Repeat("a", 64),
		"ghcr.io/owner/repo@sha256:" + strings.Repeat("A", 64),
		"ghcr.io/owner/repo@" + digest + "@" + digest,
		"[::::]:5000/owner/repo@" + digest,
		"[1::2::3]:5000/owner/repo@" + digest,
		"[2001:db8:1:2:3:4:5:6:7]:5000/owner/repo@" + digest,
		"[2001:db8::1:2:3:4:5:6]:5000/owner/repo@" + digest,
		"[gggg::1]:5000/owner/repo@" + digest,
		"[2001:db8::1%eth0]:5000/owner/repo@" + digest,
		"[2001:db8:::1]:5000/owner/repo@" + digest,
		"[::1]extra/owner/repo@" + digest,
		"[::1]:70000/owner/repo@" + digest,
		"[2001:db8::1/owner/repo@" + digest,
	}
	for _, reference := range invalid {
		t.Run("invalid "+reference, func(t *testing.T) {
			if got := ImageReferenceDigest(reference); got != "" {
				t.Fatalf("ImageReferenceDigest(%q) = %q, want empty", reference, got)
			}
		})
	}
}

func TestReadInstallationStatus__followsApprovalStateTable(t *testing.T) {
	supported := digestOf("a")
	unsupported := digestOf("b")
	index := ParseCapabilityIndex(capabilitiesJSON(t,
		capabilityRecord(supported, true), capabilityRecord(unsupported, false)))
	entry := approvalEntry(DefaultNamespace, "demo-widgets", "widgets", "widgets", supported)
	stateKey := entry.CanonicalKey()
	diagnostic := approval.Diagnostic{
		Revision: "1", Code: approval.CodeNotServed, Component: entry.Component,
		Group: entry.Group, Resource: entry.Resource, Namespace: entry.Namespace,
		Verb: "delete", ObservedAt: "2026-12-20T00:00:00Z",
	}
	validLedger := validLedgerData(t, "1", []approval.Entry{entry}, map[string]string{stateKey: approval.StatePending}, []approval.Diagnostic{diagnostic})
	readyExpected := SharedClassDeleteApprovalsStatus{
		State: ApprovalStateReady, ControllerSupport: ControllerSupported,
		LastAcceptedRevision: stringPointer("1"),
		Entries:              []approval.Entry{entry},
		ApprovalDiagnostics:  []approval.Diagnostic{diagnostic},
	}
	legacyExpected := func(digest, support string) SharedClassDeleteApprovalsStatus {
		return SharedClassDeleteApprovalsStatus{
			State: ApprovalStateLegacyUninitialized, ControllerImageDigest: digest, ControllerSupport: support,
			LastAcceptedRevision: stringPointer("0"), Entries: []approval.Entry{}, ApprovalDiagnostics: []approval.Diagnostic{},
		}
	}
	invalidExpected := func(digest, support string) SharedClassDeleteApprovalsStatus {
		return SharedClassDeleteApprovalsStatus{
			State: ApprovalStateInvalid, ControllerImageDigest: digest, ControllerSupport: support,
			LastAcceptedRevision: nil, Entries: []approval.Entry{}, ApprovalDiagnostics: []approval.Diagnostic{},
		}
	}
	cases := []struct {
		name         string
		deployment   *appsv1.Deployment
		registration map[string]string
		index        CapabilityIndex
		want         SharedClassDeleteApprovalsStatus
	}{
		{
			name: "absent deployment and registration",
			want: legacyExpected("", ControllerUnknown),
		},
		{
			name:         "absent deployment with valid ledger",
			registration: validLedger,
			want: SharedClassDeleteApprovalsStatus{
				State: ApprovalStateReady, ControllerImageDigest: "", ControllerSupport: ControllerUnknown,
				LastAcceptedRevision: stringPointer("1"), Entries: []approval.Entry{entry}, ApprovalDiagnostics: []approval.Diagnostic{diagnostic},
			},
		},
		{
			name:         "absent deployment with corrupt ledger",
			registration: corruptLedgerData(),
			want:         invalidExpected("", ControllerUnknown),
		},
		{
			name:         "supported deployment with valid ledger",
			deployment:   approvalDeployment("ghcr.io/a@" + supported),
			registration: validLedger,
			want: func() SharedClassDeleteApprovalsStatus {
				want := readyExpected
				want.ControllerImageDigest = supported
				return want
			}(),
		},
		{
			name:         "supported deployment with missing ledger",
			deployment:   approvalDeployment("ghcr.io/a@" + supported),
			registration: map[string]string{ControllerRuntimeConfigKey: "[]"},
			want:         invalidExpected(supported, ControllerSupported),
		},
		{
			name:         "supported deployment with corrupt ledger",
			deployment:   approvalDeployment("ghcr.io/a@" + supported),
			registration: corruptLedgerData(),
			want:         invalidExpected(supported, ControllerSupported),
		},
		{
			name:         "unsupported deployment without ledger",
			deployment:   approvalDeployment("ghcr.io/a@" + unsupported),
			registration: map[string]string{ControllerRuntimeConfigKey: "[]"},
			want:         legacyExpected(unsupported, ControllerUnsupported),
		},
		{
			name:         "unsupported deployment with valid ledger",
			deployment:   approvalDeployment("ghcr.io/a@" + unsupported),
			registration: validLedger,
			want: func() SharedClassDeleteApprovalsStatus {
				want := readyExpected
				want.ControllerImageDigest = unsupported
				want.ControllerSupport = ControllerUnsupported
				return want
			}(),
		},
		{
			name:         "unsupported deployment with corrupt ledger",
			deployment:   approvalDeployment("ghcr.io/a@" + unsupported),
			registration: corruptLedgerData(),
			want:         invalidExpected(unsupported, ControllerUnsupported),
		},
		{
			name:         "valid digest missing from index",
			deployment:   approvalDeployment("ghcr.io/a@" + digestOf("d")),
			registration: validLedger,
			index:        CapabilityIndex{valid: true, values: map[string]bool{}, conflicts: map[string]bool{}},
			want:         invalidExpected(digestOf("d"), ControllerUnknown),
		},
		{
			name:         "deployment image has no digest",
			deployment:   approvalDeployment("ghcr.io/a:v1"),
			registration: validLedger,
			want:         invalidExpected("", ControllerUnknown),
		},
		{
			name:         "malformed image reference with a valid digest suffix",
			deployment:   approvalDeployment("ghcr.io/UPPER/repo@" + supported),
			registration: validLedger,
			want:         invalidExpected("", ControllerUnknown),
		},
		{
			name:         "malformed IPv6 registry with a valid digest suffix",
			deployment:   approvalDeployment("[::::]:5000/a@" + supported),
			registration: validLedger,
			want:         invalidExpected("", ControllerUnknown),
		},
		{
			name:         "malformed diagnostics mark the report invalid",
			deployment:   approvalDeployment("ghcr.io/a@" + supported),
			registration: map[string]string{approval.RevisionKey: "0", approval.EntriesKey: "[]", approval.StatesKey: "{}", approval.BindingsKey: "[]", approval.DiagnosticsKey: "{"},
			want:         invalidExpected(supported, ControllerSupported),
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			kube, dynamic := approvalClients(t, testCase.deployment, testCase.registration)
			effectiveIndex := testCase.index
			if effectiveIndex.values == nil {
				effectiveIndex = index
			}
			got, err := ReadInstallationStatus(context.Background(), kube, dynamic, DefaultNamespace, effectiveIndex)
			if err != nil {
				t.Fatalf("ReadInstallationStatus: %v", err)
			}
			if !reflect.DeepEqual(got, testCase.want) {
				t.Fatalf("status = %+v, want %+v", got, testCase.want)
			}
		})
	}
}

func TestReadInstallationStatus__returnsReadErrorsInsteadOfInvalidStatus(t *testing.T) {
	deployment := approvalDeployment("ghcr.io/a@" + digestOf("a"))
	cases := []struct {
		name         string
		deployment   *appsv1.Deployment
		registration map[string]string
		kubeError    error
		dynamicError error
	}{
		{name: "deployment forbidden", deployment: deployment, kubeError: apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, ControlPlaneName, errors.New("denied"))},
		{name: "deployment server error", deployment: deployment, kubeError: apierrors.NewInternalError(errors.New("unavailable"))},
		{name: "registration forbidden", deployment: deployment, registration: map[string]string{ControllerRuntimeConfigKey: "[]"}, dynamicError: apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, ControllerRuntimeConfigMap, errors.New("denied"))},
		{name: "deployment present but registration missing", deployment: deployment},
		{name: "registration server error", dynamicError: apierrors.NewInternalError(errors.New("unavailable"))},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			kube, dynamic := approvalClients(t, testCase.deployment, testCase.registration)
			if testCase.kubeError != nil {
				kube.PrependReactor("get", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, testCase.kubeError
				})
			}
			if testCase.dynamicError != nil {
				dynamic.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, testCase.dynamicError
				})
			}
			if _, err := ReadInstallationStatus(context.Background(), kube, dynamic, DefaultNamespace, CapabilityIndex{}); err == nil {
				t.Fatalf("ReadInstallationStatus succeeded, want the read error")
			}
		})
	}
}

func TestPreflightSharedClassDeleteApprovals__reportsFirstFailureAndWritesNothing(t *testing.T) {
	supported := digestOf("a")
	index := ParseCapabilityIndex(capabilitiesJSON(t, capabilityRecord(supported, true)))
	validPlan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + supported}
	validFile := filepath.Join(t.TempDir(), "approvals.json")
	if err := os.WriteFile(validFile, []byte(`[{"component":"demo-widgets","packageDigest":"`+supported+`","controller":"widgets","group":"widgets.example.test","resource":"widgets","namespace":"`+DefaultNamespace+`"}]`), 0o600); err != nil {
		t.Fatalf("write approval file: %v", err)
	}
	deniedFile := filepath.Join(t.TempDir(), "denied.json")
	deniedEntry := approvalEntry("shop", "demo-widgets", "widgets", "widgets", supported)
	deniedJSON, _ := json.Marshal([]approval.Entry{deniedEntry})
	if err := os.WriteFile(deniedFile, deniedJSON, 0o600); err != nil {
		t.Fatalf("write denied approval file: %v", err)
	}
	invalidFile := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalidFile, []byte(`[{"component":"demo-widgets"}]`), 0o600); err != nil {
		t.Fatalf("write invalid approval file: %v", err)
	}
	oversizeFile := filepath.Join(t.TempDir(), "oversize.json")
	if err := os.WriteFile(oversizeFile, []byte(strings.Repeat(" ", approval.MaxJSONBytes+1)+"[]"), 0o600); err != nil {
		t.Fatalf("write oversize approval file: %v", err)
	}

	manyEntries := make([]approval.Entry, 0, 400)
	manyStates := map[string]string{}
	for position := 0; position < 400; position++ {
		entry := approvalEntry(DefaultNamespace, "component-"+strings.Repeat("a", 4)+"-"+string(rune('a'+position%26))+strings.Repeat("x", 3)+string(rune('a'+position/26)), "controller", "widgets", supported)
		entry.Resource = "widgets"
		manyEntries = append(manyEntries, entry)
		manyStates[entry.CanonicalKey()] = approval.StatePending
	}
	largeLedger := validLedgerData(t, "1", manyEntries, manyStates, nil)
	if len(largeLedger[approval.EntriesKey]) <= approval.MaxJSONBytes {
		t.Fatalf("large ledger entries = %d bytes, want over %d", len(largeLedger[approval.EntriesKey]), approval.MaxJSONBytes)
	}

	cases := []struct {
		name         string
		deployment   *appsv1.Deployment
		registration map[string]string
		plan         Plan
		explicit     bool
		file         string
		upgrade      bool
		index        CapabilityIndex
		wantCode     string
	}{
		{
			name:         "upgrade invalid state wins over unreadable file",
			deployment:   approvalDeployment("ghcr.io/a@" + supported),
			registration: corruptLedgerData(),
			plan:         validPlan,
			explicit:     true,
			file:         filepath.Join(t.TempDir(), "missing.json"),
			upgrade:      true,
			index:        index,
			wantCode:     approval.CodeInvalid,
		},
		{
			name:     "unreadable file",
			plan:     validPlan,
			explicit: true,
			file:     filepath.Join(t.TempDir(), "missing.json"),
			index:    index,
			wantCode: approval.CodeUnreadable,
		},
		{
			name:     "invalid fields before namespace scope",
			plan:     validPlan,
			explicit: true,
			file:     invalidFile,
			index:    index,
			wantCode: approval.CodeInvalid,
		},
		{
			name:     "oversize file",
			plan:     validPlan,
			explicit: true,
			file:     oversizeFile,
			index:    index,
			wantCode: approval.CodeInvalid,
		},
		{
			name:         "canonical argument over byte limit",
			registration: largeLedger,
			plan:         validPlan,
			upgrade:      true,
			index:        index,
			wantCode:     approval.CodeInvalid,
		},
		{
			name:     "namespace outside installation scope",
			plan:     validPlan,
			explicit: true,
			file:     deniedFile,
			index:    index,
			wantCode: approval.CodeNamespaceDenied,
		},
		{
			name:     "external form rejects non-empty list after namespace check",
			plan:     Plan{Mode: ModeExternal, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + supported, Applications: []string{"shop"}},
			explicit: true,
			file:     deniedFile,
			index:    index,
			wantCode: approval.CodeUnsupported,
		},
		{
			name:         "upgrade target unsupported",
			registration: map[string]string{ControllerRuntimeConfigKey: "[]"},
			plan:         Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + digestOf("b")},
			explicit:     true,
			file:         validFile,
			upgrade:      true,
			index:        index,
			wantCode:     approval.CodeUnsupported,
		},
		{
			name:         "malformed upgrade target reference with a supported digest",
			registration: map[string]string{ControllerRuntimeConfigKey: "[]"},
			plan:         Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/UPPER/repo@" + supported},
			explicit:     true,
			file:         validFile,
			upgrade:      true,
			index:        index,
			wantCode:     approval.CodeUnsupported,
		},
		{
			name:         "malformed IPv6 upgrade target reference with a supported digest",
			registration: map[string]string{ControllerRuntimeConfigKey: "[]"},
			plan:         Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "[::::]:5000/a@" + supported},
			explicit:     true,
			file:         validFile,
			upgrade:      true,
			index:        index,
			wantCode:     approval.CodeUnsupported,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			kube, dynamic := approvalClients(t, testCase.deployment, testCase.registration)
			kubeFrom, dynamicFrom := len(kube.Actions()), len(dynamic.Actions())
			_, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, testCase.plan,
				testCase.explicit, testCase.file, testCase.upgrade, testCase.index)
			if err == nil || !strings.Contains(err.Error(), testCase.wantCode) {
				t.Fatalf("preflight error = %v, want code %q", err, testCase.wantCode)
			}
			if writes := clusterWrites(kube, dynamic, kubeFrom, dynamicFrom); writes != 0 {
				t.Fatalf("refused preflight wrote %d cluster objects", writes)
			}
		})
	}
}

func TestPreflightSharedClassDeleteApprovals__plansRevisionsLedgersAndMigration(t *testing.T) {
	supported := digestOf("a")
	supportedImage := "ghcr.io/a@" + supported
	index := ParseCapabilityIndex(capabilitiesJSON(t, capabilityRecord(supported, true)))
	entryA := approvalEntry("shop", "demo-widgets", "widgets", "widgets", supported)
	entryB := approvalEntry("shop", "demo-widgets", "pages", "pages", supported)
	stateA := entryA.CanonicalKey()
	existingLedger := validLedgerData(t, "2", []approval.Entry{entryB, entryA}, map[string]string{
		stateA: approval.StatePending, entryB.CanonicalKey(): approval.StateActive,
	}, nil)
	explicitFile := filepath.Join(t.TempDir(), "explicit.json")
	encoded, err := json.Marshal([]approval.Entry{entryB, entryA})
	if err != nil {
		t.Fatalf("encode entries: %v", err)
	}
	if err := os.WriteFile(explicitFile, encoded, 0o600); err != nil {
		t.Fatalf("write explicit approvals: %v", err)
	}
	emptyFile := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyFile, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write empty approvals: %v", err)
	}
	canonicalExplicit, _ := approval.CanonicalInput(approval.Input{Revision: "1", Entries: []approval.Entry{entryA, entryB}})
	if strings.Compare(entryA.CanonicalKey(), entryB.CanonicalKey()) > 0 {
		canonicalExplicit, _ = approval.CanonicalInput(approval.Input{Revision: "1", Entries: []approval.Entry{entryB, entryA}})
	}
	basePlan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: supportedImage, Applications: []string{"shop"}}

	t.Run("clean install omitted creates revision zero ledger and no argument", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, nil)
		plan, status, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, basePlan, false, "", false, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if status.State != ApprovalStateLegacyUninitialized {
			t.Fatalf("status state = %q, want legacy-uninitialized", status.State)
		}
		if plan.ApprovalArgument != "" || plan.ApprovalLedgerMigration || plan.ApprovalLedgerInit == nil || plan.ApprovalLedgerInit.LastAcceptedRevision != "0" {
			t.Fatalf("plan = %+v, want revision 0 init and no argument", plan)
		}
		if _, found := approvalArgumentFromArgs(installerDeploymentArgs(t, plan)); found {
			t.Fatal("omitted clean install rendered an approval argument")
		}
		data := renderedRegistrationData(t, plan)
		ledger, present, err := approval.ParseLedger(data)
		if err != nil || !present || ledger.LastAcceptedRevision != "0" || len(ledger.Entries) != 0 {
			t.Fatalf("rendered ledger = %+v (%v), want valid revision 0", ledger, err)
		}
	})

	t.Run("clean install explicit empty list renders revision one", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, nil)
		plan, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, basePlan, true, emptyFile, false, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		wantArg := `{"revision":"1","entries":[]}`
		if plan.ApprovalArgument != wantArg || plan.ApprovalLedgerInit == nil {
			t.Fatalf("plan = %+v, want argument %s with revision 0 init", plan, wantArg)
		}
		arg, found := approvalArgumentFromArgs(installerDeploymentArgs(t, plan))
		if !found || arg != wantArg {
			t.Fatalf("rendered argument = %q (%t), want %s", arg, found, wantArg)
		}
	})

	t.Run("clean install explicit entries are canonical sorted and kept intact", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, nil)
		plan, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, basePlan, true, explicitFile, false, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if plan.ApprovalArgument != canonicalExplicit {
			t.Fatalf("argument = %s, want canonical %s", plan.ApprovalArgument, canonicalExplicit)
		}
		args := installerDeploymentArgs(t, plan)
		arg, found := approvalArgumentFromArgs(args)
		if !found || arg != canonicalExplicit {
			t.Fatalf("rendered argument = %q (%t), want %s", arg, found, canonicalExplicit)
		}
		if strings.Contains(strings.Join(args, " "), explicitFile) {
			t.Fatalf("rendered arguments carry the local approval path: %v", args)
		}
		var input approval.Input
		if err := json.Unmarshal([]byte(arg), &input); err != nil {
			t.Fatalf("decode rendered argument: %v", err)
		}
		if !reflect.DeepEqual(input.Entries, approval.CanonicalEntries([]approval.Entry{entryA, entryB})) {
			t.Fatalf("rendered entries = %+v, want the two canonical entries", input.Entries)
		}
	})

	t.Run("upgrade omitted reuses a valid ledger revision and list", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, existingLedger)
		plan, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, basePlan, false, "", true, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		wantArg, _ := approval.CanonicalInput(approval.Input{Revision: "2", Entries: approval.CanonicalEntries([]approval.Entry{entryA, entryB})})
		if plan.ApprovalArgument != wantArg || plan.ApprovalLedgerMigration || plan.ApprovalLedgerInit != nil {
			t.Fatalf("plan = %+v, want unchanged revision 2 argument", plan)
		}
	})

	t.Run("upgrade explicit replacement increments revision", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, existingLedger)
		plan, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, basePlan, true, emptyFile, true, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if plan.ApprovalArgument != `{"revision":"3","entries":[]}` {
			t.Fatalf("argument = %s, want revision 3 empty list", plan.ApprovalArgument)
		}
	})

	t.Run("legacy upgrade migration keeps empty argument and flags ledger initialization", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, map[string]string{ControllerRuntimeConfigKey: "[]"})
		plan, status, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, basePlan, false, "", true, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if status.State != ApprovalStateLegacyUninitialized || plan.ApprovalArgument != "" || !plan.ApprovalLedgerMigration || plan.ApprovalLedgerInit != nil {
			t.Fatalf("plan = %+v, status = %+v, want legacy migration", plan, status)
		}
	})

	t.Run("retry with a valid ledger keeps its argument", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, existingLedger)
		plan, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, basePlan, false, "", false, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		wantArg, _ := approval.CanonicalInput(approval.Input{Revision: "2", Entries: approval.CanonicalEntries([]approval.Entry{entryA, entryB})})
		if plan.ApprovalArgument != wantArg || plan.ApprovalLedgerMigration {
			t.Fatalf("plan = %+v, want retained ledger argument", plan)
		}
	})
}

func TestPreflightSharedClassDeleteApprovals__checksUpgradeTargetCapabilityIndependentlyOfArgument(t *testing.T) {
	supported := digestOf("a")
	unknown := digestOf("d")
	unsupported := digestOf("b")
	index := ParseCapabilityIndex(capabilitiesJSON(t,
		capabilityRecord(supported, true), capabilityRecord(unsupported, false)))
	emptyFile := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyFile, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write empty approvals: %v", err)
	}
	validZero := validLedgerData(t, "0", nil, map[string]string{}, nil)
	legacyRegistration := map[string]string{ControllerRuntimeConfigKey: "[]"}

	t.Run("supported target at revision zero omits the argument", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, validZero)
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + supported}
		got, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if got.ApprovalArgument != "" || got.ApprovalLedgerMigration || got.ApprovalLedgerInit != nil {
			t.Fatalf("plan = %+v, want no rendered argument at revision 0", got)
		}
	})

	t.Run("supported target on legacy migration omits the argument", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, legacyRegistration)
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + supported}
		got, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if got.ApprovalArgument != "" || !got.ApprovalLedgerMigration {
			t.Fatalf("plan = %+v, want legacy migration without rendered argument", got)
		}
	})

	t.Run("unknown target refuses even when approvals are omitted at revision zero", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, validZero)
		kubeFrom, dynamicFrom := len(kube.Actions()), len(dynamic.Actions())
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + unknown}
		_, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index)
		if err == nil || !strings.Contains(err.Error(), approval.CodeUnsupported) {
			t.Fatalf("preflight error = %v, want %s", err, approval.CodeUnsupported)
		}
		if writes := clusterWrites(kube, dynamic, kubeFrom, dynamicFrom); writes != 0 {
			t.Fatalf("refused upgrade wrote %d cluster objects", writes)
		}
	})

	t.Run("unknown target refuses explicit empty approvals", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, validZero)
		kubeFrom, dynamicFrom := len(kube.Actions()), len(dynamic.Actions())
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + unknown}
		_, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, true, emptyFile, true, index)
		if err == nil || !strings.Contains(err.Error(), approval.CodeUnsupported) {
			t.Fatalf("preflight error = %v, want %s", err, approval.CodeUnsupported)
		}
		if writes := clusterWrites(kube, dynamic, kubeFrom, dynamicFrom); writes != 0 {
			t.Fatalf("refused upgrade wrote %d cluster objects", writes)
		}
	})

	t.Run("unsupported target refuses a rendered parameter", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, validZero)
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + unsupported}
		if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, true, emptyFile, true, index); err == nil || !strings.Contains(err.Error(), approval.CodeUnsupported) {
			t.Fatalf("explicit empty approvals on unsupported target = %v, want %s", err, approval.CodeUnsupported)
		}
	})

	t.Run("unsupported target without a parameter is refused", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, legacyRegistration)
		kubeFrom, dynamicFrom := len(kube.Actions()), len(dynamic.Actions())
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + unsupported}
		_, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index)
		if err == nil || !strings.Contains(err.Error(), approval.CodeUnsupported) {
			t.Fatalf("unsupported target without a parameter = %v, want %s", err, approval.CodeUnsupported)
		}
		if writes := clusterWrites(kube, dynamic, kubeFrom, dynamicFrom); writes != 0 {
			t.Fatalf("refused upgrade wrote %d cluster objects", writes)
		}
	})

	t.Run("supported target explicit empty approvals renders revision one", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, validZero)
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + supported}
		got, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, true, emptyFile, true, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if got.ApprovalArgument != `{"revision":"1","entries":[]}` {
			t.Fatalf("argument = %q, want revision 1 empty list", got.ApprovalArgument)
		}
	})
}

// TestPreflightSharedClassDeleteApprovals__cleanInstallDoesNotAdmitUnregisteredDigest
// pins ADM-C-73: a clean install with an unregistered digest continues through
// the existing preflight for omitted approvals, an explicit empty list and a
// non-empty list; status afterwards keeps the digest and reports unknown and
// invalid rather than granting capability.
func TestPreflightSharedClassDeleteApprovals__cleanInstallDoesNotAdmitUnregisteredDigest(t *testing.T) {
	known := digestOf("a")
	unregistered := digestOf("e")
	index := ParseCapabilityIndex(capabilitiesJSON(t, capabilityRecord(known, true)))
	entry := approvalEntry("shop", "demo-widgets", "widgets", "widgets", unregistered)
	explicitFile := filepath.Join(t.TempDir(), "explicit.json")
	encoded, err := json.Marshal([]approval.Entry{entry})
	if err != nil {
		t.Fatalf("encode entries: %v", err)
	}
	if err := os.WriteFile(explicitFile, encoded, 0o600); err != nil {
		t.Fatalf("write explicit approvals: %v", err)
	}
	emptyFile := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyFile, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write empty approvals: %v", err)
	}
	canonicalEntries, err := approval.CanonicalInput(approval.Input{Revision: "1", Entries: []approval.Entry{entry}})
	if err != nil {
		t.Fatalf("canonical non-empty approvals: %v", err)
	}
	plan := Plan{
		Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner",
		Image: "ghcr.io/a@" + unregistered, Applications: []string{"shop"},
	}
	cases := []struct {
		name         string
		explicit     bool
		file         string
		wantPresent  bool
		wantArgument string
	}{
		{"omitted", false, "", false, ""},
		{"explicit empty", true, emptyFile, true, `{"revision":"1","entries":[]}`},
		{"explicit entries", true, explicitFile, true, canonicalEntries},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			kube, dynamic := approvalClients(t, nil, nil)
			got, status, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, testCase.explicit, testCase.file, false, index)
			if err != nil {
				t.Fatalf("clean install with unregistered digest was refused: %v", err)
			}
			if status.State != ApprovalStateLegacyUninitialized || got.ApprovalLedgerInit == nil ||
				got.ApprovalLedgerInit.LastAcceptedRevision != "0" || len(got.ApprovalLedgerInit.Entries) != 0 {
				t.Fatalf("plan = %+v, status = %+v, want a clean install that initializes an empty revision 0 ledger", got, status)
			}
			args := installerDeploymentArgs(t, got)
			value, present := approvalArgumentFromArgs(args)
			if present != testCase.wantPresent {
				t.Fatalf("rendered args = %v, approval parameter present = %v, want %v", args, present, testCase.wantPresent)
			}
			if present && value != testCase.wantArgument {
				t.Fatalf("rendered approval parameter = %q, want %q", value, testCase.wantArgument)
			}
			if got.ApprovalArgument != testCase.wantArgument {
				t.Fatalf("plan approval argument = %q, want %q", got.ApprovalArgument, testCase.wantArgument)
			}
			parameterCount := 0
			for _, arg := range args {
				if strings.HasPrefix(arg, "-shared-class-delete-approvals=") {
					parameterCount++
				}
				if strings.Contains(arg, explicitFile) || strings.Contains(arg, emptyFile) {
					t.Fatalf("rendered args leaked the local approval file path: %v", args)
				}
			}
			expectedParameters := 0
			if testCase.wantPresent {
				expectedParameters = 1
			}
			if parameterCount != expectedParameters {
				t.Fatalf("approval parameter count = %d, want %d (args %v)", parameterCount, expectedParameters, args)
			}
			registration := renderedRegistrationData(t, got)
			initialLedger, ledgerPresent, err := approval.ParseLedger(registration)
			if err != nil || !ledgerPresent || initialLedger.LastAcceptedRevision != "0" || len(initialLedger.Entries) != 0 {
				t.Fatalf("rendered registration ledger = %+v (present %v, err %v), want an initialized empty revision 0 ledger", initialLedger, ledgerPresent, err)
			}
			deployedKube, deployedDynamic := approvalClients(t, approvalDeployment("ghcr.io/a@"+unregistered), registration)
			after, err := ReadInstallationStatus(context.Background(), deployedKube, deployedDynamic, DefaultNamespace, index)
			if err != nil {
				t.Fatalf("read status after install: %v", err)
			}
			if after.State != ApprovalStateInvalid || after.ControllerImageDigest != unregistered ||
				after.ControllerSupport != ControllerUnknown || after.LastAcceptedRevision != nil ||
				len(after.Entries) != 0 || len(after.ApprovalDiagnostics) != 0 {
				t.Fatalf("status after install = %+v, want invalid with the digest retained and unknown support", after)
			}
		})
	}
}

func TestInitializeApprovalLedger__writesRevisionZeroOnceAndReadsBackUncertainWrites(t *testing.T) {
	data := map[string]string{ControllerRuntimeConfigKey: "[]"}
	_, dynamic := approvalClients(t, nil, data)
	if err := InitializeApprovalLedger(context.Background(), dynamic, DefaultNamespace); err != nil {
		t.Fatalf("initialize approval ledger: %v", err)
	}
	updated, err := dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace(DefaultNamespace).Get(context.Background(), ControllerRuntimeConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read updated registration: %v", err)
	}
	registration, _, err := unstructured.NestedStringMap(updated.Object, "data")
	if err != nil {
		t.Fatalf("decode updated registration: %v", err)
	}
	ledger, present, err := approval.ParseLedger(registration)
	if err != nil || !present || ledger.LastAcceptedRevision != "0" || len(ledger.Entries) != 0 {
		t.Fatalf("registration ledger = %+v (%v), want revision 0", ledger, err)
	}
	if registration[ControllerRuntimeConfigKey] != "[]" {
		t.Fatalf("controllers key = %q, want preserved", registration[ControllerRuntimeConfigKey])
	}
	if registration[approval.DiagnosticsKey] != "[]" {
		t.Fatalf("diagnostics = %q, want []", registration[approval.DiagnosticsKey])
	}

	beforeUpdates := 0
	for _, action := range dynamic.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "configmaps" {
			beforeUpdates++
		}
	}
	if err := InitializeApprovalLedger(context.Background(), dynamic, DefaultNamespace); err != nil {
		t.Fatalf("second initialize: %v", err)
	}
	afterUpdates := 0
	for _, action := range dynamic.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "configmaps" {
			afterUpdates++
		}
	}
	if afterUpdates != beforeUpdates {
		t.Fatalf("repeated initialization wrote the ledger again: %d -> %d updates", beforeUpdates, afterUpdates)
	}

	_, corruptDynamic := approvalClients(t, nil, corruptLedgerData())
	if err := InitializeApprovalLedger(context.Background(), corruptDynamic, DefaultNamespace); err == nil {
		t.Fatal("InitializeApprovalLedger overwrote a corrupt ledger")
	}

	_, missingDynamic := approvalClients(t, nil, nil)
	if err := InitializeApprovalLedger(context.Background(), missingDynamic, DefaultNamespace); err == nil {
		t.Fatal("InitializeApprovalLedger accepted a missing run registration")
	}

	_, uncertainDynamic := approvalClients(t, nil, map[string]string{ControllerRuntimeConfigKey: "[]"})
	resource := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	uncertainDynamic.PrependReactor("update", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object := action.(clienttesting.UpdateAction).GetObject().(*unstructured.Unstructured)
		if err := uncertainDynamic.Tracker().Update(resource, object, DefaultNamespace); err != nil {
			return true, nil, err
		}
		return true, nil, errors.New("update response lost")
	})
	if err := InitializeApprovalLedger(context.Background(), uncertainDynamic, DefaultNamespace); err != nil {
		t.Fatalf("uncertain write was not accepted after read-back: %v", err)
	}
	readBack, err := uncertainDynamic.Resource(resource).Namespace(DefaultNamespace).Get(context.Background(), ControllerRuntimeConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read back uncertain update: %v", err)
	}
	readData, _, _ := unstructured.NestedStringMap(readBack.Object, "data")
	if ledger, present, parseErr := approval.ParseLedger(readData); parseErr != nil || !present || ledger.LastAcceptedRevision != "0" {
		t.Fatalf("read-back ledger = %+v (%v), want revision 0", ledger, parseErr)
	}

	_, failedDynamic := approvalClients(t, nil, map[string]string{ControllerRuntimeConfigKey: "[]"})
	failedDynamic.PrependReactor("update", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("update refused")
	})
	if err := InitializeApprovalLedger(context.Background(), failedDynamic, DefaultNamespace); err == nil {
		t.Fatal("InitializeApprovalLedger hid an update failure whose read-back still had no ledger")
	}
}

func TestRenderInstallerDeployment__carriesTheApprovalArgumentAsOneParameter(t *testing.T) {
	plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner"}
	if _, found := approvalArgumentFromArgs(installerDeploymentArgs(t, plan)); found {
		t.Fatal("plan without approvals rendered the approval argument")
	}
	plan.ApprovalArgument = `{"revision":"1","entries":[]}`
	args := installerDeploymentArgs(t, plan)
	value, found := approvalArgumentFromArgs(args)
	if !found || value != plan.ApprovalArgument {
		t.Fatalf("rendered args = %v, want one -shared-class-delete-approvals parameter", args)
	}
}

func TestUpgrade__migratesLedgerBeforeDefinitionsAndLeavesResidentRegistrationsAlone(t *testing.T) {
	world := newUpgradeWorld(t)
	resource := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	registration := approvalConfigMap(map[string]string{ControllerRuntimeConfigKey: "[]"})
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": CredentialBindingConfigMap, "namespace": upgradeNamespace},
		"data":       map[string]any{CredentialBindingConfigKey: "[]", "resident": "keep"},
	}}
	if _, err := world.controlPlane.Resource(resource).Namespace(upgradeNamespace).Create(context.Background(), registration, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed run registration: %v", err)
	}
	if _, err := world.controlPlane.Resource(resource).Namespace(upgradeNamespace).Create(context.Background(), binding, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed credential bindings: %v", err)
	}
	world.config.Plan.ApprovalLedgerMigration = true
	world.config.Plan.ApprovalArgument = `{"revision":"1","entries":[]}`
	result, err := Upgrade(context.Background(), world.config)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	migration := world.order.first("control-plane/configmaps")
	definition := world.order.first("definition/")
	if migration < 0 || definition < 0 || migration > definition {
		t.Fatalf("write order = %v, want ledger migration before definitions", world.order.steps)
	}
	registrationObject, err := world.controlPlane.Resource(resource).Namespace(upgradeNamespace).Get(context.Background(), ControllerRuntimeConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read registration after upgrade: %v", err)
	}
	registrationData, _, _ := unstructured.NestedStringMap(registrationObject.Object, "data")
	if ledger, present, err := approval.ParseLedger(registrationData); err != nil || !present || ledger.LastAcceptedRevision != "0" {
		t.Fatalf("registration ledger = %+v (%v), want revision 0", ledger, err)
	}
	if registrationData[ControllerRuntimeConfigKey] != "[]" {
		t.Fatalf("controllers = %q, want preserved", registrationData[ControllerRuntimeConfigKey])
	}
	bindingObject, err := world.controlPlane.Resource(resource).Namespace(upgradeNamespace).Get(context.Background(), CredentialBindingConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read credential bindings after upgrade: %v", err)
	}
	bindingData, _, _ := unstructured.NestedStringMap(bindingObject.Object, "data")
	if bindingData["resident"] != "keep" || bindingData[CredentialBindingConfigKey] != "[]" {
		t.Fatalf("credential bindings = %v, want resident data preserved", bindingData)
	}
	for _, object := range result.Objects {
		if strings.HasSuffix(object, "/configmaps/"+ControllerRuntimeConfigMap) ||
			strings.HasSuffix(object, "/configmaps/"+CredentialBindingConfigMap) {
			t.Fatalf("upgrade reported replacing a resident-owned registration: %s", object)
		}
	}
}

func TestPreflightSharedClassDeleteApprovals__keepsInstalledApplicationScopeOnUpgrade(t *testing.T) {
	supported := digestOf("a")
	index := ParseCapabilityIndex(capabilitiesJSON(t, capabilityRecord(supported, true)))
	entry := approvalEntry("shop", "demo-widgets", "widgets", "widgets", supported)
	encoded, err := json.Marshal([]approval.Entry{entry})
	if err != nil {
		t.Fatalf("encode approval: %v", err)
	}
	file := filepath.Join(t.TempDir(), "approvals.json")
	if err := os.WriteFile(file, encoded, 0o600); err != nil {
		t.Fatalf("write approval file: %v", err)
	}
	ledger := validLedgerData(t, "1", []approval.Entry{entry}, map[string]string{entry.CanonicalKey(): approval.StateActive}, nil)
	kube, dynamic := approvalClients(t, nil, ledger)
	installer := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: InstallerServiceAccount, Namespace: DefaultNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: InstallerServiceAccount,
			Args: []string{"--namespace", DefaultNamespace, "--application", "shop", "--application=shop"},
		}}}}},
	}
	if _, err := kube.AppsV1().Deployments(DefaultNamespace).Create(context.Background(), installer, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed installer deployment: %v", err)
	}
	plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + supported}

	upgraded, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index)
	if err != nil {
		t.Fatalf("upgrade preflight with installed application scope: %v", err)
	}
	if !reflect.DeepEqual(upgraded.Applications, []string{"shop"}) {
		t.Fatalf("applications = %v, want the installed application namespace", upgraded.Applications)
	}
	if !strings.Contains(upgraded.ApprovalArgument, `"revision":"1"`) {
		t.Fatalf("argument = %s, want the retained ledger revision", upgraded.ApprovalArgument)
	}

	replaced, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, true, file, true, index)
	if err != nil {
		t.Fatalf("explicit upgrade preflight with application namespace: %v", err)
	}
	if want := `{"revision":"2"`; !strings.HasPrefix(replaced.ApprovalArgument, want) {
		t.Fatalf("argument = %s, want revision 2", replaced.ApprovalArgument)
	}
}

func TestPreflightSharedClassDeleteApprovals__externalFormKeepsExistingBehavior(t *testing.T) {
	plan := Plan{Mode: ModeExternal, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/a@" + digestOf("a"), Applications: []string{"shop"}}
	empty := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(empty, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write empty approvals: %v", err)
	}
	nonEmpty := filepath.Join(t.TempDir(), "entry.json")
	entry := approvalEntry("shop", "demo-widgets", "widgets", "widgets", digestOf("a"))
	encoded, _ := json.Marshal([]approval.Entry{entry})
	if err := os.WriteFile(nonEmpty, encoded, 0o600); err != nil {
		t.Fatalf("write non-empty approvals: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside.json")
	outsideEntry := approvalEntry("elsewhere", "demo-widgets", "widgets", "widgets", digestOf("a"))
	outsideJSON, _ := json.Marshal([]approval.Entry{outsideEntry})
	if err := os.WriteFile(outside, outsideJSON, 0o600); err != nil {
		t.Fatalf("write outside approvals: %v", err)
	}

	fakesKube, fakesDynamic := approvalClients(t, nil, nil)
	kubeFrom, dynamicFrom := len(fakesKube.Actions()), len(fakesDynamic.Actions())
	if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), fakesKube, fakesDynamic, plan, false, "", true, CapabilityIndex{}); err != nil {
		t.Fatalf("external omitted approvals refused: %v", err)
	}
	if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), fakesKube, fakesDynamic, plan, true, empty, true, CapabilityIndex{}); err != nil {
		t.Fatalf("external empty approvals refused: %v", err)
	}
	if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), fakesKube, fakesDynamic, plan, true, nonEmpty, true, CapabilityIndex{}); err == nil || !strings.Contains(err.Error(), approval.CodeUnsupported) {
		t.Fatalf("external non-empty approvals error = %v, want %s", err, approval.CodeUnsupported)
	}
	if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), fakesKube, fakesDynamic, plan, true, outside, true, CapabilityIndex{}); err == nil || !strings.Contains(err.Error(), approval.CodeNamespaceDenied) {
		t.Fatalf("external out-of-scope approvals error = %v, want %s", err, approval.CodeNamespaceDenied)
	}
	if writes := clusterWrites(fakesKube, fakesDynamic, kubeFrom, dynamicFrom); writes != 0 {
		t.Fatalf("external preflight wrote %d cluster objects", writes)
	}
}
