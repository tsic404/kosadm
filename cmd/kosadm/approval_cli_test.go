package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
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
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosd/pkg/approval"
)

// The digest embedded in the test fixture capability index.
const fixtureControlPlaneDigest = "sha256:f5bb6c29ded90c73ec5cb4607f1c53f4853f1c30208ac072ea301686f55b0427"

func approvalStatusFakes(t *testing.T, deployment *appsv1.Deployment, registration map[string]string) *commandFakes {
	t.Helper()
	fakes := newCommandFakes(t, runDiscoveryResources(), map[schema.GroupVersionResource]string{
		systemComponentGVR:                                      "SystemComponentList",
		{Version: "v1", Resource: "configmaps"}:                 "ConfigMapList",
		{Version: "v1", Resource: "namespaces"}:                 "NamespaceList",
		{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
	})
	if deployment != nil {
		if _, err := fakes.kube.AppsV1().Deployments(install.DefaultNamespace).Create(context.Background(), deployment, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed deployment: %v", err)
		}
	}
	if registration != nil {
		values := map[string]any{}
		for key, value := range registration {
			values[key] = value
		}
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      install.ControllerRuntimeConfigMap,
				"namespace": install.DefaultNamespace,
			},
			"data": values,
		}}
		if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
			Namespace(install.DefaultNamespace).Create(context.Background(), object, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed run registration: %v", err)
		}
	}
	return fakes
}

type approvalStatusResponse struct {
	Installation struct {
		SharedClassDeleteApprovals struct {
			State                 string                `json:"state"`
			ControllerImageDigest string                `json:"controllerImageDigest"`
			ControllerSupport     string                `json:"controllerSupport"`
			LastAcceptedRevision  *string               `json:"lastAcceptedRevision"`
			Entries               []approval.Entry      `json:"entries"`
			ApprovalDiagnostics   []approval.Diagnostic `json:"approvalDiagnostics"`
		} `json:"sharedClassDeleteApprovals"`
	} `json:"installation"`
}

func TestRunStatusJSON__reportsInstallationApprovalsStateTable(t *testing.T) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: install.ControlPlaneName, Namespace: install.DefaultNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: install.ControlPlaneName, Image: "ghcr.io/a@" + fixtureControlPlaneDigest,
		}}}}},
	}
	entry := approval.Entry{
		Component: "demo-widgets", PackageDigest: "sha256:" + strings.Repeat("a", 64),
		Controller: "widgets", Group: "widgets.example.test", Resource: "widgets", Namespace: "shop",
	}
	diagnostic := approval.Diagnostic{
		Revision: "1", Code: approval.CodeNotServed, Component: entry.Component,
		RequestedPackageDigest: entry.PackageDigest, Controller: entry.Controller,
		Group: entry.Group, Resource: entry.Resource, Namespace: entry.Namespace,
		Verb: "delete", ObservedAt: "2026-12-20T00:00:00Z",
	}
	ledgerData, err := approval.LedgerData(approval.Ledger{
		LastAcceptedRevision: "1", Entries: []approval.Entry{entry},
		States: map[string]string{entry.CanonicalKey(): approval.StatePending}, Bindings: []approval.Binding{},
	})
	if err != nil {
		t.Fatalf("render ledger: %v", err)
	}
	ledgerData[approval.DiagnosticsKey] = approval.DiagnosticsJSON([]approval.Diagnostic{diagnostic})
	ledgerData[install.ControllerRuntimeConfigKey] = "[]"

	fakes := approvalStatusFakes(t, deployment, ledgerData)
	code, stdout, stderr := runCommand(t, fakes.command, "status", "--output", "json")
	if code != 0 {
		t.Fatalf("status --output json = %d, stderr %q", code, stderr)
	}
	var response approvalStatusResponse
	if err := json.Unmarshal([]byte(stdout), &response); err != nil {
		t.Fatalf("decode status JSON %q: %v", stdout, err)
	}
	got := response.Installation.SharedClassDeleteApprovals
	if got.State != install.ApprovalStateReady || got.ControllerImageDigest != fixtureControlPlaneDigest ||
		got.ControllerSupport != install.ControllerSupported {
		t.Fatalf("status = %+v, want ready with the measured digest and supported", got)
	}
	if got.LastAcceptedRevision == nil || *got.LastAcceptedRevision != "1" {
		t.Fatalf("lastAcceptedRevision = %v, want 1", got.LastAcceptedRevision)
	}
	if len(got.Entries) != 1 || got.Entries[0] != entry {
		t.Fatalf("entries = %+v, want %+v", got.Entries, entry)
	}
	if len(got.ApprovalDiagnostics) != 1 || got.ApprovalDiagnostics[0] != diagnostic {
		t.Fatalf("diagnostics = %+v, want %+v", got.ApprovalDiagnostics, diagnostic)
	}

	t.Run("clean installation is legacy-uninitialized", func(t *testing.T) {
		clean := approvalStatusFakes(t, nil, nil)
		code, stdout, stderr := runCommand(t, clean.command, "status", "--output", "json")
		if code != 0 {
			t.Fatalf("clean status = %d, stderr %q", code, stderr)
		}
		var empty approvalStatusResponse
		if err := json.Unmarshal([]byte(stdout), &empty); err != nil {
			t.Fatalf("decode clean status %q: %v", stdout, err)
		}
		got := empty.Installation.SharedClassDeleteApprovals
		if got.State != install.ApprovalStateLegacyUninitialized || got.ControllerImageDigest != "" ||
			got.ControllerSupport != install.ControllerUnknown || got.LastAcceptedRevision == nil ||
			*got.LastAcceptedRevision != "0" || len(got.Entries) != 0 || len(got.ApprovalDiagnostics) != 0 {
			t.Fatalf("clean status = %+v", got)
		}
		raw := map[string]any{}
		if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
			t.Fatalf("decode raw status: %v", err)
		}
		installation := raw["installation"].(map[string]any)
		object := installation["sharedClassDeleteApprovals"].(map[string]any)
		if _, ok := object["lastAcceptedRevision"]; !ok {
			t.Fatalf("status JSON lacks lastAcceptedRevision: %s", stdout)
		}
		if entries, ok := object["entries"].([]any); !ok || len(entries) != 0 {
			t.Fatalf("entries = %#v, want []", object["entries"])
		}
		if diagnostics, ok := object["approvalDiagnostics"].([]any); !ok || len(diagnostics) != 0 {
			t.Fatalf("approvalDiagnostics = %#v, want []", object["approvalDiagnostics"])
		}
	})
}

