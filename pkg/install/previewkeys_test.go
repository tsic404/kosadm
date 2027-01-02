package install

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/credential"
	"github.com/tsic404/kosd/pkg/instance"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"

	"github.com/tsic404/kosadm/pkg/previewkeys"
)

// provisionedPreviewSecret builds a compliant Secret through the production
// provisioner, for seeding a cluster that already holds a ring.
func provisionedPreviewSecret(t *testing.T, namespace string) *unstructured.Unstructured {
	t.Helper()
	secretResource := renderedGVR("secrets")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{secretResource: "SecretList"})
	if _, err := previewkeys.Ensure(context.Background(), client, namespace, nil); err != nil {
		t.Fatalf("provision a seed ring: %v", err)
	}
	secret, err := client.Resource(secretResource).Namespace(namespace).
		Get(context.Background(), previewkeys.SecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the seed ring: %v", err)
	}
	return secret
}

// previewSecretOf reads the installation's preview key Secret.
func previewSecretOf(t *testing.T, client dynamic.Interface, namespace string) *unstructured.Unstructured {
	t.Helper()
	secret, err := client.Resource(renderedGVR("secrets")).Namespace(namespace).
		Get(context.Background(), previewkeys.SecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read Secret %s/%s: %v", namespace, previewkeys.SecretName, err)
	}
	return secret
}

// secretOf reads one named Secret from the cluster.
func secretOf(t *testing.T, client dynamic.Interface, namespace, name string) *unstructured.Unstructured {
	t.Helper()
	secret, err := client.Resource(renderedGVR("secrets")).Namespace(namespace).
		Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read Secret %s/%s: %v", namespace, name, err)
	}
	return secret
}

// coreSecretOf converts an installed Secret without adding or replacing any
// field, so a consumer sees exactly what the installer left in the cluster.
func coreSecretOf(t *testing.T, client dynamic.Interface, namespace, name string) *corev1.Secret {
	t.Helper()
	var typed corev1.Secret
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(secretOf(t, client, namespace, name).Object, &typed); err != nil {
		t.Fatalf("convert Secret %s/%s: %v", namespace, name, err)
	}
	return &typed
}

// previewRingRaw returns the stored keyring.json bytes.
func previewRingRaw(t *testing.T, secret *unstructured.Unstructured) []byte {
	t.Helper()
	encoded, found, err := unstructured.NestedString(secret.Object, "data", previewkeys.DataKey)
	if err != nil || !found {
		t.Fatalf("Secret has no usable %s: found=%t err=%v", previewkeys.DataKey, found, err)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode %s: %v", previewkeys.DataKey, err)
	}
	return raw
}

// unownedPreviewSecret builds a same-name Secret the installation did not
// label, holding data it did not write.
func unownedPreviewSecret(namespace, payload string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": previewkeys.SecretName, "namespace": namespace},
		"data":       map[string]any{previewkeys.DataKey: base64.StdEncoding.EncodeToString([]byte(payload))},
	}}
}

// previewSecretFixture builds a same-name Secret either owned by the
// installation or belonging to someone else.
func previewSecretFixture(namespace, payload string, owned bool) *unstructured.Unstructured {
	secret := unownedPreviewSecret(namespace, payload)
	if owned {
		secret.SetLabels(map[string]string{markers.ManagedBy: write.ManagedByValue})
	}
	return secret
}

// assertSecretUntouched checks that a same-name Secret the installation does
// not own still holds its writer's payload and carries no installation marker.
func assertSecretUntouched(t *testing.T, client dynamic.Interface, namespace, wantPayload string) {
	t.Helper()
	secret := previewSecretOf(t, client, namespace)
	if got := secret.GetLabels()[markers.ManagedBy]; got != "" {
		t.Fatalf("the unowned Secret was stamped with managed-by=%q", got)
	}
	encoded, _, _ := unstructured.NestedString(secret.Object, "data", previewkeys.DataKey)
	if want := base64.StdEncoding.EncodeToString([]byte(wantPayload)); encoded != want {
		t.Fatalf("the unowned Secret payload = %q, want %q", encoded, want)
	}
}

// roleAllows evaluates one Role's rules the way an API server's authorizer
// does: a rule matches when its groups, resources and verbs carry the
// request (or the wildcard) and, when it names resourceNames, the requested
// object name is among them. Combining the rules is what makes the test
// meaningful: a Role can look read-only per rule while another rule grants
// the same object a write.
func roleAllows(t *testing.T, role *unstructured.Unstructured, verb, resource, name string) bool {
	t.Helper()
	for _, raw := range nestedSlice(t, role, "rules") {
		rule, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if !matchesAny(stringsOf(rule["apiGroups"]), "") ||
			!matchesAny(stringsOf(rule["resources"]), resource) ||
			!matchesAny(stringsOf(rule["verbs"]), verb) {
			continue
		}
		names := stringsOf(rule["resourceNames"])
		if len(names) > 0 && !containsString(names, name) {
			continue
		}
		return true
	}
	return false
}

// matchesAny reports whether a rule field carries the requested value or the
// wildcard.
func matchesAny(values []string, want string) bool {
	for _, value := range values {
		if value == "*" || value == want {
			return true
		}
	}
	return false
}

// roleBindingOf returns the rendered RoleBinding for the control-plane Role in
// one namespace.
func roleBindingOf(t *testing.T, documents []Document, namespace string) *unstructured.Unstructured {
	t.Helper()
	for _, document := range documents {
		if document.GVR.Resource != "rolebindings" || document.Object.GetName() != ControlPlaneName ||
			document.Object.GetNamespace() != namespace {
			continue
		}
		return document.Object
	}
	t.Fatalf("rendered no %s RoleBinding in namespace %s", ControlPlaneName, namespace)
	return nil
}

// assertFreshPreviewRing checks the initial ring shape and that kosd's own
// reader accepts it (KOSD-C-140).
func assertFreshPreviewRing(t *testing.T, secret *unstructured.Unstructured) instance.PreviewKeyring {
	t.Helper()
	raw := previewRingRaw(t, secret)
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("keyring.json is not an object: %v", err)
	}
	for _, field := range []string{"active", "keys", "retiring", "lastRotation"} {
		if _, ok := document[field]; !ok {
			t.Fatalf("keyring.json misses %q: %s", field, raw)
		}
	}
	if got := string(document["retiring"]); got != "{}" {
		t.Fatalf("fresh retiring = %s, want {}", got)
	}
	if got := string(document["lastRotation"]); got != "null" {
		t.Fatalf("fresh lastRotation = %s, want null", got)
	}
	parsed, err := instance.ParsePreviewKeyring(raw, string(secret.GetUID()), secret.GetResourceVersion())
	if err != nil {
		t.Fatalf("kosd rejects the provisioned ring: %v", err)
	}
	if parsed.Active == "" {
		t.Fatal("active key ID is empty")
	}
	if len(parsed.Keys) != 1 {
		t.Fatalf("fresh ring holds %d keys, want 1", len(parsed.Keys))
	}
	if len(parsed.Keys[parsed.Active]) != 32 {
		t.Fatalf("active key is %d bytes, want 32", len(parsed.Keys[parsed.Active]))
	}
	if len(parsed.Retiring) != 0 {
		t.Fatalf("fresh retiring = %v, want empty", parsed.Retiring)
	}
	if parsed.LastRotation != nil {
		t.Fatalf("fresh lastRotation = %+v, want nil", parsed.LastRotation)
	}
	return parsed
}

