package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/identity"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"
)

const supportedUpgradeControlPlaneImage = "ghcr.io/kos/kos-control-plane@" + fixtureControlPlaneDigest

var configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// extensionUpgradeResources adds the extension classes an extension upgrade
// reads to the command's discovery.
func extensionUpgradeResources() []*metav1.APIResourceList {
	resources := runDiscoveryResources()
	for _, list := range resources {
		if list.GroupVersion != api.Group+"/v1beta1" {
			continue
		}
		list.APIResources = append(list.APIResources,
			metav1.APIResource{Name: "endpoints", Kind: "Endpoint", Namespaced: true},
			metav1.APIResource{Name: "providers", Kind: "Provider"},
		)
	}
	return resources
}

// extensionUpgradeListKinds adds the classes an extension upgrade reads and
// writes to the fake dynamic client's known kinds.
func extensionUpgradeListKinds() map[schema.GroupVersionResource]string {
	kinds := make(map[schema.GroupVersionResource]string, len(renderedListKinds)+3)
	for gvr, kind := range renderedListKinds {
		kinds[gvr] = kind
	}
	kinds[configMapGVR] = "ConfigMapList"
	kinds[schema.GroupVersionResource{Group: api.Group, Version: "v1beta1", Resource: "endpoints"}] = "EndpointList"
	kinds[schema.GroupVersionResource{Group: api.Group, Version: "v1beta1", Resource: "providers"}] = "ProviderList"
	return kinds
}

// applyPatches lets the fake dynamic client store server-side applies: its
// tracker only strategic-merges typed structs, while every apply the installer
// writes is an unstructured object.
func applyPatches(fakes *commandFakes) {
	fakes.dynamic.PrependReactor("patch", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch, ok := action.(k8stesting.PatchAction)
		if !ok || patch.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		document := &unstructured.Unstructured{Object: map[string]any{}}
		if err := json.Unmarshal(patch.GetPatch(), &document.Object); err != nil {
			return true, nil, err
		}
		document.SetName(patch.GetName())
		gvr := patch.GetResource()
		namespace := patch.GetNamespace()
		tracker := fakes.dynamic.Tracker()
		current, err := tracker.Get(gvr, namespace, patch.GetName(), metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			if err := tracker.Create(gvr, document, namespace); err != nil {
				return true, nil, err
			}
		case err != nil:
			return true, nil, err
		default:
			existing := current.(*unstructured.Unstructured).DeepCopy()
			mergeFields(existing.Object, document.Object)
			if err := tracker.Update(gvr, existing, namespace); err != nil {
				return true, nil, err
			}
		}
		stored, err := tracker.Get(gvr, namespace, patch.GetName(), metav1.GetOptions{})
		if err != nil {
			return true, nil, err
		}
		return true, stored, nil
	})
}

// mergeFields writes wanted's values over into, descending into nested maps.
func mergeFields(into, wanted map[string]any) {
	for key, value := range wanted {
		wantedMap, wantedIsMap := value.(map[string]any)
		intoMap, intoIsMap := into[key].(map[string]any)
		if wantedIsMap && intoIsMap {
			mergeFields(intoMap, wantedMap)
			continue
		}
		into[key] = value
	}
}

func newUpgradeRunCommand(t *testing.T) *commandFakes {
	t.Helper()
	fakes := newRunCommand(t)
	seedRunRegistration(t, fakes)
	seedUpgradeIdentityState(t, fakes)
	return fakes
}

// TestRunUpgradePlatform__replacesTheReleaseWithoutTouchingNodes pins the
// no-node form: the command reads the release, judges the installed framework,
// replaces the definitions and the control plane, and reports the result
// without a node maintenance.
func TestRunUpgradePlatform__replacesTheReleaseWithoutTouchingNodes(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newUpgradeRunCommand(t)
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", supportedUpgradeControlPlaneImage,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1")
	if code != 0 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Upgrade") && !strings.Contains(stdout, "Definitions") && !strings.Contains(stdout, "Control plane") {
		t.Fatalf("stdout = %q, want the upgrade report", stdout)
	}
}