func TestRunStatusJSON__failsWithoutJSONOnApprovalReadErrors(t *testing.T) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: install.ControlPlaneName, Namespace: install.DefaultNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: install.ControlPlaneName, Image: "ghcr.io/a@" + fixtureControlPlaneDigest,
		}}}}},
	}
	validRegistration := map[string]string{
		approval.RevisionKey: "0", approval.EntriesKey: "[]",
		approval.StatesKey: "{}", approval.BindingsKey: "[]", approval.DiagnosticsKey: "[]",
		install.ControllerRuntimeConfigKey: "[]",
	}
	cases := []struct {
		name         string
		deployment   *appsv1.Deployment
		registration map[string]string
		kubeErr      error
		dynamicErr   error
	}{
		{
			name: "deployment forbidden", deployment: deployment, registration: validRegistration,
			kubeErr: apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, install.ControlPlaneName, errors.New("denied")),
		},
		{
			name: "deployment server error", deployment: deployment, registration: validRegistration,
			kubeErr: apierrors.NewInternalError(errors.New("unavailable")),
		},
		{
			name: "registration forbidden", deployment: deployment, registration: validRegistration,
			dynamicErr: apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, install.ControllerRuntimeConfigMap, errors.New("denied")),
		},
		{
			name: "registration server error", deployment: deployment, registration: validRegistration,
			dynamicErr: apierrors.NewInternalError(errors.New("unavailable")),
		},
		{
			name: "registration missing while deployment exists", deployment: deployment,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fakes := approvalStatusFakes(t, testCase.deployment, testCase.registration)
			if testCase.kubeErr != nil {
				fakes.kube.Clientset.PrependReactor("get", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, testCase.kubeErr
				})
			}
			if testCase.dynamicErr != nil {
				fakes.dynamic.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, testCase.dynamicErr
				})
			}
			code, stdout, _ := runCommand(t, fakes.command, "status", "--output", "json")
			if code == 0 {
				t.Fatalf("status succeeded, want a read failure")
			}
			if strings.TrimSpace(stdout) != "" {
				t.Fatalf("stdout = %q, want no status JSON on a read error", stdout)
			}
		})
	}
}