// TestInstall__provisionsThePreviewKeyRing pins KOSD-C-140's owner clause: the
// installation identity creates the dedicated Secret with a compliant initial
// ring and leaves an existing ring untouched on a re-run.
func TestInstall__provisionsThePreviewKeyRing(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	runner := fixture.build(t, plan)
	if result, err := runner.Install(context.Background()); err != nil || !result.Completed {
		t.Fatalf("install = %+v, %v", result, err)
	}

	secret := previewSecretOf(t, fixture.dynamic, plan.Namespace)
	assertFreshPreviewRing(t, secret)
	if got := secret.GetLabels()[markers.ManagedBy]; got != write.ManagedByValue {
		t.Fatalf("preview Secret managed-by label = %q, want %q", got, write.ManagedByValue)
	}
	if got := secret.Object["type"]; got != "Opaque" {
		t.Fatalf("preview Secret type = %v, want Opaque", got)
	}
	before := append([]byte(nil), previewRingRaw(t, secret)...)

	if result, err := runner.Install(context.Background()); err != nil || !result.Completed {
		t.Fatalf("re-install = %+v, %v", result, err)
	}
	after := previewRingRaw(t, previewSecretOf(t, fixture.dynamic, plan.Namespace))
	if !bytes.Equal(before, after) {
		t.Fatalf("re-install replaced the preview key ring:\nbefore=%s\nafter=%s", before, after)
	}
}

// TestInstall__rejectsAnUnownedPreviewKeyRing pins KOSD-C-140's ownership
// boundary: a same-name Secret without the installation's marker is never
// adopted, overwritten or labelled.
func TestInstall__rejectsAnUnownedPreviewKeyRing(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	fixture.objects = []runtime.Object{unownedPreviewSecret(plan.Namespace, "someone-else")}
	result, err := fixture.build(t, plan).Install(context.Background())
	if err == nil || !errors.Is(err, previewkeys.ErrSecretUnowned) {
		t.Fatalf("install = %+v, %v, want ErrSecretUnowned", result, err)
	}
	assertSecretUntouched(t, fixture.dynamic, plan.Namespace, "someone-else")
}

// TestInstallExternal__provisionsThePreviewKeyRingInTheControlPlaneCluster pins
// where the external form keeps the ring: the control-plane namespace in the
// cluster that runs the control-plane replicas.
func TestInstallExternal__provisionsThePreviewKeyRingInTheControlPlaneCluster(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	runner := fixture.build(t, plan)
	if result, err := runner.InstallExternal(context.Background()); err != nil || !result.Completed {
		t.Fatalf("install = %+v, %v", result, err)
	}

	secret := previewSecretOf(t, fixture.controlPlane.Dynamic, plan.Namespace)
	assertFreshPreviewRing(t, secret)
	before := append([]byte(nil), previewRingRaw(t, secret)...)

	if _, err := fixture.dynamic.Resource(renderedGVR("secrets")).Namespace(plan.Namespace).
		Get(context.Background(), previewkeys.SecretName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the managed cluster holds the preview key Secret: %v", err)
	}

	if result, err := runner.InstallExternal(context.Background()); err != nil || !result.Completed {
		t.Fatalf("re-install = %+v, %v", result, err)
	}
	after := previewRingRaw(t, previewSecretOf(t, fixture.controlPlane.Dynamic, plan.Namespace))
	if !bytes.Equal(before, after) {
		t.Fatalf("re-install replaced the preview key ring:\nbefore=%s\nafter=%s", before, after)
	}
	assertHostingRingReadOnly(t, controlPlaneRole(t, fixture.controlPlane.Dynamic, plan.Namespace))
}

// TestInstallExternal__rejectsAnUnownedPreviewKeyRing pins the same ownership
// boundary on the control-plane cluster of the external form.
func TestInstallExternal__rejectsAnUnownedPreviewKeyRing(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	if _, err := fixture.controlPlane.Dynamic.Resource(renderedGVR("secrets")).Namespace(plan.Namespace).
		Create(context.Background(), unownedPreviewSecret(plan.Namespace, "someone-else"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the unowned preview Secret: %v", err)
	}
	result, err := fixture.build(t, plan).InstallExternal(context.Background())
	if err == nil || !errors.Is(err, previewkeys.ErrSecretUnowned) {
		t.Fatalf("install external = %+v, %v, want ErrSecretUnowned", result, err)
	}
	assertSecretUntouched(t, fixture.controlPlane.Dynamic, plan.Namespace, "someone-else")
}

// controlPlaneRole reads the rendered control-plane Role from one cluster.
func controlPlaneRole(t *testing.T, client dynamic.Interface, namespace string) *unstructured.Unstructured {
	t.Helper()
	role, err := client.Resource(renderedGVR("roles")).Namespace(namespace).
		Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the control-plane Role in %s: %v", namespace, err)
	}
	return role
}

// oldControlPlaneRole builds the broad-secret Role a release that predates
// KOSD-C-140 installed: it grants the control-plane identity every verb over
// the namespace's Secrets, the preview key ring included.
func oldControlPlaneRole(namespace string, owned bool) *unstructured.Unstructured {
	metadata := map[string]any{"name": ControlPlaneName, "namespace": namespace}
	if owned {
		metadata["labels"] = map[string]any{markers.ManagedBy: write.ManagedByValue}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "Role",
		"metadata":   metadata,
		"rules": []any{
			map[string]any{
				"apiGroups": []any{""},
				"resources": []any{"secrets"},
				"verbs":     []any{"get", "list", "watch", "create", "update", "patch", "delete"},
			},
		},
	}}
}

// controlPlaneRoleBindingFixture builds the control-plane RoleBinding either
// owned by the installation or belonging to someone else.
func controlPlaneRoleBindingFixture(namespace string, owned bool) *unstructured.Unstructured {
	metadata := map[string]any{"name": ControlPlaneName, "namespace": namespace}
	if owned {
		metadata["labels"] = map[string]any{markers.ManagedBy: write.ManagedByValue}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "RoleBinding",
		"metadata":   metadata,
		"roleRef": map[string]any{
			"apiGroup": "rbac.authorization.k8s.io",
			"kind":     "Role",
			"name":     "someone-elses-role",
		},
		"subjects": []any{map[string]any{"kind": "User", "name": "someone-else"}},
	}}
}