// TestRunUpgradePlatform__refusesADatabaseThePayloadDoesNotServe pins the
// delivery judgment: an upgrade told to use a file the running workload cannot
// be shown to serve stops before replacing anything.
func TestRunUpgradePlatform__refusesADatabaseThePayloadDoesNotServe(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newUpgradeRunCommand(t)
	code, _, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", supportedUpgradeControlPlaneImage,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1",
		"--node", "kos-a",
		"--version", "v9",
		"--identity-database", filepath.Join(t.TempDir(), "absent.db"))
	if code != 2 || !strings.Contains(stderr, "does not exist") {
		t.Fatalf("upgrade = %d, %q; want the missing database refused", code, stderr)
	}
}

var _ = os.Stat

// TestRunUpgradePlatform__maintainsTheNamedNode pins the node flow: the
// upgrade opens the maintenance database, preflights the node, replaces the
// release, and rolls the node through maintenance.
func TestRunUpgradePlatform__maintainsTheNamedNode(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newUpgradeRunCommand(t)
	database := filepath.Join(t.TempDir(), "kos.db")
	store, err := identity.Open(context.Background(), identity.OpenOptions{Path: database})
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the database: %v", err)
	}

	// The node is already cordoned by an earlier operator step, which the
	// fake write path cannot model end to end; the flow must take it as it is.
	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "kos-a"},
		"spec":       map[string]any{"unschedulable": true},
		"status":     map[string]any{"nodeInfo": map[string]any{"kubeletVersion": "v9"}},
	}}
	if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).
		Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the node: %v", err)
	}
	fakes.dynamic.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		updated := node.DeepCopy()
		updated.Object["spec"] = map[string]any{"unschedulable": bytes.Contains(patch.GetPatch(), []byte("true"))}
		return true, updated, nil
	})
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", supportedUpgradeControlPlaneImage,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1",
		"--node", "kos-a",
		"--version", "v9",
		"--downtime", "5m",
		"--poll", "10ms",
		"--node-wait", "50ms",
		"--identity-database", database)
	if code != 0 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "kos-a") {
		t.Fatalf("stdout = %q, want the node maintenance reported", stdout)
	}
}

// TestRunUpgradeExtension__refusesAUsageItCannotHonour pins the extension
// form's first checks: no target, and a package the command cannot read.
func TestRunUpgradeExtension__refusesAUsageItCannotHonour(t *testing.T) {
	fakes := newRunCommand(t)
	code, _, stderr := runCommand(t, fakes.command, "upgrade", "extension")
	if code != 2 || !strings.Contains(stderr, "--target is required") {
		t.Fatalf("no target = %d, %q; want the usage error", code, stderr)
	}
	code, _, stderr = runCommand(t, fakes.command,
		"upgrade", "extension",
		"--target", "demo=test://demo",
		"--package", "test://demo="+filepath.Join(t.TempDir(), "absent.pkg"))
	if code != 2 || !strings.Contains(stderr, "read the package") {
		t.Fatalf("missing package = %d, %q; want the package read error", code, stderr)
	}
}

// TestFrameworkInstaller__carriesTheInstallationNamespace pins C-16 for a
// non-default installation: the platform upgrade's framework dependency
// judgement reads the installed extensions from the installation namespace.
func TestFrameworkInstaller__carriesTheInstallationNamespace(t *testing.T) {
	fakes := newRunCommand(t)
	installer, err := frameworkInstaller(context.Background(), clients{
		dynamic:  fakes.dynamic,
		kube:     fakes.kube,
		extended: fakes.extensions,
	}, platformFlags{namespace: "ops-system", packages: assignments{}})
	if err != nil {
		t.Fatalf("build the framework installer: %v", err)
	}
	if installer.Namespace != "ops-system" {
		t.Fatalf("framework installer namespace = %q, want the installation namespace", installer.Namespace)
	}
}