// TestRunStatusJSON__ignoresAnExternalCapabilityIndexFile pins ADM-C-73: a
// same-named JSON file in the working directory cannot add a digest to the
// verdict; the embedded index remains the only source.
func TestRunStatusJSON__ignoresAnExternalCapabilityIndexFile(t *testing.T) {
	unregistered := "sha256:" + strings.Repeat("e", 64)
	directory := t.TempDir()
	external := []byte(`[{"digest":"` + unregistered + `","shared-class-delete-approvals/v1":true}]`)
	if err := os.WriteFile(filepath.Join(directory, "capability_index.json"), external, 0o600); err != nil {
		t.Fatalf("write external index: %v", err)
	}
	t.Chdir(directory)
	t.Setenv("KOSADM_CAPABILITY_INDEX", filepath.Join(directory, "capability_index.json"))
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: install.ControlPlaneName, Namespace: install.DefaultNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: install.ControlPlaneName, Image: "ghcr.io/a@" + unregistered,
		}}}}},
	}
	ledgerData, err := approval.LedgerData(approval.Ledger{
		LastAcceptedRevision: "0", Entries: []approval.Entry{}, States: map[string]string{}, Bindings: []approval.Binding{},
	})
	if err != nil {
		t.Fatalf("render ledger: %v", err)
	}
	ledgerData[install.ControllerRuntimeConfigKey] = "[]"
	fakes := approvalStatusFakes(t, deployment, ledgerData)
	code, stdout, stderr := runCommand(t, fakes.command, "status", "--output", "json")
	if code != 0 {
		t.Fatalf("status = %d, stderr %q", code, stderr)
	}
	var response approvalStatusResponse
	if err := json.Unmarshal([]byte(stdout), &response); err != nil {
		t.Fatalf("decode status JSON %q: %v", stdout, err)
	}
	got := response.Installation.SharedClassDeleteApprovals
	if got.State != install.ApprovalStateInvalid || got.ControllerImageDigest != unregistered ||
		got.ControllerSupport != install.ControllerUnknown || got.LastAcceptedRevision != nil ||
		len(got.Entries) != 0 || len(got.ApprovalDiagnostics) != 0 {
		t.Fatalf("status = %+v, want invalid with unknown support from the embedded index", got)
	}
}

func TestRunInstallApprovals__refusesPreflightFailuresBeforeAnyWrite(t *testing.T) {
	dir := t.TempDir()
	invalid := filepath.Join(dir, "invalid.json")
	oversize := filepath.Join(dir, "oversize.json")
	outside := filepath.Join(dir, "outside.json")
	if err := os.WriteFile(invalid, []byte(`[{"component":"demo-widgets"}]`), 0o600); err != nil {
		t.Fatalf("write invalid approval: %v", err)
	}
	if err := os.WriteFile(oversize, []byte(strings.Repeat(" ", approval.MaxJSONBytes+1)+"[]"), 0o600); err != nil {
		t.Fatalf("write oversize approval: %v", err)
	}
	outsideEntry := approval.Entry{
		Component: "demo-widgets", PackageDigest: "sha256:" + strings.Repeat("a", 64),
		Controller: "widgets", Group: "widgets.example.test", Resource: "widgets", Namespace: "elsewhere",
	}
	outsideJSON, _ := json.Marshal([]approval.Entry{outsideEntry})
	if err := os.WriteFile(outside, outsideJSON, 0o600); err != nil {
		t.Fatalf("write outside approval: %v", err)
	}
	cases := []struct {
		name     string
		args     []string
		wantCode string
	}{
		{
			name: "duplicate parameter",
			args: []string{
				"--shared-class-delete-approvals", invalid,
				"--shared-class-delete-approvals", invalid,
			},
			wantCode: approval.CodeInvalid,
		},
		{
			name:     "unreadable file",
			args:     []string{"--shared-class-delete-approvals", filepath.Join(dir, "missing.json")},
			wantCode: approval.CodeUnreadable,
		},
		{
			name:     "invalid fields",
			args:     []string{"--shared-class-delete-approvals", invalid},
			wantCode: approval.CodeInvalid,
		},
		{
			name:     "oversize file",
			args:     []string{"--shared-class-delete-approvals", oversize},
			wantCode: approval.CodeInvalid,
		},
		{
			name:     "namespace outside installation",
			args:     []string{"--shared-class-delete-approvals", outside},
			wantCode: approval.CodeNamespaceDenied,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fakes := newRunCommand(t)
			baseline := baselineOf(fakes)
			args := []string{
				"install",
				"--definitions", t.TempDir(),
				"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
				"--application", "shop",
			}
			args = append(args, testCase.args...)
			code, _, stderr := runCommand(t, fakes.command, args...)
			if code == 0 || !strings.Contains(stderr, testCase.wantCode) {
				t.Fatalf("install = %d, stderr %q; want non-zero carrying %s", code, stderr, testCase.wantCode)
			}
			assertNoClusterWrites(t, fakes, baseline)

			code, stdout, statusErr := runCommand(t, fakes.command, "status", "--output", "json")
			if code != 0 {
				t.Fatalf("status = %d, stderr %q", code, statusErr)
			}
			var response approvalStatusResponse
			if err := json.Unmarshal([]byte(stdout), &response); err != nil {
				t.Fatalf("decode status: %v", err)
			}
			if state := response.Installation.SharedClassDeleteApprovals.State; state != install.ApprovalStateLegacyUninitialized {
				t.Fatalf("state after refused install = %q, want legacy-uninitialized", state)
			}
		})
	}
}