// TestInstall__narrowsAnOlderControlPlaneRoleOnRerun pins the re-run path:
// an installation whose Role still carries the old Secret grants gets the
// release's narrowed rules, so the preview key ring stays read-only after a
// repeated install.
func TestInstall__narrowsAnOlderControlPlaneRoleOnRerun(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	fixture.objects = []runtime.Object{oldControlPlaneRole(plan.Namespace, true)}
	runner := fixture.build(t, plan)
	if result, err := runner.Install(context.Background()); err != nil || !result.Completed {
		t.Fatalf("install = %+v, %v", result, err)
	}
	role := controlPlaneRole(t, fixture.dynamic, plan.Namespace)
	assertPreviewRingReadOnly(t, role)
}

// TestInstall__rejectsAnUnownedControlPlaneRole pins ADM-C-54: a Role the
// installation did not label is nobody else's to rewrite, so the installation
// must report the conflict instead of continuing without the required grants.
func TestInstall__rejectsAnUnownedControlPlaneRole(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	fixture.objects = []runtime.Object{oldControlPlaneRole(plan.Namespace, false)}
	runner := fixture.build(t, plan)
	result, err := runner.Install(context.Background())
	if err == nil || !errors.Is(err, ErrRBACObjectUnowned) {
		t.Fatalf("install = %+v, %v, want ErrRBACObjectUnowned", result, err)
	}
	role := controlPlaneRole(t, fixture.dynamic, plan.Namespace)
	if !roleAllows(t, role, "delete", "secrets", "any-secret") {
		t.Fatalf("the unowned control-plane Role was replaced: %v", nestedSlice(t, role, "rules"))
	}
	if got := role.GetLabels()[markers.ManagedBy]; got != "" {
		t.Fatal("the unowned control-plane Role was stamped with the installation marker")
	}
	if _, err := fixture.dynamic.Resource(renderedGVR("rolebindings")).Namespace(plan.Namespace).
		Get(context.Background(), ControlPlaneName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("install created a RoleBinding over an unowned Role: %v", err)
	}
}

// TestInstall__rejectsAnUnownedControlPlaneRoleBinding pins the same ownership
// boundary for the binding: an existing same-name RoleBinding without the
// installation marker is left untouched and reported as a conflict.
func TestInstall__rejectsAnUnownedControlPlaneRoleBinding(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	fixture.objects = []runtime.Object{controlPlaneRoleBindingFixture(plan.Namespace, false)}
	result, err := fixture.build(t, plan).Install(context.Background())
	if err == nil || !errors.Is(err, ErrRBACObjectUnowned) {
		t.Fatalf("install = %+v, %v, want ErrRBACObjectUnowned", result, err)
	}
	binding, getErr := fixture.dynamic.Resource(renderedGVR("rolebindings")).Namespace(plan.Namespace).
		Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("read the unowned RoleBinding: %v", getErr)
	}
	if got := binding.GetLabels()[markers.ManagedBy]; got != "" {
		t.Fatalf("the unowned RoleBinding was stamped with managed-by=%q", got)
	}
	if got := nestedMap(t, binding, "roleRef")["name"]; got != "someone-elses-role" {
		t.Fatalf("the unowned RoleBinding was replaced: roleRef = %v", got)
	}
}

// TestInstallExternal__rendersTheControlPlaneRoleInTheControlPlaneCluster
// pins the external form's reader path end to end: the control-plane cluster
// holds the Role and RoleBinding for the identity the replicas run as, the Role
// never writes the ring, and a repeated install keeps that grant in place.
func TestInstallExternal__rendersTheControlPlaneRoleInTheControlPlaneCluster(t *testing.T) {
	for _, namespace := range []string{"kos-system", "custom-system"} {
		t.Run(namespace, func(t *testing.T) {
			plan := externalPlan()
			plan.Namespace = namespace
			fixture := newInstallFixture(t)
			fixture.controlPlane = newFakeCluster(t)
			runner := fixture.build(t, plan)
			if result, err := runner.InstallExternal(context.Background()); err != nil || !result.Completed {
				t.Fatalf("install = %+v, %v", result, err)
			}
			assertHostingRingReadOnly(t, controlPlaneRole(t, fixture.controlPlane.Dynamic, namespace))
			binding, err := fixture.controlPlane.Dynamic.Resource(renderedGVR("rolebindings")).Namespace(namespace).
				Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("read the control-plane RoleBinding in %s: %v", namespace, err)
			}
			roleRef := nestedMap(t, binding, "roleRef")
			if roleRef["kind"] != "Role" || roleRef["name"] != ControlPlaneName {
				t.Fatalf("control-plane RoleBinding roleRef = %v", roleRef)
			}
			subjects := nestedSlice(t, binding, "subjects")
			if len(subjects) != 1 {
				t.Fatalf("control-plane RoleBinding subjects = %v, want one", subjects)
			}
			subject, _ := subjects[0].(map[string]any)
			if subject["name"] != ControlPlaneServiceAccount || subject["namespace"] != namespace {
				t.Fatalf("control-plane RoleBinding subject = %v", subject)
			}

			// A repeated install keeps the grant and leaves the existing Role
			// rules as they are, so it is not a second narrowing write.
			if result, err := runner.InstallExternal(context.Background()); err != nil || !result.Completed {
				t.Fatalf("re-install = %+v, %v", result, err)
			}
			assertHostingRingReadOnly(t, controlPlaneRole(t, fixture.controlPlane.Dynamic, namespace))
		})
	}
}

// TestInstallExternal__narrowsAnOlderControlPlaneRoleOnRerun pins the same
// re-run narrowing on the external form: the control-plane cluster's old Role
// is replaced with the release's narrowed rules.
func TestInstallExternal__narrowsAnOlderControlPlaneRoleOnRerun(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	if _, err := fixture.controlPlane.Dynamic.Resource(renderedGVR("roles")).Namespace(plan.Namespace).
		Create(context.Background(), oldControlPlaneRole(plan.Namespace, true), metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the old control-plane Role: %v", err)
	}
	runner := fixture.build(t, plan)
	if result, err := runner.InstallExternal(context.Background()); err != nil || !result.Completed {
		t.Fatalf("install = %+v, %v", result, err)
	}
	assertHostingRingReadOnly(t, controlPlaneRole(t, fixture.controlPlane.Dynamic, plan.Namespace))
}