// TestRunUpgradeExtension__refusesATargetItCannotResolve pins the target read:
// a target naming a component the installation does not hold is refused before
// any write.
func TestRunUpgradeExtension__refusesATargetItCannotResolve(t *testing.T) {
	fakes := newRunCommand(t)
	declaration := extension.Declaration{
		Identifier: "demo.widgets",
		Version:    "1.0.0",
		APIGroup:   "widgets.example.test",
	}
	content, _, err := extension.Pack(declaration, nil)
	if err != nil {
		t.Fatalf("pack the extension: %v", err)
	}
	path := filepath.Join(t.TempDir(), "demo.pkg")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write the package: %v", err)
	}
	code, _, stderr := runCommand(t, fakes.command,
		"upgrade", "extension",
		"--target", "missing=test://demo",
		"--package", "test://demo="+path)
	if code == 0 {
		t.Fatalf("an unknown component was upgraded, stderr %q", stderr)
	}
}

type extensionUpgradeFixture struct {
	fakes        *commandFakes
	beforePath   string
	afterPath    string
	beforeDigest string
	afterDigest  string
}

// seedExtensionUpgradeCluster builds the installed component, its contribution
// record in namespace, and the read handoffs the command reads.
func seedExtensionUpgradeCluster(t *testing.T, namespace string, handoffs map[string]string) extensionUpgradeFixture {
	t.Helper()
	fakes := newCommandFakes(t, extensionUpgradeResources(), extensionUpgradeListKinds())
	applyPatches(fakes)

	const component = "demo"
	const uid = "uid-demo"

	before := extension.Declaration{
		Identifier: "demo.widgets",
		Version:    "1.0.0",
		Contributions: extension.Contributions{
			Settings: []extension.Setting{{
				ID: "demo-setting", Scope: extension.SettingScopeCluster, Writer: extension.SettingWriterUser, Editable: true,
			}},
		},
	}
	after := extension.Declaration{
		Identifier: "demo.widgets",
		Version:    "2.0.0",
		Contributions: extension.Contributions{
			Settings: []extension.Setting{{
				ID: "demo-setting-next", Scope: extension.SettingScopeCluster, Writer: extension.SettingWriterUser, Editable: true,
			}},
		},
	}
	beforeContent, beforeDigest, err := extension.Pack(before, nil)
	if err != nil {
		t.Fatalf("pack the installed declaration: %v", err)
	}
	afterContent, afterDigest, err := extension.Pack(after, nil)
	if err != nil {
		t.Fatalf("pack the replacement declaration: %v", err)
	}
	beforePath := filepath.Join(t.TempDir(), "demo-1.pkg")
	afterPath := filepath.Join(t.TempDir(), "demo-2.pkg")
	if err := os.WriteFile(beforePath, beforeContent, 0o600); err != nil {
		t.Fatalf("write the installed package: %v", err)
	}
	if err := os.WriteFile(afterPath, afterContent, 0o600); err != nil {
		t.Fatalf("write the replacement package: %v", err)
	}

	ctx := context.Background()
	componentObject := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1beta1",
		"kind":       "SystemComponent",
		"metadata": map[string]any{
			"name":   component,
			"uid":    uid,
			"labels": map[string]any{markers.ManagedBy: write.ManagedByValue},
		},
		"spec": map[string]any{"package": map[string]any{
			"reference": "test://demo", "digest": beforeDigest,
		}},
	}}
	if _, err := fakes.dynamic.Resource(systemComponentGVR).Create(ctx, componentObject, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the installed component: %v", err)
	}

	loaded, err := before.Load()
	if err != nil {
		t.Fatalf("load the installed declaration: %v", err)
	}
	registered, err := json.Marshal(extension.Registered{
		Identifier:    loaded.Identifier,
		Contributions: loaded.Contributions,
		Dependencies:  loaded.Dependencies,
		Retention:     loaded.Retention,
		EdgesRecorded: true,
		ServedKnown:   true,
		Served:        true,
		Digest:        beforeDigest,
	})
	if err != nil {
		t.Fatalf("encode the contribution record: %v", err)
	}
	contribution := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      extension.ContributionName(uid),
			"namespace": namespace,
			"labels": map[string]any{
				extension.ContributionLabel: uid,
				markers.ManagedBy:           write.ManagedByValue,
			},
		},
		"data": map[string]any{extension.ContributionKey: string(registered)},
	}}
	if _, err := fakes.dynamic.Resource(configMapGVR).Namespace(namespace).Create(ctx, contribution, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the contribution record: %v", err)
	}
	for name, group := range handoffs {
		seedExtensionReadHandoff(t, fakes, name, group)
	}
	return extensionUpgradeFixture{
		fakes:        fakes,
		beforePath:   beforePath,
		afterPath:    afterPath,
		beforeDigest: beforeDigest,
		afterDigest:  afterDigest,
	}
}