func TestRunInstallApprovals__rendersCanonicalParameterAndCreatesRevisionZeroLedger(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newRunCommand(t)
	entry := approval.Entry{
		Component: "demo-widgets", PackageDigest: "sha256:" + strings.Repeat("a", 64),
		Controller: "widgets", Group: "widgets.example.test", Resource: "widgets", Namespace: "shop",
	}
	file := filepath.Join(t.TempDir(), "approvals.json")
	encoded, _ := json.Marshal([]approval.Entry{entry})
	if err := os.WriteFile(file, encoded, 0o600); err != nil {
		t.Fatalf("write approval file: %v", err)
	}
	code, stdout, stderr := runCommand(t, fakes.command,
		"install",
		"--definitions", t.TempDir(),
		"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
		"--application", "shop",
		"--shared-class-delete-approvals", file)
	if code != 0 {
		t.Fatalf("install = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	wantArgument, err := approval.CanonicalInput(approval.Input{Revision: "1", Entries: []approval.Entry{entry}})
	if err != nil {
		t.Fatalf("canonical input: %v", err)
	}
	deployment, err := fakes.dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).
		Namespace(install.DefaultNamespace).Get(context.Background(), install.InstallerServiceAccount, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read authorize-reads deployment: %v", err)
	}
	var argument string
	found := false
	containers, foundContainers, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || !foundContainers {
		t.Fatalf("decode authorize-reads containers: %v", err)
	}
	for _, rawContainer := range containers {
		container := rawContainer.(map[string]any)
		if name, _ := container["name"].(string); name != install.InstallerServiceAccount {
			continue
		}
		args, _, _ := unstructured.NestedStringSlice(container, "args")
		for _, arg := range args {
			if strings.Contains(arg, file) {
				t.Fatalf("rendered argument carries the local path %q: %v", file, args)
			}
			if strings.HasPrefix(arg, "-shared-class-delete-approvals=") {
				argument = strings.TrimPrefix(arg, "-shared-class-delete-approvals=")
				found = true
			}
		}
	}
	if !found || argument != wantArgument {
		t.Fatalf("rendered argument = %q (%t), want %s", argument, found, wantArgument)
	}
	registration, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace(install.DefaultNamespace).Get(context.Background(), install.ControllerRuntimeConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read run registration: %v", err)
	}
	data, _, err := unstructured.NestedStringMap(registration.Object, "data")
	if err != nil {
		t.Fatalf("decode run registration: %v", err)
	}
	ledger, present, err := approval.ParseLedger(data)
	if err != nil || !present || ledger.LastAcceptedRevision != "0" || len(ledger.Entries) != 0 {
		t.Fatalf("initial ledger = %+v present=%v err=%v, want revision 0 empty", ledger, present, err)
	}
}

func TestRunApprovalFlag__missingFileFailsWithInvalidCodeAndNoWrites(t *testing.T) {
	installArgs := func(flag ...string) []string {
		args := []string{
			"install",
			"--definitions", t.TempDir(),
			"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
			"--application", "shop",
		}
		return append(args, flag...)
	}
	upgradeArgs := func(flag ...string) []string {
		args := []string{
			"upgrade", "platform",
			"--image", "ghcr.io/kos/kos-control-plane@" + fixtureControlPlaneDigest,
			"--definitions", t.TempDir(),
			"--installed-framework", "kos.tsic.top/v1beta1",
		}
		return append(args, flag...)
	}
	approvalFile := filepath.Join(t.TempDir(), "approvals.json")
	if err := os.WriteFile(approvalFile, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write approval file: %v", err)
	}
	cases := []struct {
		name string
		args []string
	}{
		{name: "install bare option", args: installArgs("--shared-class-delete-approvals")},
		{name: "install empty assigned value", args: installArgs("--shared-class-delete-approvals=")},
		{name: "install empty separate value", args: installArgs("--shared-class-delete-approvals", "")},
		{name: "install duplicate option", args: installArgs("--shared-class-delete-approvals", approvalFile, "--shared-class-delete-approvals", approvalFile)},
		{name: "upgrade platform bare option", args: upgradeArgs("--shared-class-delete-approvals")},
		{name: "upgrade platform empty assigned value", args: upgradeArgs("--shared-class-delete-approvals=")},
		{name: "upgrade platform empty separate value", args: upgradeArgs("--shared-class-delete-approvals", "")},
		{name: "upgrade platform duplicate option", args: upgradeArgs("--shared-class-delete-approvals", approvalFile, "--shared-class-delete-approvals", approvalFile)},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fakes := newRunCommand(t)
			if strings.HasPrefix(testCase.name, "upgrade") {
				seedRunRegistration(t, fakes)
			}
			baseline := baselineOf(fakes)
			code, _, stderr := runCommand(t, fakes.command, testCase.args...)
			if code == 0 || !strings.Contains(stderr, approval.CodeInvalid) {
				t.Fatalf("command = %d, stderr %q; want non-zero carrying %s", code, stderr, approval.CodeInvalid)
			}
			assertNoClusterWrites(t, fakes, baseline)
		})
	}
}