// TestInstallExternal__rejectsUnownedControlPlaneRBAC pins ADM-C-54 on the
// control-plane cluster: an unowned same-name Role or RoleBinding is left
// untouched and the install reports the conflict instead of proceeding.
func TestInstallExternal__rejectsUnownedControlPlaneRBAC(t *testing.T) {
	cases := []struct {
		name     string
		resource string
		object   *unstructured.Unstructured
	}{
		{"unowned role", "roles", oldControlPlaneRole(externalPlan().Namespace, false)},
		{"unowned rolebinding", "rolebindings", controlPlaneRoleBindingFixture(externalPlan().Namespace, false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := externalPlan()
			fixture := newInstallFixture(t)
			fixture.controlPlane = newFakeCluster(t)
			if _, err := fixture.controlPlane.Dynamic.Resource(renderedGVR(tc.resource)).Namespace(plan.Namespace).
				Create(context.Background(), tc.object, metav1.CreateOptions{}); err != nil {
				t.Fatalf("seed the unowned %s: %v", tc.resource, err)
			}
			result, err := fixture.build(t, plan).InstallExternal(context.Background())
			if err == nil || !errors.Is(err, ErrRBACObjectUnowned) {
				t.Fatalf("install external = %+v, %v, want ErrRBACObjectUnowned", result, err)
			}
			stored, getErr := fixture.controlPlane.Dynamic.Resource(renderedGVR(tc.resource)).Namespace(plan.Namespace).
				Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
			if getErr != nil {
				t.Fatalf("read the unowned %s: %v", tc.resource, getErr)
			}
			if got := stored.GetLabels()[markers.ManagedBy]; got != "" {
				t.Fatalf("the unowned %s was stamped with managed-by=%q", tc.resource, got)
			}
			if tc.resource == "roles" && !roleAllows(t, stored, "delete", "secrets", "any-secret") {
				t.Fatalf("the unowned Role was rewritten: %v", nestedSlice(t, stored, "rules"))
			}
			if tc.resource == "rolebindings" && nestedMap(t, stored, "roleRef")["name"] != "someone-elses-role" {
				t.Fatalf("the unowned RoleBinding was rewritten: %v", stored.Object)
			}
		})
	}
}

// TestInstall__provisionsTheControlPlaneRecordsTheNarrowedRoleUpdates pins the
// credential records: install creates the two Opaque Secrets the control-plane
// Role updates by name, the attempt ledger starts with an empty attempt map so
// kosd's first Claim can update the existing Secret directly, and a re-run
// leaves existing records untouched.
func TestInstall__provisionsTheControlPlaneRecordsTheNarrowedRoleUpdates(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	existing := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": credential.CredentialSecret, "namespace": plan.Namespace},
		"type":       "Opaque",
		"data":       map[string]any{"channel": base64.StdEncoding.EncodeToString([]byte("keep"))},
	}}
	fixture.objects = []runtime.Object{existing}
	runner := fixture.build(t, plan)
	if result, err := runner.Install(context.Background()); err != nil || !result.Completed {
		t.Fatalf("install = %+v, %v", result, err)
	}
	for _, name := range []string{credential.CredentialSecret, credential.AttemptLedger} {
		if got := secretOf(t, fixture.dynamic, plan.Namespace, name).Object["type"]; got != "Opaque" {
			t.Fatalf("Secret %s type = %v, want Opaque", name, got)
		}
	}
	credentialRecord := secretOf(t, fixture.dynamic, plan.Namespace, credential.CredentialSecret)
	if got, _, _ := unstructured.NestedString(credentialRecord.Object, "data", "channel"); got != base64.StdEncoding.EncodeToString([]byte("keep")) {
		t.Fatalf("install replaced the existing credential record: %q", got)
	}
	if got := credentialRecord.GetLabels()[markers.ManagedBy]; got != "" {
		t.Fatalf("install stamped the existing record with managed-by=%q", got)
	}
	ledger := secretOf(t, fixture.dynamic, plan.Namespace, credential.AttemptLedger)
	if got, _, _ := unstructured.NestedString(ledger.Object, "data", credential.AttemptLedgerKey); got != base64.StdEncoding.EncodeToString([]byte("{}")) {
		t.Fatalf("fresh attempt ledger data = %q, want an empty attempt map", got)
	}
	storedAttempts := `{"install-1/attempt-1":"2099-01-01T00:00:00Z"}`
	ledger.Object["data"] = map[string]any{credential.AttemptLedgerKey: base64.StdEncoding.EncodeToString([]byte(storedAttempts))}
	if _, err := fixture.dynamic.Resource(renderedGVR("secrets")).Namespace(plan.Namespace).
		Update(context.Background(), ledger, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("seed the attempt record: %v", err)
	}
	if result, err := runner.Install(context.Background()); err != nil || !result.Completed {
		t.Fatalf("re-install = %+v, %v", result, err)
	}
	after := secretOf(t, fixture.dynamic, plan.Namespace, credential.AttemptLedger)
	if got, _, _ := unstructured.NestedString(after.Object, "data", credential.AttemptLedgerKey); got != base64.StdEncoding.EncodeToString([]byte(storedAttempts)) {
		t.Fatalf("re-install replaced the existing attempt record: %q", got)
	}
}

// TestInstall__provisionedAttemptLedgerAcceptsTheFirstClaimAndRefusesAReplay
// runs kosd's real ledger consumer over the unmodified Secret the installer
// provisioned, covering the first credential delivery and replay refusal
// (KOSD-C-114).
func TestInstall__provisionedAttemptLedgerAcceptsTheFirstClaimAndRefusesAReplay(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	if result, err := fixture.build(t, plan).Install(context.Background()); err != nil || !result.Completed {
		t.Fatalf("install = %+v, %v", result, err)
	}
	installed := coreSecretOf(t, fixture.dynamic, plan.Namespace, credential.AttemptLedger)
	kube := kubernetesfake.NewSimpleClientset(installed)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	ledger := credential.SecretLedger{Kube: kube, Namespace: plan.Namespace, Now: func() time.Time { return now }}
	issued, err := ledger.Claim(context.Background(), "install-1", "attempt-1", now.Add(time.Hour))
	if err != nil || !issued {
		t.Fatalf("first Claim = %v, %v; want issued", issued, err)
	}
	replayed, err := ledger.Claim(context.Background(), "install-1", "attempt-1", now.Add(time.Hour))
	if err != nil || replayed {
		t.Fatalf("replayed Claim = %v, %v; want refused", replayed, err)
	}
	stored, err := kube.CoreV1().Secrets(plan.Namespace).Get(context.Background(), credential.AttemptLedger, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the claimed ledger: %v", err)
	}
	var attempts map[string]string
	if err := json.Unmarshal(stored.Data[credential.AttemptLedgerKey], &attempts); err != nil {
		t.Fatalf("decode the claimed ledger: %v", err)
	}
	if _, ok := attempts["install-1/attempt-1"]; !ok {
		t.Fatalf("claimed attempt is missing from the ledger: %v", attempts)
	}
}