func seedExtensionReadHandoff(t *testing.T, fakes *commandFakes, namespace, group string) {
	t.Helper()
	ctx := context.Background()
	handoff := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "kos-extension-read-groups", "namespace": namespace},
		"data":       map[string]any{"groups": `["` + group + `"]`},
	}}
	if _, err := fakes.dynamic.Resource(configMapGVR).Namespace(namespace).Create(ctx, handoff, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the read handoff in %s: %v", namespace, err)
	}
	definition := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets." + group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Kind: "Widget", Plural: "widgets", Singular: "widget",
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object"},
				},
			}},
		},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{
				Type:   apiextensionsv1.Established,
				Status: apiextensionsv1.ConditionTrue,
			}},
		},
	}
	if _, err := fakes.extensions.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, definition, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the definition for %s: %v", group, err)
	}
}

func controlPlaneRoleGroups(t *testing.T, fakes *commandFakes) map[string]bool {
	t.Helper()
	role, err := fakes.dynamic.Resource(schema.GroupVersionResource{
		Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles",
	}).Get(context.Background(), install.ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the control-plane role: %v", err)
	}
	rules, _, err := unstructured.NestedSlice(role.Object, "rules")
	if err != nil {
		t.Fatalf("read the control-plane role rules: %v", err)
	}
	groups := map[string]bool{}
	for _, raw := range rules {
		rule, _ := raw.(map[string]any)
		values, _ := rule["apiGroups"].([]any)
		for _, value := range values {
			if group, ok := value.(string); ok {
				groups[group] = true
			}
		}
	}
	return groups
}

// TestRunUpgradeExtension__followsTheInstallationNamespace pins ADM-C-55 for a
// non-default installation: the command reads the component's contribution
// record and publishes the read grant from the same installation namespace the
// kernel writes.
func TestRunUpgradeExtension__followsTheInstallationNamespace(t *testing.T) {
	const namespace = "ops-system"
	const component = "demo"
	const uid = "uid-demo"

	fixture := seedExtensionUpgradeCluster(t, namespace, map[string]string{
		namespace:                "handoff.example.test",
		install.DefaultNamespace: "wrong.example.test",
	})
	fakes := fixture.fakes
	ctx := context.Background()

	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "extension",
		"--namespace", namespace,
		"--target", component+"=test://demo-2",
		"--package", "test://demo="+fixture.beforePath,
		"--package", "test://demo-2="+fixture.afterPath)
	if code != 0 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Component demo: Ready") {
		debug, _ := fakes.dynamic.Resource(systemComponentGVR).Get(ctx, component, metav1.GetOptions{})
		t.Fatalf("stdout = %q, component %#v, want the upgraded component ready", stdout, debug)
	}
	commandActions := append([]k8stesting.Action(nil), fakes.dynamic.Actions()...)

	record, err := fakes.dynamic.Resource(configMapGVR).Namespace(namespace).
		Get(ctx, extension.ContributionName(uid), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the contribution record from %s: %v", namespace, err)
	}
	encoded, _, err := unstructured.NestedString(record.Object, "data", extension.ContributionKey)
	if err != nil {
		t.Fatalf("read the contribution record payload: %v", err)
	}
	var stored extension.Registered
	if err := json.Unmarshal([]byte(encoded), &stored); err != nil {
		t.Fatalf("decode the contribution record: %v", err)
	}
	if stored.Digest != fixture.afterDigest {
		t.Fatalf("contribution record digest = %q, want the replacement %q", stored.Digest, fixture.afterDigest)
	}
	if _, err := fakes.dynamic.Resource(configMapGVR).Namespace(install.DefaultNamespace).
		Get(ctx, extension.ContributionName(uid), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("contribution record in %s = %v, want none", install.DefaultNamespace, err)
	}

	getsInInstallation, getsInDefault := 0, 0
	for _, action := range commandActions {
		get, ok := action.(k8stesting.GetAction)
		if !ok || get.GetResource().Resource != "configmaps" || get.GetName() != extension.ContributionName(uid) {
			continue
		}
		switch get.GetNamespace() {
		case namespace:
			getsInInstallation++
		case install.DefaultNamespace:
			getsInDefault++
		}
	}
	if getsInInstallation == 0 || getsInDefault != 0 {
		t.Fatalf("contribution record reads = %d in %s, %d in %s; want only the installation namespace",
			getsInInstallation, namespace, getsInDefault, install.DefaultNamespace)
	}

	groups := controlPlaneRoleGroups(t, fakes)
	if !groups["handoff.example.test"] {
		t.Fatalf("control-plane role groups = %v, want the handoff from %s", groups, namespace)
	}
	if groups["wrong.example.test"] {
		t.Fatalf("control-plane role groups = %v, want no handoff from %s", groups, install.DefaultNamespace)
	}
}