func TestValidateApprovalFlagShape__matchesGoFlagParsing(t *testing.T) {
	newSet := func() *flag.FlagSet {
		set := flag.NewFlagSet("test", flag.ContinueOnError)
		set.Bool("external", false, "")
		set.String("owner", "", "")
		set.Var(&repeated{}, "application", "")
		var approvals approvalFileFlag
		set.Var(&approvals, "shared-class-delete-approvals", "")
		return set
	}
	cases := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "hyphen-leading file", args: []string{"--shared-class-delete-approvals", "-approvals.json"}},
		{name: "assigned hyphen-leading file", args: []string{"--shared-class-delete-approvals=-approvals.json"}},
		{name: "other option consumes the flag-looking token", args: []string{"--owner", "--shared-class-delete-approvals"}},
		{name: "other option consumes the value before the flag", args: []string{"--application", "shop", "--shared-class-delete-approvals", "-approvals.json"}},
		{name: "boolean option does not consume the next token", args: []string{"--external", "--shared-class-delete-approvals", "-approvals.json"}},
		{name: "terminator ends parsing", args: []string{"--", "--shared-class-delete-approvals"}},
		{name: "positional ends parsing", args: []string{"positional", "--shared-class-delete-approvals"}},
		{name: "missing file", args: []string{"--shared-class-delete-approvals"}, wantErr: true},
		{name: "empty assigned value", args: []string{"--shared-class-delete-approvals="}, wantErr: true},
		{name: "empty separate value", args: []string{"--shared-class-delete-approvals", ""}, wantErr: true},
		{name: "duplicate", args: []string{"--shared-class-delete-approvals", "a.json", "--shared-class-delete-approvals", "b.json"}, wantErr: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateApprovalFlagShape(newSet(), testCase.args)
			if testCase.wantErr && (err == nil || !strings.Contains(err.Error(), approval.CodeInvalid)) {
				t.Fatalf("validateApprovalFlagShape(%v) = %v, want %s", testCase.args, err, approval.CodeInvalid)
			}
			if !testCase.wantErr && err != nil {
				t.Fatalf("validateApprovalFlagShape(%v) = %v, want nil", testCase.args, err)
			}
		})
	}
}

func renderedApprovalArgument(t *testing.T, fakes *commandFakes) (string, bool) {
	t.Helper()
	deployment, err := fakes.dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).
		Namespace(install.DefaultNamespace).Get(context.Background(), install.InstallerServiceAccount, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read authorize-reads deployment: %v", err)
	}
	containers, found, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		t.Fatalf("decode authorize-reads containers: %v", err)
	}
	for _, rawContainer := range containers {
		container := rawContainer.(map[string]any)
		if name, _ := container["name"].(string); name != install.InstallerServiceAccount {
			continue
		}
		args, _, _ := unstructured.NestedStringSlice(container, "args")
		for _, arg := range args {
			if strings.HasPrefix(arg, "-shared-class-delete-approvals=") {
				return strings.TrimPrefix(arg, "-shared-class-delete-approvals="), true
			}
		}
	}
	return "", false
}