// TestInstall__rollsBackControlPlaneRecordsWhenASecondCreateFails pins
// ADM-C-54's rollback on an existing namespace: when the first credential
// record is created and the second create fails, the first record is removed
// and objects that existed before the run stay untouched.
func TestInstall__rollsBackControlPlaneRecordsWhenASecondCreateFails(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	existingRing := provisionedPreviewSecret(t, plan.Namespace)
	existingRing.SetLabels(map[string]string{markers.ManagedBy: write.ManagedByValue})
	existingPayload := previewRingRaw(t, existingRing)
	existingSecret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": "existing-record", "namespace": plan.Namespace},
		"type":       "Opaque",
		"data":       map[string]any{"channel": base64.StdEncoding.EncodeToString([]byte("keep"))},
	}}
	fixture.objects = []runtime.Object{existingRing, existingSecret}
	runner := fixture.build(t, plan)
	if _, err := fixture.kubeClient.CoreV1().Namespaces().Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: plan.Namespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the existing namespace: %v", err)
	}
	var created []string
	fixture.dynamic.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if !ok {
			return false, nil, nil
		}
		if object.GetName() == credential.AttemptLedger {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, object.GetName(),
				errors.New("injected record failure"))
		}
		created = append(created, object.GetName())
		return false, nil, nil
	})
	result, err := runner.Install(context.Background())
	if err == nil {
		t.Fatalf("the injected install succeeded: %+v", result)
	}
	if result.Completed || !result.RolledBack {
		t.Fatalf("result = %+v, want a rolled-back incomplete run", result)
	}
	if !containsString(created, credential.CredentialSecret) {
		t.Fatalf("the first record was never created before the failure: %v", created)
	}
	if _, err := fixture.dynamic.Resource(renderedGVR("secrets")).Namespace(plan.Namespace).
		Get(context.Background(), credential.CredentialSecret, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the partially created credential record survived rollback: %v", err)
	}
	if _, err := fixture.dynamic.Resource(renderedGVR("secrets")).Namespace(plan.Namespace).
		Get(context.Background(), credential.AttemptLedger, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the failed second record exists after rollback: %v", err)
	}
	if got := previewRingRaw(t, previewSecretOf(t, fixture.dynamic, plan.Namespace)); !bytes.Equal(got, existingPayload) {
		t.Fatalf("rollback disturbed the existing preview ring: %q", got)
	}
	untouched := secretOf(t, fixture.dynamic, plan.Namespace, "existing-record")
	if got, _, _ := unstructured.NestedString(untouched.Object, "data", "channel"); got != base64.StdEncoding.EncodeToString([]byte("keep")) {
		t.Fatalf("rollback disturbed an existing record: %q", got)
	}
	if got := untouched.GetLabels()[markers.ManagedBy]; got != "" {
		t.Fatalf("rollback or install stamped an existing record with managed-by=%q", got)
	}
}

// TestInstallExternal__provisionsTheControlPlaneRecordsInTheControlPlaneCluster
// pins where the credential records live for the external form: with the
// control-plane workload, never in the managed cluster.
func TestInstallExternal__provisionsTheControlPlaneRecordsInTheControlPlaneCluster(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	if result, err := fixture.build(t, plan).InstallExternal(context.Background()); err != nil || !result.Completed {
		t.Fatalf("install external = %+v, %v", result, err)
	}
	for _, record := range controlPlaneRecordSecrets {
		name := record.name
		if got := secretOf(t, fixture.controlPlane.Dynamic, plan.Namespace, name).Object["type"]; got != "Opaque" {
			t.Fatalf("control-plane record %s type = %v, want Opaque", name, got)
		}
		if _, err := fixture.dynamic.Resource(renderedGVR("secrets")).Namespace(plan.Namespace).
			Get(context.Background(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("the managed cluster holds the control-plane record %s: %v", name, err)
		}
	}
}

// TestInstall__rollsBackThePreviewKeyRingOnFailure pins C-54's rollback: the
// Secret this run created is removed when a later step fails.
func TestInstall__rollsBackThePreviewKeyRingOnFailure(t *testing.T) {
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
	if _, err := fixture.dynamic.Resource(renderedGVR("secrets")).Namespace(plan.Namespace).
		Get(context.Background(), previewkeys.SecretName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the preview key Secret survived rollback: %v", err)
	}
}

// TestInstallExternal__anEmptyCreateUIDFailsRollbackWithoutAStateStore pins
// ADM-C-54's identity rule on the real API answer: a create response without a
// UID leaves the object without a verified identity, so rollback reports the
// residual failure even though the external form keeps no ledger and never
// deletes the object by name.
func TestInstallExternal__anEmptyCreateUIDFailsRollbackWithoutAStateStore(t *testing.T) {
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	cases := []struct {
		name   string
		target string
	}{
		{name: "preview key ring", target: previewkeys.SecretName},
		{name: "control-plane record", target: credential.CredentialSecret},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := externalPlan()
			fixture := newInstallFixture(t)
			fixture.controlPlane = newFakeCluster(t)
			cp := fixture.controlPlane.Dynamic.(*dynamicfake.FakeDynamicClient)
			cpNamespaceDeletes := watchNamespaceDeletes(fixture.controlPlane)
			stored := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata": map[string]any{
					"name":      tc.target,
					"namespace": plan.Namespace,
					"uid":       "stored-uid",
				},
				"type": "Opaque",
			}}
			cp.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
				object, ok := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
				if !ok || object.GetName() != tc.target {
					return false, nil, nil
				}
				if err := cp.Tracker().Create(secretGVR, stored, plan.Namespace); err != nil {
					return true, nil, err
				}
				response := object.DeepCopy()
				response.SetUID("")
				return true, response, nil
			})
			result, err := fixture.build(t, plan).InstallExternal(context.Background())
			if err == nil || !strings.Contains(err.Error(), "InstallIdentityResidual") {
				t.Fatalf("install external = %+v, %v, want an InstallIdentityResidual failure", result, err)
			}
			if result.Completed || result.RolledBack {
				t.Fatalf("result = %+v, want an unrolled-back failure without a verified UID", result)
			}
			if got := secretOf(t, cp, plan.Namespace, tc.target); string(got.GetUID()) != "stored-uid" {
				t.Fatalf("rollback deleted or replaced %s with UID %q, want stored-uid retained", tc.target, got.GetUID())
			}
			if *cpNamespaceDeletes != 0 {
				t.Fatalf("rollback issued %d namespace delete requests, want none while %s remains residual", *cpNamespaceDeletes, tc.target)
			}
			if _, err := cp.Resource(namespaceGVR).Get(context.Background(), plan.Namespace, metav1.GetOptions{}); err != nil {
				t.Fatalf("control-plane namespace %s was removed: %v", plan.Namespace, err)
			}
		})
	}
}

// TestInstall__anUncertainPreviewRingCreateKeepsTheLedgerResidual pins
// ADM-C-54's uncertain-create rule: when the create never answers, the object
// may exist, so rollback keeps the unverified ledger entry, records the
// operation as residual, reports the run unrolled-back and leaves the object
// untouched.
func TestInstall__anUncertainPreviewRingCreateKeepsTheLedgerResidual(t *testing.T) {
	plan := existingPlan()
	fixture := newInstallFixture(t)
	runner := fixture.build(t, plan)
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	ring := previewSecretFixture(plan.Namespace, "ring-from-timed-out-create", true)
	ring.SetUID("unanswered-ring-uid")
	ring.SetResourceVersion("1")
	fixture.dynamic.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if !ok || object.GetName() != previewkeys.SecretName {
			return false, nil, nil
		}
		if err := fixture.dynamic.Tracker().Create(secretGVR, ring, plan.Namespace); err != nil {
			return true, nil, err
		}
		return true, nil, errors.New("the server closed the connection before answering")
	})
	result, err := runner.Install(context.Background())
	if err == nil {
		t.Fatalf("the unanswered create succeeded: %+v", result)
	}
	if result.Completed || result.RolledBack {
		t.Fatalf("result = %+v, want a residual incomplete run", result)
	}
	if got := previewSecretOf(t, fixture.dynamic, plan.Namespace); string(got.GetUID()) != "unanswered-ring-uid" {
		t.Fatalf("the possibly created ring was removed or replaced: UID %q", got.GetUID())
	}
	store, err := findInstallationState(fixture.stateRoot, plan.Namespace)
	if err != nil || store == nil {
		t.Fatalf("load the installation state: store=%+v err=%v", store, err)
	}
	if store.Operation.State != "residual" {
		t.Fatalf("operation state = %q, want residual", store.Operation.State)
	}
	var intent *LedgerObject
	for index := range store.Operation.CreatedObjects {
		entry := &store.Operation.CreatedObjects[index]
		if entry.Kind == "Secret" && entry.Namespace == plan.Namespace && entry.Name == previewkeys.SecretName {
			intent = entry
		}
	}
	if intent == nil || intent.UID != "" || intent.Verified || intent.CreateIntent == "" {
		t.Fatalf("preview ring ledger entry = %+v, want an unverified residual entry", intent)
	}
}