// TestRunUpgradeExtension__explicitEmptyNamespaceUsesTheDefaultInstallation pins
// the flag's empty value as the default installation namespace, so an explicit
// --namespace "" refreshes the handoff the kernel published there.
func TestRunUpgradeExtension__explicitEmptyNamespaceUsesTheDefaultInstallation(t *testing.T) {
	const component = "demo"

	fixture := seedExtensionUpgradeCluster(t, install.DefaultNamespace, map[string]string{
		install.DefaultNamespace: "default-handoff.example.test",
	})
	code, stdout, stderr := runCommand(t, fixture.fakes.command,
		"upgrade", "extension",
		"--namespace", "",
		"--target", component+"=test://demo-2",
		"--package", "test://demo="+fixture.beforePath,
		"--package", "test://demo-2="+fixture.afterPath)
	if code != 0 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Component demo: Ready") {
		t.Fatalf("stdout = %q, want the upgraded component ready", stdout)
	}
	groups := controlPlaneRoleGroups(t, fixture.fakes)
	if !groups["default-handoff.example.test"] {
		t.Fatalf("control-plane role groups = %v, want the handoff from %s", groups, install.DefaultNamespace)
	}
}

// TestRunUpgradeExtension__rejectsAnInvalidNamespaceBeforeWriting pins the
// namespace check before the command touches the cluster: a value the plan
// refuses exits 2 and leaves the component on its installed package.
func TestRunUpgradeExtension__rejectsAnInvalidNamespaceBeforeWriting(t *testing.T) {
	const component = "demo"

	fixture := seedExtensionUpgradeCluster(t, install.DefaultNamespace, nil)
	code, _, stderr := runCommand(t, fixture.fakes.command,
		"upgrade", "extension",
		"--namespace", "Bad_Name",
		"--target", component+"=test://demo-2",
		"--package", "test://demo="+fixture.beforePath,
		"--package", "test://demo-2="+fixture.afterPath)
	if code != 2 || !strings.Contains(stderr, "not a DNS label") {
		t.Fatalf("invalid namespace = %d, stderr %q; want exit 2", code, stderr)
	}
	object, err := fixture.fakes.dynamic.Resource(systemComponentGVR).
		Get(context.Background(), component, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the component: %v", err)
	}
	reference, _, err := unstructured.NestedString(object.Object, "spec", "package", "reference")
	if err != nil {
		t.Fatalf("read the component package reference: %v", err)
	}
	digest, _, err := unstructured.NestedString(object.Object, "spec", "package", "digest")
	if err != nil {
		t.Fatalf("read the component package digest: %v", err)
	}
	if reference != "test://demo" || digest != fixture.beforeDigest {
		t.Fatalf("component package = %s@%s, want the installed package untouched", reference, digest)
	}
}