func TestRunApprovalFlag__acceptsLegalFileNamesAndStopsWhereTheParserStops(t *testing.T) {
	originalHost := hostName
	t.Cleanup(func() { hostName = originalHost })
	hostName = func() (string, error) { return "kos-a", nil }
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "-approvals.json"), []byte("[]"), 0o600); err != nil {
		t.Fatalf("write hyphen-leading approval file: %v", err)
	}
	originalDirectory, err := os.Getwd()
	if err != nil {
		t.Fatalf("read working directory: %v", err)
	}
	if err := os.Chdir(directory); err != nil {
		t.Fatalf("enter approval file directory: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(originalDirectory) })

	t.Run("install reads a hyphen-leading FILE", func(t *testing.T) {
		fakes := newRunCommand(t)
		code, stdout, stderr := runCommand(t, fakes.command,
			"install",
			"--definitions", t.TempDir(),
			"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
			"--application", "shop",
			"--shared-class-delete-approvals", "-approvals.json")
		if code != 0 {
			t.Fatalf("install = %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		argument, found := renderedApprovalArgument(t, fakes)
		if !found || argument != `{"revision":"1","entries":[]}` {
			t.Fatalf("rendered argument = %q (%t), want the explicit empty list", argument, found)
		}
	})

	t.Run("upgrade platform reads a hyphen-leading FILE", func(t *testing.T) {
		fakes := newUpgradeRunCommand(t)
		code, stdout, stderr := runCommand(t, fakes.command,
			"upgrade", "platform",
			"--image", "ghcr.io/kos/kos-control-plane@"+fixtureControlPlaneDigest,
			"--definitions", t.TempDir(),
			"--installed-framework", "kos.tsic.top/v1beta1",
			"--shared-class-delete-approvals", "-approvals.json")
		if code != 0 {
			t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		argument, found := renderedApprovalArgument(t, fakes)
		if !found || argument != `{"revision":"1","entries":[]}` {
			t.Fatalf("rendered argument = %q (%t), want the explicit empty list", argument, found)
		}
	})

	t.Run("another option consumes the approval-looking token", func(t *testing.T) {
		fakes := newRunCommand(t)
		code, stdout, stderr := runCommand(t, fakes.command,
			"install",
			"--definitions", t.TempDir(),
			"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
			"--application", "shop",
			"--owner", "--shared-class-delete-approvals")
		if code != 0 {
			t.Fatalf("install = %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		if argument, found := renderedApprovalArgument(t, fakes); found {
			t.Fatalf("rendered approval argument %q from a value consumed by --owner", argument)
		}
	})

	t.Run("terminator stops approval flag scanning", func(t *testing.T) {
		fakes := newRunCommand(t)
		code, stdout, stderr := runCommand(t, fakes.command,
			"install",
			"--definitions", t.TempDir(),
			"--identity-database", filepath.Join(t.TempDir(), "kos.db"),
			"--application", "shop",
			"--",
			"--shared-class-delete-approvals", "-approvals.json")
		if code != 0 {
			t.Fatalf("install = %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		if argument, found := renderedApprovalArgument(t, fakes); found {
			t.Fatalf("rendered approval argument %q after --", argument)
		}
	})
}

func corruptApprovalRegistration() map[string]string {
	return map[string]string{
		install.ControllerRuntimeConfigKey: "[]",
		approval.RevisionKey:               "1",
		approval.EntriesKey:                "{",
		approval.StatesKey:                 "{}",
		approval.BindingsKey:               "[]",
		approval.DiagnosticsKey:            "[]",
	}
}

func seedSupportedUpgradeApprovalCluster(t *testing.T, fakes *commandFakes, registration map[string]string) {
	t.Helper()
	seedUpgradeIdentityState(t, fakes)
	image := "ghcr.io/kos/kos-control-plane@" + fixtureControlPlaneDigest
	deployments := []*appsv1.Deployment{
		{
			ObjectMeta: metav1.ObjectMeta{Name: install.ControlPlaneName, Namespace: install.DefaultNamespace},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: install.ControlPlaneName, Image: image,
			}}}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: install.InstallerServiceAccount, Namespace: install.DefaultNamespace},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: install.InstallerServiceAccount, Args: []string{"--application", "shop"},
			}}}}},
		},
	}
	for _, deployment := range deployments {
		if _, err := fakes.kube.AppsV1().Deployments(install.DefaultNamespace).Create(context.Background(), deployment, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed deployment %s: %v", deployment.Name, err)
		}
	}
	values := map[string]any{}
	for key, value := range registration {
		values[key] = value
	}
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      install.ControllerRuntimeConfigMap,
			"namespace": install.DefaultNamespace,
		},
		"data": values,
	}}
	if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace(install.DefaultNamespace).Create(context.Background(), object, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed run registration: %v", err)
	}
}