// TestInstallExternal__rollsBackTheRingByTheCreateUIDNotALaterReadBack pins
// ADM-C-54's ownership rule: a same-name replacement after the create must not
// become the rollback target, so the replacement keeps its own UID and stays.
func TestInstallExternal__rollsBackTheRingByTheCreateUIDNotALaterReadBack(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	fixture.injections = []Injection{{Point: StepFirstOwner, Hit: 1}}
	cp := fixture.controlPlane.Dynamic.(*dynamicfake.FakeDynamicClient)
	cpNamespaceDeletes := watchNamespaceDeletes(fixture.controlPlane)
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	replacement := previewSecretFixture(plan.Namespace, "replacement-ring", true)
	replacement.SetUID("replacement-uid")
	replacement.SetResourceVersion("2")
	cp.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if !ok || object.GetName() != previewkeys.SecretName {
			return false, nil, nil
		}
		if err := cp.Tracker().Create(secretGVR, replacement, plan.Namespace); err != nil {
			return true, nil, err
		}
		response := object.DeepCopy()
		response.SetUID("original-uid")
		return true, response, nil
	})
	result, err := fixture.build(t, plan).InstallExternal(context.Background())
	if err == nil {
		t.Fatalf("the injected run succeeded: %+v", result)
	}
	if result.Completed || result.RolledBack {
		t.Fatalf("result = %+v, want an unrolled-back run for a replaced ring", result)
	}
	if got := previewSecretOf(t, cp, plan.Namespace); string(got.GetUID()) != "replacement-uid" {
		t.Fatalf("rollback deleted or replaced the same-name Secret: UID %q, want replacement-uid retained", got.GetUID())
	}
	if *cpNamespaceDeletes != 0 {
		t.Fatalf("rollback issued %d namespace delete requests, want none while the replacement Secret remains", *cpNamespaceDeletes)
	}
	if _, err := cp.Resource(namespaceGVR).Get(context.Background(), plan.Namespace, metav1.GetOptions{}); err != nil {
		t.Fatalf("control-plane namespace %s was removed: %v", plan.Namespace, err)
	}
}

// watchNamespaceDeletes counts namespace delete requests a cluster receives.
func watchNamespaceDeletes(cluster *Cluster) *int {
	deletes := 0
	cluster.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("delete", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
		deletes++
		return false, nil, nil
	})
	cluster.Kube.(*fixtureKube).PrependReactor("delete", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
		deletes++
		return false, nil, nil
	})
	return &deletes
}

// TestRenderNarrowsPreviewKeyAccess pins the reader boundary KOSD-C-140 and
// KOSD-TC-240 require: the control-plane identity reads the installation's
// Secret, keeps write access only to the two records it owns, and gains no
// delete; application namespaces keep full Secret access for their reconciler.
func TestRenderNarrowsPreviewKeyAccess(t *testing.T) {
	t.Run("default installation namespace", func(t *testing.T) {
		plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"apps"}}
		documents, err := Render(plan)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		assertPreviewRingReadOnly(t, namespaceRoleOf(t, documents, DefaultNamespace))

		application := namespaceRoleOf(t, documents, "apps")
		for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete"} {
			if !roleAllows(t, application, verb, "secrets", "any-secret") {
				t.Fatalf("application namespace Role lost %q on secrets", verb)
			}
		}
	})

	t.Run("non-default installation namespace", func(t *testing.T) {
		plan := Plan{Mode: ModeExisting, Namespace: "custom-system", Owner: "owner", Applications: []string{"apps"}}
		documents, err := Render(plan)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		assertPreviewRingReadOnly(t, namespaceRoleOf(t, documents, "custom-system"))
	})
}

// assertPreviewRingReadOnly checks that the control-plane Role's effective
// Secrets permissions in its own namespace equal the complete allowed set:
// the preview key ring is readable by name only, and the two credential
// records are readable and writable by name. Any unnamed Secrets rule or any
// extra named grant, including a read of another Secret, fails the check.
func assertPreviewRingReadOnly(t *testing.T, role *unstructured.Unstructured) {
	t.Helper()
	assertRoleSecrets(t, role, "control-plane Role", map[string]map[string]bool{
		previewkeys.SecretName:      {"get": true},
		credential.CredentialSecret: {"get": true, "update": true, "patch": true},
		credential.AttemptLedger:    {"get": true, "update": true, "patch": true},
	})
}

// assertHostingRingReadOnly checks the hosting cluster's control-plane Role:
// its Secrets permissions are exactly the named read of the preview key ring.
// The credential records belong to the managed-cluster identity, so any read
// or write grant on them here, as well as any unnamed Secrets rule, fails the
// check.
func assertHostingRingReadOnly(t *testing.T, role *unstructured.Unstructured) {
	t.Helper()
	assertRoleSecrets(t, role, "hosting control-plane Role", map[string]map[string]bool{
		previewkeys.SecretName: {"get": true},
	})
}

func assertRoleSecrets(t *testing.T, role *unstructured.Unstructured, site string, want map[string]map[string]bool) {
	t.Helper()
	got := map[string]map[string]bool{}
	for _, raw := range nestedSlice(t, role, "rules") {
		rule, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		resources := stringsOf(rule["resources"])
		if !containsString(resources, "secrets") && !containsString(resources, "*") {
			continue
		}
		if !matchesAny(stringsOf(rule["apiGroups"]), "") {
			continue
		}
		names := stringsOf(rule["resourceNames"])
		if len(names) == 0 {
			t.Fatalf("%s grants unnamed access on secrets: %v", site, rule)
		}
		for _, name := range names {
			if got[name] == nil {
				got[name] = map[string]bool{}
			}
			for _, verb := range stringsOf(rule["verbs"]) {
				got[name][verb] = true
			}
		}
	}
	for name, verbs := range got {
		allowed, known := want[name]
		if !known {
			t.Fatalf("%s grants Secrets access on unexpected name %q: %v", site, name, verbs)
		}
		for verb := range verbs {
			if !allowed[verb] {
				t.Fatalf("%s grants %q on %q", site, verb, name)
			}
		}
	}
	for name, verbs := range want {
		for verb := range verbs {
			if !got[name][verb] {
				t.Fatalf("%s cannot %s on %s", site, verb, name)
			}
		}
	}
}