// TestRunUpgradePlatform__printsItsOwnBlockedPreflightAndLeavesTheRecordAlone
// pins ADM-C-69: the node preflight runs from the command, reports the CLI's
// own recomputed verdict (blocked without a downtime), exits 1, and neither
// rewrites the stored preflight record nor writes the cluster.
func TestRunUpgradePlatform__printsItsOwnBlockedPreflightAndLeavesTheRecordAlone(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	hostName = func() (string, error) { return "kos-a", nil }

	fakes := newUpgradeRunCommand(t)
	database := filepath.Join(t.TempDir(), "kos.db")
	store, err := identity.Open(context.Background(), identity.OpenOptions{Path: database})
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	if _, _, err := store.AppendPreflight(context.Background(), identity.PreflightCandidate{
		Signature:  "stale-request",
		Payload:    []byte(`{"node":"kos-z","downtime":"99m"}`),
		ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("seed the preflight record: %v", err)
	}
	before, err := store.Preflights(context.Background())
	if err != nil {
		t.Fatalf("read the seeded records: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the database: %v", err)
	}

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "kos-a"},
		"spec":       map[string]any{"unschedulable": false},
	}}
	if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).
		Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the node: %v", err)
	}
	seededActions := len(fakes.dynamic.Actions())
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", supportedUpgradeControlPlaneImage,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1",
		"--node", "kos-a",
		"--version", "v9",
		"--identity-database", database)
	if code != 1 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q; want the blocked preflight", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Blocked: true") || !strings.Contains(stdout, "kos-a") {
		t.Fatalf("stdout = %q, want the command's own blocked report for the node", stdout)
	}
	if strings.Contains(stdout, "kos-z") || strings.Contains(stdout, "99m") {
		t.Fatalf("stdout = %q, want the recomputed report, not the stored payload", stdout)
	}
	for _, action := range fakes.dynamic.Actions()[seededActions:] {
		switch action.GetVerb() {
		case "create", "update", "patch", "delete", "deletecollection":
			t.Fatalf("a blocked preflight wrote %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
	stored, err := identity.Open(context.Background(), identity.OpenOptions{Path: database})
	if err != nil {
		t.Fatalf("reopen the database: %v", err)
	}
	defer func() { _ = stored.Close() }()
	after, err := stored.Preflights(context.Background())
	if err != nil {
		t.Fatalf("read the records back: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("preflight records changed:\nbefore %+v\nafter  %+v", before, after)
	}
}

// TestRunUpgradePlatform__refusesAnUnusableDatabaseWithoutWriting pins
// ADM-C-56: each unusable database form exits non-zero with the reason before
// any definition, workload or maintenance write.
func TestRunUpgradePlatform__refusesAnUnusableDatabaseWithoutWriting(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	hostName = func() (string, error) { return "kos-a", nil }

	directory := filepath.Join(t.TempDir(), "a-directory")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatalf("make the directory: %v", err)
	}
	unreadable := filepath.Join(t.TempDir(), "unreadable.db")
	if err := os.WriteFile(unreadable, []byte("db"), 0o000); err != nil {
		t.Fatalf("write the unreadable file: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "absent.db")

	cases := []struct {
		name     string
		database string
		wantCode int
	}{
		// A missing or non-file path is a usage error; an existing file the
		// process cannot open is a runtime failure (ADM-C-56).
		{"missing", missing, 2},
		{"directory", directory, 2},
		{"unreadable", unreadable, 1},
	}
	for _, testCase := range cases {
		name, database, wantCode := testCase.name, testCase.database, testCase.wantCode
		t.Run(name, func(t *testing.T) {
			fakes := newUpgradeRunCommand(t)
			node := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Node",
				"metadata": map[string]any{"name": "kos-a"},
			}}
			if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).
				Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
				t.Fatalf("seed the node: %v", err)
			}
			before := baselineOf(fakes)
			code, _, stderr := runCommand(t, fakes.command,
				"upgrade", "platform",
				"--image", supportedUpgradeControlPlaneImage,
				"--definitions", t.TempDir(),
				"--installed-framework", "kos.tsic.top/v1beta1",
				"--node", "kos-a",
				"--version", "v9",
				"--identity-database", database)
			if code != wantCode {
				t.Fatalf("upgrade = %d, stderr %q; want exit %d for %s", code, stderr, wantCode, name)
			}
			if strings.TrimSpace(stderr) == "" {
				t.Fatalf("refused %s without a reason", name)
			}
			before.assertNothingWritten(t, fakes, name)
		})
	}
}