func validApprovalRegistration(t *testing.T, entry approval.Entry) map[string]string {
	t.Helper()
	data, err := approval.LedgerData(approval.Ledger{
		LastAcceptedRevision: "1",
		Entries:              []approval.Entry{entry},
		States:               map[string]string{entry.CanonicalKey(): approval.StatePending},
		Bindings:             []approval.Binding{},
	})
	if err != nil {
		t.Fatalf("render valid approval ledger: %v", err)
	}
	data[install.ControllerRuntimeConfigKey] = "[]"
	data[approval.DiagnosticsKey] = "[]"
	return data
}

func TestRunUpgradePlatformApprovals__controlsForRefusingCorruptLedgerBeforeAnyWrite(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	entry := approval.Entry{
		Component: "demo-widgets", PackageDigest: "sha256:" + strings.Repeat("a", 64),
		Controller: "widgets", Group: "widgets.example.test", Resource: "widgets", Namespace: "shop",
	}
	approvalFile := filepath.Join(t.TempDir(), "approvals.json")
	encoded, err := json.Marshal([]approval.Entry{entry})
	if err != nil {
		t.Fatalf("encode approvals: %v", err)
	}
	if err := os.WriteFile(approvalFile, encoded, 0o600); err != nil {
		t.Fatalf("write approval file: %v", err)
	}
	image := "ghcr.io/kos/kos-control-plane@" + fixtureControlPlaneDigest
	baseUpgradeArgs := func() []string {
		return []string{
			"upgrade", "platform",
			"--image", image,
			"--definitions", t.TempDir(),
			"--installed-framework", "kos.tsic.top/v1beta1",
		}
	}

	t.Run("valid ledger and explicit approvals pass preflight", func(t *testing.T) {
		fakes := newRunCommand(t)
		seedSupportedUpgradeApprovalCluster(t, fakes, validApprovalRegistration(t, entry))
		args := append(baseUpgradeArgs(), "--shared-class-delete-approvals", approvalFile)
		code, stdout, stderr := runCommand(t, fakes.command, args...)
		if code != 0 {
			t.Fatalf("otherwise-valid upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})

	t.Run("valid ledger and omitted approvals pass preflight", func(t *testing.T) {
		fakes := newRunCommand(t)
		seedSupportedUpgradeApprovalCluster(t, fakes, validApprovalRegistration(t, entry))
		code, stdout, stderr := runCommand(t, fakes.command, baseUpgradeArgs()...)
		if code != 0 {
			t.Fatalf("otherwise-valid upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})

	corruptCases := []struct {
		name     string
		explicit bool
	}{
		{name: "explicit valid approvals", explicit: true},
		{name: "omitted approvals", explicit: false},
	}
	for _, testCase := range corruptCases {
		t.Run("corrupt ledger "+testCase.name, func(t *testing.T) {
			fakes := newRunCommand(t)
			corrupt := corruptApprovalRegistration()
			seedSupportedUpgradeApprovalCluster(t, fakes, corrupt)
			baseline := baselineOf(fakes)
			args := baseUpgradeArgs()
			if testCase.explicit {
				args = append(args, "--shared-class-delete-approvals", approvalFile)
			}
			code, stdout, stderr := runCommand(t, fakes.command, args...)
			if code == 0 || !strings.Contains(stderr, approval.CodeInvalid) {
				t.Fatalf("upgrade = %d, stdout %q, stderr %q; want non-zero carrying %s", code, stdout, stderr, approval.CodeInvalid)
			}
			assertNoClusterWrites(t, fakes, baseline)

			code, stdout, stderr = runCommand(t, fakes.command, "status", "--output", "json")
			if code != 0 {
				t.Fatalf("status = %d, stderr %q", code, stderr)
			}
			var response approvalStatusResponse
			if err := json.Unmarshal([]byte(stdout), &response); err != nil {
				t.Fatalf("decode status JSON %q: %v", stdout, err)
			}
			got := response.Installation.SharedClassDeleteApprovals
			if got.State != install.ApprovalStateInvalid || got.ControllerImageDigest != fixtureControlPlaneDigest ||
				got.ControllerSupport != install.ControllerSupported || got.LastAcceptedRevision != nil ||
				len(got.Entries) != 0 || len(got.ApprovalDiagnostics) != 0 {
				t.Fatalf("status = %+v, want invalid with digest %s, supported, null revision, empty arrays", got, fixtureControlPlaneDigest)
			}
			raw := map[string]any{}
			if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
				t.Fatalf("decode raw status: %v", err)
			}
			object := raw["installation"].(map[string]any)["sharedClassDeleteApprovals"].(map[string]any)
			if revision, ok := object["lastAcceptedRevision"]; !ok || revision != nil {
				t.Fatalf("lastAcceptedRevision = %#v (present=%t), want JSON null", revision, ok)
			}
			if entries, ok := object["entries"].([]any); !ok || len(entries) != 0 {
				t.Fatalf("entries = %#v, want []", object["entries"])
			}
			if diagnostics, ok := object["approvalDiagnostics"].([]any); !ok || len(diagnostics) != 0 {
				t.Fatalf("approvalDiagnostics = %#v, want []", object["approvalDiagnostics"])
			}

			registrationAfter, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
				Namespace(install.DefaultNamespace).Get(context.Background(), install.ControllerRuntimeConfigMap, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("read retained registration: %v", err)
			}
			dataAfter, _, err := unstructured.NestedStringMap(registrationAfter.Object, "data")
			if err != nil {
				t.Fatalf("decode retained registration: %v", err)
			}
			if !reflect.DeepEqual(dataAfter, corrupt) {
				t.Fatalf("registration data = %v, want unchanged %v", dataAfter, corrupt)
			}
			deploymentAfter, err := fakes.kube.AppsV1().Deployments(install.DefaultNamespace).Get(context.Background(), install.ControlPlaneName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("read retained deployment: %v", err)
			}
			if len(deploymentAfter.Spec.Template.Spec.Containers) != 1 ||
				deploymentAfter.Spec.Template.Spec.Containers[0].Image != image {
				t.Fatalf("deployment containers = %+v, want the original workload unchanged", deploymentAfter.Spec.Template.Spec.Containers)
			}
			installerAfter, err := fakes.kube.AppsV1().Deployments(install.DefaultNamespace).Get(context.Background(), install.InstallerServiceAccount, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("read retained installer deployment: %v", err)
			}
			if len(installerAfter.Spec.Template.Spec.Containers) != 1 ||
				!reflect.DeepEqual(installerAfter.Spec.Template.Spec.Containers[0].Args, []string{"--application", "shop"}) {
				t.Fatalf("installer containers = %+v, want the original workload template unchanged", installerAfter.Spec.Template.Spec.Containers)
			}
		})
	}
}

// TestRunUpgradePlatformApprovals__requiresAPinnedTargetImage pins ADM-C-71's
// formal upgrade surface: the command must name a digest-pinned target image
// before any write, and a valid digest the embedded index cannot confirm is
// still refused without writes.
func TestRunUpgradePlatformApprovals__requiresAPinnedTargetImage(t *testing.T) {
	baseArgs := func() []string {
		return []string{
			"upgrade", "platform",
			"--definitions", t.TempDir(),
			"--installed-framework", "kos.tsic.top/v1beta1",
		}
	}
	t.Run("omitted image", func(t *testing.T) {
		fakes := newUpgradeRunCommand(t)
		baseline := baselineOf(fakes)
		code, stdout, stderr := runCommand(t, fakes.command, baseArgs()...)
		if code == 0 || !strings.Contains(stderr, "--image is required") {
			t.Fatalf("upgrade = %d, stdout %q, stderr %q; want the missing image refused", code, stdout, stderr)
		}
		assertNoClusterWrites(t, fakes, baseline)
	})
	t.Run("tag-only image", func(t *testing.T) {
		fakes := newUpgradeRunCommand(t)
		baseline := baselineOf(fakes)
		args := append(baseArgs(), "--image", "ghcr.io/kos/kos-control-plane:v0.1.0")
		code, stdout, stderr := runCommand(t, fakes.command, args...)
		if code == 0 || !strings.Contains(stderr, "--image must pin") {
			t.Fatalf("upgrade = %d, stdout %q, stderr %q; want the unpinned image refused", code, stdout, stderr)
		}
		assertNoClusterWrites(t, fakes, baseline)
	})
	t.Run("unknown digest", func(t *testing.T) {
		fakes := newUpgradeRunCommand(t)
		baseline := baselineOf(fakes)
		unknown := "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("e", 64)
		args := append(baseArgs(), "--image", unknown)
		code, stdout, stderr := runCommand(t, fakes.command, args...)
		if code == 0 || !strings.Contains(stderr, approval.CodeUnsupported) {
			t.Fatalf("upgrade = %d, stdout %q, stderr %q; want the unknown target refused with %s", code, stdout, stderr, approval.CodeUnsupported)
		}
		assertNoClusterWrites(t, fakes, baseline)
	})
}