// TestRenderControlPlane__grantsTheReplicasReadOnThePreviewRing pins the
// external form's reader boundary: the control-plane cluster holds the
// namespaced Role and RoleBinding for the control-plane identity, the Role
// lets the replicas read the ring the install provisions there and never write
// it, and this holds for the default and a non-default namespace.
func TestRenderControlPlane__grantsTheReplicasReadOnThePreviewRing(t *testing.T) {
	for _, namespace := range []string{DefaultNamespace, "custom-system"} {
		t.Run(namespace, func(t *testing.T) {
			plan := Plan{
				Mode:      ModeExternal,
				Namespace: namespace,
				Owner:     "owner",
				Managed:   ManagedEndpoint{Server: "https://managed.example.test:6443", Authority: []byte("managed-authority")},
			}
			documents, err := RenderControlPlane(plan)
			if err != nil {
				t.Fatalf("render control plane: %v", err)
			}
			assertHostingRingReadOnly(t, namespaceRoleOf(t, documents, namespace))

			binding := roleBindingOf(t, documents, namespace)
			roleRef := nestedMap(t, binding, "roleRef")
			if roleRef["kind"] != "Role" || roleRef["name"] != ControlPlaneName {
				t.Fatalf("external RoleBinding roleRef = %v, want Role %s", roleRef, ControlPlaneName)
			}
			subjects := nestedSlice(t, binding, "subjects")
			if len(subjects) != 1 {
				t.Fatalf("external RoleBinding subjects = %v, want one", subjects)
			}
			subject, _ := subjects[0].(map[string]any)
			if subject["kind"] != "ServiceAccount" || subject["name"] != ControlPlaneServiceAccount || subject["namespace"] != namespace {
				t.Fatalf("external RoleBinding subject = %v, want ServiceAccount %s/%s", subject, namespace, ControlPlaneServiceAccount)
			}
		})
	}
}

// TestUpgrade__provisionsThePreviewKeyRingWhenMissing pins the upgrade half of
// KOSD-C-140: an installation upgraded from a release without the Secret gains
// a compliant ring, and a later upgrade keeps the ring it already has.
func TestUpgrade__provisionsThePreviewKeyRingWhenMissing(t *testing.T) {
	world := newUpgradeWorld(t)
	result, err := Upgrade(context.Background(), world.config)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	secret := previewSecretOf(t, world.controlPlane, upgradeNamespace)
	assertFreshPreviewRing(t, secret)
	if !contains(result.Objects, clusterManaged+"/secrets/"+previewkeys.SecretName) {
		t.Fatalf("result objects = %v, want the provisioned preview key ring", result.Objects)
	}

	before := append([]byte(nil), previewRingRaw(t, secret)...)
	second, err := Upgrade(context.Background(), world.config)
	if err != nil {
		t.Fatalf("second upgrade: %v", err)
	}
	after := previewRingRaw(t, previewSecretOf(t, world.controlPlane, upgradeNamespace))
	if !bytes.Equal(before, after) {
		t.Fatalf("upgrade replaced the preview key ring:\nbefore=%s\nafter=%s", before, after)
	}
	if contains(second.Objects, clusterManaged+"/secrets/"+previewkeys.SecretName) {
		t.Fatalf("second upgrade reported creating the existing preview key ring: %v", second.Objects)
	}
}

// TestUpgrade__preservesAnExistingPreviewKeyRing pins KOSD-C-140's keep clause:
// an upgrade leaves the existing ring untouched and does not rewrite the
// Secret.
func TestUpgrade__preservesAnExistingPreviewKeyRing(t *testing.T) {
	existing := provisionedPreviewSecret(t, upgradeNamespace)
	before := append([]byte(nil), previewRingRaw(t, existing)...)
	world := newUpgradeWorldWith(t, []runtime.Object{servedService(), existing}, nil)

	result, err := Upgrade(context.Background(), world.config)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	after := previewRingRaw(t, previewSecretOf(t, world.controlPlane, upgradeNamespace))
	if !bytes.Equal(before, after) {
		t.Fatalf("upgrade replaced the preview key ring:\nbefore=%s\nafter=%s", before, after)
	}
	if contains(result.Objects, clusterManaged+"/secrets/"+previewkeys.SecretName) {
		t.Fatalf("result objects = %v, want the existing ring left alone", result.Objects)
	}
}

// TestUpgrade__provisionsThePreviewKeyRingInTheExternalControlPlaneCluster pins
// the external form: the ring lives with the control-plane workload.
func TestUpgrade__provisionsThePreviewKeyRingInTheExternalControlPlaneCluster(t *testing.T) {
	world := newUpgradeWorldWith(t, nil, nil)
	controlPlaneCluster := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), servedDeployment(), servedService())
	recordControlPlane(world.order, controlPlaneCluster)
	world.config.Plan.Mode = ModeExternal
	world.config.Plan.Managed = ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")}
	world.config.ControlPlaneCluster = &Cluster{Dynamic: controlPlaneCluster}

	result, err := Upgrade(context.Background(), world.config)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	assertFreshPreviewRing(t, previewSecretOf(t, controlPlaneCluster, upgradeNamespace))
	if !contains(result.Objects, clusterControlPlane+"/secrets/"+previewkeys.SecretName) {
		t.Fatalf("result objects = %v, want the control-plane cluster's preview key ring", result.Objects)
	}
	if _, err := world.controlPlane.Resource(renderedGVR("secrets")).Namespace(upgradeNamespace).
		Get(context.Background(), previewkeys.SecretName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the managed cluster holds the preview key Secret: %v", err)
	}
}

// TestUpgrade__narrowsAnOlderControlPlaneRole pins the upgrade entry point: an
// installation whose Role still carries the old broad Secret grants gets the
// release's narrowed rules.
func TestUpgrade__narrowsAnOlderControlPlaneRole(t *testing.T) {
	world := newUpgradeWorldWith(t,
		[]runtime.Object{servedService(), oldControlPlaneRole(upgradeNamespace, true)}, nil)
	if _, err := Upgrade(context.Background(), world.config); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	assertPreviewRingReadOnly(t, controlPlaneRole(t, world.controlPlane, upgradeNamespace))
}

// TestUpgradeExternal__narrowsAnOlderControlPlaneRole pins the same upgrade
// path on the external form's control-plane cluster.
func TestUpgradeExternal__narrowsAnOlderControlPlaneRole(t *testing.T) {
	world := newUpgradeWorldWith(t, nil, []runtime.Object{servedDeployment(), servedService()})
	controlPlaneCluster := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(),
		servedDeployment(), servedService(), oldControlPlaneRole(upgradeNamespace, true))
	recordControlPlane(world.order, controlPlaneCluster)
	world.config.Plan.Mode = ModeExternal
	world.config.Plan.Managed = ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")}
	world.config.ControlPlaneCluster = &Cluster{Dynamic: controlPlaneCluster}
	if _, err := Upgrade(context.Background(), world.config); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	assertHostingRingReadOnly(t, controlPlaneRole(t, controlPlaneCluster, upgradeNamespace))
}

// TestUpgrade__rejectsUnownedControlPlaneRBAC pins the managed upgrade path:
// a same-name Role or RoleBinding without the installation marker is left
// untouched and the upgrade stops with the conflict.
func TestUpgrade__rejectsUnownedControlPlaneRBAC(t *testing.T) {
	cases := []struct {
		name     string
		resource string
		object   *unstructured.Unstructured
	}{
		{"unowned role", "roles", oldControlPlaneRole(upgradeNamespace, false)},
		{"unowned rolebinding", "rolebindings", controlPlaneRoleBindingFixture(upgradeNamespace, false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			world := newUpgradeWorldWith(t, []runtime.Object{servedService(), tc.object}, nil)
			if _, err := Upgrade(context.Background(), world.config); !errors.Is(err, ErrRBACObjectUnowned) {
				t.Fatalf("upgrade error = %v, want ErrRBACObjectUnowned", err)
			}
			stored, err := world.controlPlane.Resource(renderedGVR(tc.resource)).Namespace(upgradeNamespace).
				Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("read the unowned %s: %v", tc.resource, err)
			}
			if got := stored.GetLabels()[markers.ManagedBy]; got != "" {
				t.Fatalf("the unowned %s was stamped with managed-by=%q", tc.resource, got)
			}
			if tc.resource == "roles" && !roleAllows(t, stored, "delete", "secrets", "any-secret") {
				t.Fatalf("the unowned Role was rewritten: %v", nestedSlice(t, stored, "rules"))
			}
		})
	}
}

// TestUpgradeExternal__rejectsUnownedControlPlaneRBAC pins the external
// upgrade path: Role and RoleBinding newly rendered for the control-plane
// cluster are never overwritten when someone else owns the same name.
func TestUpgradeExternal__rejectsUnownedControlPlaneRBAC(t *testing.T) {
	cases := []struct {
		name     string
		resource string
		object   *unstructured.Unstructured
	}{
		{"unowned role", "roles", oldControlPlaneRole(upgradeNamespace, false)},
		{"unowned rolebinding", "rolebindings", controlPlaneRoleBindingFixture(upgradeNamespace, false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			world := newUpgradeWorldWith(t, nil, nil)
			controlPlaneCluster := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(),
				servedDeployment(), servedService(), tc.object)
			recordControlPlane(world.order, controlPlaneCluster)
			world.config.Plan.Mode = ModeExternal
			world.config.Plan.Managed = ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")}
			world.config.ControlPlaneCluster = &Cluster{Dynamic: controlPlaneCluster}
			if _, err := Upgrade(context.Background(), world.config); !errors.Is(err, ErrRBACObjectUnowned) {
				t.Fatalf("upgrade error = %v, want ErrRBACObjectUnowned", err)
			}
			stored, err := controlPlaneCluster.Resource(renderedGVR(tc.resource)).Namespace(upgradeNamespace).
				Get(context.Background(), ControlPlaneName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("read the unowned %s: %v", tc.resource, err)
			}
			if got := stored.GetLabels()[markers.ManagedBy]; got != "" {
				t.Fatalf("the unowned %s was stamped with managed-by=%q", tc.resource, got)
			}
			if tc.resource == "roles" && !roleAllows(t, stored, "delete", "secrets", "any-secret") {
				t.Fatalf("the unowned Role was rewritten: %v", nestedSlice(t, stored, "rules"))
			}
		})
	}
}

// TestUpgrade__provisionsTheControlPlaneRecordsWhenMissing pins the upgrade
// half of the record provisioning: a prior release without these Secrets
// gains them so the narrowed Role's named writes stay usable.
func TestUpgrade__provisionsTheControlPlaneRecordsWhenMissing(t *testing.T) {
	world := newUpgradeWorld(t)
	if _, err := Upgrade(context.Background(), world.config); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	for _, record := range controlPlaneRecordSecrets {
		name := record.name
		if got := secretOf(t, world.controlPlane, upgradeNamespace, name).Object["type"]; got != "Opaque" {
			t.Fatalf("control-plane record %s type = %v, want Opaque", name, got)
		}
	}
	ledger := secretOf(t, world.controlPlane, upgradeNamespace, credential.AttemptLedger)
	if got, _, _ := unstructured.NestedString(ledger.Object, "data", credential.AttemptLedgerKey); got != base64.StdEncoding.EncodeToString([]byte("{}")) {
		t.Fatalf("fresh attempt ledger data = %q, want an empty attempt map", got)
	}
	storedAttempts := `{"upgrade/attempt-1":"2099-01-01T00:00:00Z"}`
	ledger.Object["data"] = map[string]any{credential.AttemptLedgerKey: base64.StdEncoding.EncodeToString([]byte(storedAttempts))}
	if _, err := world.controlPlane.Resource(renderedGVR("secrets")).Namespace(upgradeNamespace).
		Update(context.Background(), ledger, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("seed the attempt record: %v", err)
	}
	if _, err := Upgrade(context.Background(), world.config); err != nil {
		t.Fatalf("second upgrade: %v", err)
	}
	after := secretOf(t, world.controlPlane, upgradeNamespace, credential.AttemptLedger)
	if got, _, _ := unstructured.NestedString(after.Object, "data", credential.AttemptLedgerKey); got != base64.StdEncoding.EncodeToString([]byte(storedAttempts)) {
		t.Fatalf("second upgrade replaced the existing attempt record: %q", got)
	}
}

// TestUninstall__removesThePreviewKeyRing pins ADM-C-54: uninstall removes the
// installation's preview key Secret so a later installation starts its own
// ring (KOSD-C-140).
func TestUninstall__removesThePreviewKeyRing(t *testing.T) {
	managed := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), workloadGVRs,
		previewSecretFixture(DefaultNamespace, "ring", true),
	)
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{RetainData: true, Dynamic: managed})
	if err := uninstaller.stopControlPlane(context.Background()); err != nil {
		t.Fatalf("stop the control plane: %v", err)
	}
	if _, err := managed.Resource(renderedGVR("secrets")).Namespace(DefaultNamespace).
		Get(context.Background(), previewkeys.SecretName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the preview key Secret survived uninstall: %v", err)
	}
}

// TestUninstall__leavesAnUnownedPreviewKeyRing pins ADM-C-54's ownership rule:
// a same-name Secret without the installation's marker is not deleted.
func TestUninstall__leavesAnUnownedPreviewKeyRing(t *testing.T) {
	managed := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), workloadGVRs,
		previewSecretFixture(DefaultNamespace, "someone-else", false),
	)
	uninstaller := newUninstallerUnderTest(t, UninstallConfig{RetainData: true, Dynamic: managed})
	if err := uninstaller.stopControlPlane(context.Background()); err != nil {
		t.Fatalf("stop the control plane: %v", err)
	}
	assertSecretUntouched(t, managed, DefaultNamespace, "someone-else")
}
