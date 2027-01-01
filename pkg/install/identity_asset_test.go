package install

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/windowrouting"
)

func TestParseCoreDNS(t *testing.T) {
	cases := []struct {
		name    string
		core    string
		want    string
		wantErr string
	}{
		{name: "one server", core: "kubernetes cluster.local in-addr.arpa {\n}\n", want: "cluster.local"},
		{name: "comments and trailing dot", core: "# comment\nkubernetes cluster.local. {\n}", want: "cluster.local"},
		{name: "none", core: ".:53 {\n forward . /etc/resolv.conf\n}", wantErr: "no kubernetes server block"},
		{name: "duplicate suffix", core: "kubernetes cluster.local {\n}\nkubernetes cluster.local {\n}", wantErr: "more than once"},
		{name: "two suffixes", core: "kubernetes cluster.local {\n}\nkubernetes korp.local {\n}", wantErr: "more than one"},
		{name: "wrong suffix", core: "kubernetes cluster.example {\n}", wantErr: "requires cluster.local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCoreDNS(tc.core)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseCoreDNS error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parseCoreDNS = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestInstallationRecordIsImmutable(t *testing.T) {
	object := installationRecordObject("kos-system", "ns-uid", InstallationRecord{SchemaVersion: 1, InstallationUID: "uid", NamespaceName: "kos-system", NamespaceUID: "ns-uid"})
	immutable, found, err := unstructured.NestedBool(object.Object, "immutable")
	if err != nil || !found || !immutable {
		t.Fatalf("record immutable = %v found=%v err=%v, want top-level immutable true", immutable, found, err)
	}
	if _, found, _ := unstructured.NestedBool(object.Object, "metadata", "immutable"); found {
		t.Fatal("record carries immutable under metadata")
	}
}

func TestResolveStateRootPrefersAbsoluteXDG(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/var/lib/state")
	root, err := ResolveStateRoot()
	if err != nil || root != "/var/lib/state/kosadm" {
		t.Fatalf("ResolveStateRoot = %q, %v", root, err)
	}
	t.Setenv("XDG_STATE_HOME", "relative/path")
	t.Setenv("HOME", t.TempDir())
	root, err = ResolveStateRoot()
	if err != nil || !strings.HasSuffix(root, ".local/state/kosadm") || !strings.HasPrefix(root, "/") {
		t.Fatalf("ResolveStateRoot fallback = %q, %v", root, err)
	}
}

func TestStateStoreRoundTripAndTamper(t *testing.T) {
	root := t.TempDir()
	store := newStateStore(root, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222")
	store.Plan = StatePlan{InstallationUID: store.InstallationUID, OperationID: store.OperationID, StateRoot: root,
		InstallMode: "initial", D: StateD{Namespace: "kos-system"},
		ClusterDiscovery: ClusterDiscovery{ServiceDNSSuffix: "cluster.local"}}
	if err := store.writePlanAndOperation(PhaseDIdentityPrepare); err != nil {
		t.Fatalf("write prepare: %v", err)
	}
	store.Plan.D.NamespaceUID = "ns-uid"
	if err := store.writePlanAndOperation(PhaseDNamespaceCreated); err != nil {
		t.Fatalf("write namespace created: %v", err)
	}
	store.Plan.D.InstallationRecordUID = "record-uid"
	store.Operation.DIdentity.RecordContent = `{"schemaVersion":1}`
	if err := store.writePlanAndOperation(PhaseDInstallationRecordCommited); err != nil {
		t.Fatalf("write record committed: %v", err)
	}
	if err := store.preregisterCreate(LedgerObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "kos-system", Name: "x", CreatedByOperation: store.OperationID}); err != nil {
		t.Fatalf("preregister: %v", err)
	}
	if len(store.Operation.CreatedObjects) != 1 || store.Operation.CreatedObjects[0].UID != "" {
		t.Fatalf("preregister ledger = %+v", store.Operation.CreatedObjects)
	}
	if err := store.recordCreateUID("ConfigMap", "kos-system", "x", "uid-1"); err != nil {
		t.Fatalf("record uid: %v", err)
	}
	if err := store.persistOperation(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	loaded := newStateStore(root, store.InstallationUID, store.OperationID)
	if err := loaded.load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Plan.Phase != PhaseDInstallationRecordCommited || loaded.Operation.CreatedObjects[0].UID != "uid-1" {
		t.Fatalf("loaded state = %+v / %+v", loaded.Plan, loaded.Operation)
	}
	if err := loaded.preregisterCreate(LedgerObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "kos-system", Name: "y"}); err != nil {
		t.Fatalf("preregister second: %v", err)
	}
	if err := loaded.dropCreate("ConfigMap", "kos-system", "y"); err != nil {
		t.Fatalf("drop create: %v", err)
	}
	if len(loaded.Operation.CreatedObjects) != 1 || loaded.Operation.CreatedObjects[0].Name != "x" {
		t.Fatalf("ledger after drop = %+v", loaded.Operation.CreatedObjects)
	}
	// Tampering with the operation WAL digest must be rejected.
	loaded.Operation.Phase = "forged"
	if err := loaded.persistOperation(); err != nil {
		t.Fatalf("persist forged: %v", err)
	}
	raw, err := os.ReadFile(loaded.operationPath())
	if err != nil {
		t.Fatalf("read operation file: %v", err)
	}
	if err := os.WriteFile(loaded.operationPath(), []byte(strings.Replace(string(raw), `"phase": "forged"`, `"phase": "tampered"`, 1)), 0o600); err != nil {
		t.Fatalf("tamper operation file: %v", err)
	}
	forged := newStateStore(root, store.InstallationUID, store.OperationID)
	if err := forged.load(); err == nil {
		t.Fatal("tampered operation WAL loaded without error")
	}
}

func TestOperatorPreflightDeniesWithoutWrites(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	fixture.kubeClient.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authzv1.SelfSubjectAccessReview).DeepCopy()
		if review.Spec.ResourceAttributes.Resource == "secrets" && review.Spec.ResourceAttributes.Verb == "update" {
			review.Status.Allowed = false
			return true, review, nil
		}
		review.Status.Allowed = true
		return true, review, nil
	})
	if err := operatorPreflight(context.Background(), fixture.kubeClient, "kos-system"); err == nil || !strings.Contains(err.Error(), "operator lacks permission update secrets") {
		t.Fatalf("operatorPreflight = %v, want denial", err)
	}
}

func readyBFFPod(namespace, name, uid string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(uid)},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "bff"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func seedReadbackReactor(t *testing.T, fixture *installFixture, secretName, podUID string) {
	t.Helper()
	fixture.dynamic.PrependReactor("get", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		get := action.(clienttesting.GetAction)
		if get.GetNamespace() != "kos-system" || get.GetName() != AssetReadbackConfigMap {
			return false, nil, nil
		}
		secretRaw, err := fixture.dynamic.Tracker().Get(assetSecretGVR, "kos-system", secretName)
		if err != nil {
			return false, nil, nil
		}
		secret := secretRaw.(*unstructured.Unstructured)
		readback := map[string]any{
			"schemaVersion": 1,
			"secret": map[string]any{
				"uid": string(secret.GetUID()), "resourceVersion": secret.GetResourceVersion(),
				"asset-cert-version": secret.GetAnnotations()[AssetCertVersionAnnotation],
				"asset-ca-version":   secret.GetAnnotations()[AssetCAVersionAnnotation],
			},
			"bffPods": []any{map[string]any{
				"uid": podUID, "container": "bff", "mountPath": AssetTLSMountPath,
				"filenames": []string{"tls.crt", "tls.key", "ca.crt"},
			}},
			"generatedAt": time.Now().UTC().Format(time.RFC3339),
		}
		raw, _ := json.Marshal(readback)
		return true, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": AssetReadbackConfigMap, "namespace": "kos-system", "uid": "readback-uid", "resourceVersion": "7"},
			"data":     map[string]any{"readback.json": string(raw)},
		}}, nil
	})
}

func TestAssetDeliveryReadsBackAndCommitsRoute(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.objects = append(fixture.objects, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": WindowRoutingConfigMap, "namespace": "kos-system", "uid": "route-uid", "resourceVersion": "3", "annotations": map[string]any{"custom": "keep"}},
		"data":     map[string]any{"keep": "yes"},
	}})
	fixture.assetTLS = true
	fixture.assetTimeout = 2 * time.Second
	fixture.assetPoll = 5 * time.Millisecond
	runner := fixture.build(t, existingPlan())
	if _, err := fixture.kubeClient.CoreV1().Pods("kos-system").Create(context.Background(), readyBFFPod("kos-system", "bff-0", "pod-1"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed pod: %v", err)
	}
	seedReadbackReactor(t, fixture, AssetTLSSecretName, "pod-1")
	if _, err := runner.Install(context.Background()); err != nil {
		t.Fatalf("install with asset TLS: %v", err)
	}
	secretRaw, err := fixture.dynamic.Resource(assetSecretGVR).Namespace("kos-system").Get(context.Background(), AssetTLSSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get asset secret: %v", err)
	}
	if secretRaw.GetAnnotations()[InstallationUIDAnnotation] == "" {
		t.Fatal("asset Secret missing installation UID annotation")
	}
	routeRaw, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Get(context.Background(), WindowRoutingConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get route: %v", err)
	}
	data, _, _ := unstructured.NestedStringMap(routeRaw.Object, "data")
	if data["keep"] != "yes" || data[windowrouting.AssetUpstreamKey] != "https://kos-dashboard-assets.kos-system.svc.cluster.local:8443" {
		t.Fatalf("route data = %+v", data)
	}
	if routeRaw.GetAnnotations()["custom"] != "keep" || routeRaw.GetAnnotations()[AssetUpstreamVersionAnnotation] == "" {
		t.Fatalf("route annotations = %+v", routeRaw.GetAnnotations())
	}
}

func TestAssetDeliveryReadbackTimeoutFailsClosed(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.assetTLS = true
	fixture.assetTimeout = 30 * time.Millisecond
	fixture.assetPoll = 5 * time.Millisecond
	runner := fixture.build(t, existingPlan())
	_, err := runner.Install(context.Background())
	if err == nil || !strings.Contains(err.Error(), "AssetTLSReadbackFailed") {
		t.Fatalf("install error = %v, want AssetTLSReadbackFailed", err)
	}
}

func TestRecoverSettlesOperation(t *testing.T) {
	if _, err := Recover(context.Background(), RecoverConfig{OperationID: "not-a-uuid"}); err == nil {
		t.Fatal("Recover accepted a non-UUID operation id")
	}
	root := t.TempDir()
	store := newStateStore(root, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222")
	store.Plan = StatePlan{InstallationUID: store.InstallationUID, OperationID: store.OperationID, StateRoot: root,
		InstallMode: "upgrade", D: StateD{Preexisting: true, Namespace: "kos-system"}}
	if err := store.writePlanAndOperation(PhaseDIdentityPrepare); err != nil {
		t.Fatalf("write prepare: %v", err)
	}
	store.Operation.InstallMode = "upgrade"
	if err := store.setOperationState("committed"); err != nil {
		t.Fatalf("mark committed: %v", err)
	}
	result, err := Recover(context.Background(), RecoverConfig{OperationID: store.OperationID, StateRoot: root})
	if err != nil || result.State != "committed" {
		t.Fatalf("Recover committed = %+v, %v", result, err)
	}
}

func newRecoverStore(t *testing.T, mode string) *StateStore {
	t.Helper()
	root := t.TempDir()
	store := newStateStore(root, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222")
	store.Plan = StatePlan{InstallationUID: store.InstallationUID, OperationID: store.OperationID, StateRoot: root,
		InstallMode: mode, D: StateD{Preexisting: mode != "initial", Namespace: "kos-system"}}
	if err := store.writePlanAndOperation(PhaseDIdentityCommitted); err != nil {
		t.Fatalf("write identity committed: %v", err)
	}
	return store
}

func TestRecoverOperationRBACRevokesTemporaryGrant(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	store := newRecoverStore(t, "upgrade")
	roleName := OriginCreatePrefix + strings.ToLower(store.OperationID)
	store.Operation.DName = "kos-system"
	store.Operation.RBAC = OperationRBAC{Name: roleName, OperatorSubject: fixtureCaller, Phase: "created"}
	role, err := fixture.dynamic.Resource(roleGVR).Namespace("kos-system").Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": map[string]any{"name": roleName, "namespace": "kos-system"},
		"rules": []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"configmaps"}, "verbs": []any{"create"}}},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("seed role: %v", err)
	}
	_, err = fixture.dynamic.Resource(roleBindingGVR).Namespace("kos-system").Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": map[string]any{"name": roleName, "namespace": "kos-system"},
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": roleName},
		"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "kos-installer", "namespace": "kos-system"}},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("seed rolebinding: %v", err)
	}
	_ = role
	result := &RecoverResult{}
	if err := recoverOperationRBAC(context.Background(), fixture.dynamic, store, "kos-system", result); err != nil {
		t.Fatalf("recoverOperationRBAC: %v", err)
	}
	if len(result.Actions) != 2 || store.Operation.RBAC.Phase != "revoked" {
		t.Fatalf("actions = %v, rbac = %+v", result.Actions, store.Operation.RBAC)
	}
	if _, err := fixture.dynamic.Resource(roleBindingGVR).Namespace("kos-system").Get(context.Background(), roleName, metav1.GetOptions{}); err == nil {
		t.Fatal("temporary RoleBinding survived recovery")
	}
}

func TestRecoverAssetRouteSettlesCandidateAndPrevious(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	store := newRecoverStore(t, "upgrade")
	store.Operation.TLSDelivery = AssetTLSDelivery{Phase: AssetDeliveryPhaseRouteCommitPending, CertVersion: "certv", CAVersion: "cav", PreviousRoute: RouteSnapshot{State: "absent"}}
	upstream := "https://kos-dashboard-assets.kos-system.svc.cluster.local:8443"
	_, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": WindowRoutingConfigMap, "namespace": "kos-system", "annotations": map[string]any{
			AssetUpstreamVersionAnnotation: hashBytes([]byte(upstream + "|certv")), AssetCAVersionAnnotation: "cav", AssetIngressConfigVersionAnnotation: "ing"}},
		"data": map[string]any{windowrouting.AssetUpstreamKey: upstream},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("seed candidate route: %v", err)
	}
	result := &RecoverResult{}
	if err := recoverAssetRoute(context.Background(), fixture.dynamic, store, "kos-system", result); err != nil {
		t.Fatalf("recover candidate route: %v", err)
	}
	if store.Operation.TLSDelivery.Phase != AssetDeliveryPhaseRouteCommitted {
		t.Fatalf("candidate phase = %s", store.Operation.TLSDelivery.Phase)
	}
	// Interrupted write with an existing non-owned route must restore the snapshot.
	restoreStore := newRecoverStore(t, "upgrade")
	route, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Get(context.Background(), WindowRoutingConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read candidate route: %v", err)
	}
	data, _, _ := unstructured.NestedStringMap(route.Object, "data")
	data["keep"] = "yes"
	route.Object["data"] = stringMapToAny(data)
	annotations := route.GetAnnotations()
	delete(annotations, AssetIngressConfigVersionAnnotation)
	route.SetAnnotations(annotations)
	route.SetResourceVersion("")
	if _, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Update(context.Background(), route, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("add non-owned key: %v", err)
	}
	restoreStore.Operation.TLSDelivery = AssetTLSDelivery{Phase: AssetDeliveryPhaseRouteCommitPending, CertVersion: "certv", CAVersion: "cav", PreviousRoute: RouteSnapshot{State: "absent"}}
	result = &RecoverResult{}
	if err := recoverAssetRoute(context.Background(), fixture.dynamic, restoreStore, "kos-system", result); err != nil {
		t.Fatalf("recover restore route: %v", err)
	}
	restored, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Get(context.Background(), WindowRoutingConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read restored route: %v", err)
	}
	restoredData, _, _ := unstructured.NestedStringMap(restored.Object, "data")
	if restoredData["keep"] != "yes" || restoredData[windowrouting.AssetUpstreamKey] != "" {
		t.Fatalf("restored data = %+v", restoredData)
	}
	if restoreStore.Operation.TLSDelivery.Phase != AssetDeliveryPhaseReadbackFailed {
		t.Fatalf("restore phase = %s", restoreStore.Operation.TLSDelivery.Phase)
	}
}

func TestRollbackInitialOperationDeletesLedgerByUID(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	_, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "created-cm", "namespace": "kos-system", "uid": "cm-uid"},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("seed configmap: %v", err)
	}
	_, err = fixture.dynamic.Resource(namespaceGVR).Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "kos-system", "uid": "ns-uid"},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("seed namespace: %v", err)
	}
	store := newRecoverStore(t, "initial")
	store.Operation.CreatedObjects = []LedgerObject{
		{APIVersion: "v1", Kind: "ConfigMap", Namespace: "kos-system", Name: "created-cm", UID: "cm-uid"},
		{APIVersion: "v1", Kind: "Namespace", Name: "kos-system", UID: "ns-uid"},
	}
	result := &RecoverResult{}
	if err := rollbackInitialOperation(context.Background(), fixture.dynamic, store, result); err != nil {
		t.Fatalf("rollbackInitialOperation: %v", err)
	}
	if len(result.Actions) != 2 {
		t.Fatalf("actions = %v", result.Actions)
	}
	if _, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Get(context.Background(), "created-cm", metav1.GetOptions{}); err == nil {
		t.Fatal("created ConfigMap survived initial rollback")
	}
	if _, err := fixture.dynamic.Resource(namespaceGVR).Get(context.Background(), "kos-system", metav1.GetOptions{}); err == nil {
		t.Fatal("installation namespace survived initial rollback")
	}
}

func TestVerifyUpgradeIdentityFence(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	root := t.TempDir()
	installationUID := "11111111-1111-4111-8111-111111111111"
	operationID := "22222222-2222-4222-8222-222222222222"
	store := newStateStore(root, installationUID, operationID)
	store.Plan = StatePlan{InstallationUID: installationUID, OperationID: operationID, StateRoot: root, InstallMode: "initial",
		D: StateD{Namespace: "kos-system", NamespaceUID: "ns-uid", InstallationRecordUID: "rec-uid"}}
	if err := store.writePlanAndOperation(PhaseDIdentityCommitted); err != nil {
		t.Fatalf("write state: %v", err)
	}
	recordRaw, _ := json.Marshal(InstallationRecord{SchemaVersion: 1, InstallationUID: installationUID, NamespaceName: "kos-system", NamespaceUID: "ns-uid"})
	if _, err := fixture.dynamic.Resource(namespaceGVR).Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "kos-system", "uid": "ns-uid", "annotations": map[string]any{InstallationUIDAnnotation: installationUID}},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed namespace: %v", err)
	}
	if _, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": InstallationRecordName, "namespace": "kos-system", "uid": "rec-uid"},
		"data": map[string]any{InstallationRecordKey: string(recordRaw)},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed record: %v", err)
	}
	config := UpgradeConfig{Plan: existingPlan(), Dynamic: fixture.dynamic, StateRoot: root}
	if err := verifyUpgradeIdentity(context.Background(), config, existingPlan()); err != nil {
		t.Fatalf("verifyUpgradeIdentity: %v", err)
	}
	// A namespace whose annotation moved must refuse the upgrade.
	namespace, err := fixture.dynamic.Resource(namespaceGVR).Get(context.Background(), "kos-system", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read namespace: %v", err)
	}
	namespace.SetAnnotations(map[string]string{InstallationUIDAnnotation: "other"})
	if _, err := fixture.dynamic.Resource(namespaceGVR).Update(context.Background(), namespace, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update namespace: %v", err)
	}
	if err := verifyUpgradeIdentity(context.Background(), config, existingPlan()); err == nil || !strings.Contains(err.Error(), "namespace identity does not match") {
		t.Fatalf("verifyUpgradeIdentity mismatch = %v", err)
	}
}

func TestUninstallDeletesOnlyAnnotatedInstallationNamespace(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	if _, err := fixture.kubeClient.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kos-system", Annotations: map[string]string{InstallationUIDAnnotation: "uid"}, UID: "ns-uid"}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed namespace: %v", err)
	}
	uninstaller := &Uninstaller{config: UninstallConfig{Namespace: "kos-system", Kube: fixture.kubeClient}}
	if err := uninstaller.deleteInstallationNamespace(context.Background()); err != nil {
		t.Fatalf("deleteInstallationNamespace: %v", err)
	}
	if _, err := fixture.kubeClient.CoreV1().Namespaces().Get(context.Background(), "kos-system", metav1.GetOptions{}); err == nil {
		t.Fatal("installation namespace survives uninstall")
	}
	// An unannotated namespace is never deleted.
	if _, err := fixture.kubeClient.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed other namespace: %v", err)
	}
	uninstaller.config.Namespace = "other"
	if err := uninstaller.deleteInstallationNamespace(context.Background()); err != nil {
		t.Fatalf("deleteInstallationNamespace other: %v", err)
	}
	if _, err := fixture.kubeClient.CoreV1().Namespaces().Get(context.Background(), "other", metav1.GetOptions{}); err != nil {
		t.Fatalf("unowned namespace was deleted: %v", err)
	}
}

func planlessOperation(root, installationUID, operationID string) OperationRecord {
	store := newStateStore(root, installationUID, operationID)
	operation := OperationRecord{
		SchemaVersion: stateSchemaVersion, OperationID: operationID, InstallationUID: installationUID,
		Phase: PhaseDIdentityPrepare, State: "running", InstallMode: "initial", DPreexisting: false,
		StateRoot: root, PlanPath: store.planPath(), OperationPath: store.operationPath(),
		DName: "kos-system", ClusterDiscovery: ClusterDiscovery{ServiceDNSSuffix: "cluster.local"},
		CommitSequence: 1,
	}
	operation.OperationDigest = operation.digest()
	return operation
}

func TestRecoverPlanlessFirstWAL(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	root := t.TempDir()
	installationUID := "11111111-1111-4111-8111-111111111111"
	operationID := "22222222-2222-4222-8222-222222222222"
	store := newStateStore(root, installationUID, operationID)
	if err := writeJSONFile(store.operationPath(), planlessOperation(root, installationUID, operationID)); err != nil {
		t.Fatalf("write operation WAL: %v", err)
	}
	result, err := Recover(context.Background(), RecoverConfig{OperationID: operationID, StateRoot: root, Dynamic: fixture.dynamic})
	if err != nil {
		t.Fatalf("Recover planless WAL: %v", err)
	}
	if result.State != "rolled_back" {
		t.Fatalf("state = %s, want rolled_back", result.State)
	}
	loaded := newStateStore(root, installationUID, operationID)
	if err := loaded.load(); err != nil {
		t.Fatalf("load settled state: %v", err)
	}
	if loaded.Plan.Phase != PhaseDIdentityPrepare || loaded.Operation.State != "rolled_back" {
		t.Fatalf("settled state = plan %+v operation %+v", loaded.Plan, loaded.Operation)
	}
	if _, err := fixture.dynamic.Resource(namespaceGVR).Get(context.Background(), "kos-system", metav1.GetOptions{}); err == nil {
		t.Fatal("recovery created the installation namespace for a planless WAL")
	}
}

func TestRecoverPlanlessWALRejectsInvalidEvidenceWithoutWrites(t *testing.T) {
	root := t.TempDir()
	installationUID := "11111111-1111-4111-8111-111111111111"
	operationID := "22222222-2222-4222-8222-222222222222"
	cases := []struct {
		name   string
		mutate func(*OperationRecord)
		seed   func(*installFixture)
	}{
		{name: "wrong namespace annotation", seed: func(f *installFixture) {
			f.objects = append(f.objects, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Namespace",
				"metadata": map[string]any{"name": "kos-system", "uid": "ns-uid", "annotations": map[string]any{InstallationUIDAnnotation: "foreign"}},
			}})
		}},
		{name: "sequence gap", mutate: func(o *OperationRecord) {
			o.CommitSequence = 2
			o.PrevDigest = "prev"
			o.OperationDigest = o.digest()
		}},
		{name: "digest mismatch", mutate: func(o *OperationRecord) {
			o.OperationDigest = "forged"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newInstallFixture(t)
			if tc.seed != nil {
				tc.seed(fixture)
			}
			fixture.build(t, existingPlan())
			store := newStateStore(root, installationUID, operationID)
			operation := planlessOperation(root, installationUID, operationID)
			if tc.mutate != nil {
				tc.mutate(&operation)
			}
			if err := writeJSONFile(store.operationPath(), operation); err != nil {
				t.Fatalf("write operation WAL: %v", err)
			}
			if _, err := Recover(context.Background(), RecoverConfig{OperationID: operationID, StateRoot: root, Dynamic: fixture.dynamic}); err == nil {
				t.Fatal("Recover accepted invalid planless evidence")
			}
			if _, err := os.Stat(store.planPath()); !os.IsNotExist(err) {
				t.Fatalf("invalid recovery wrote the state plan: %v", err)
			}
			if tc.seed != nil {
				if _, err := fixture.dynamic.Resource(namespaceGVR).Get(context.Background(), "kos-system", metav1.GetOptions{}); err != nil {
					t.Fatalf("invalid recovery deleted the seeded namespace: %v", err)
				}
			}
		})
	}
}

func TestRecoverPlanlessPrepareWithExistingNamespaceIsResidual(t *testing.T) {
	root := t.TempDir()
	installationUID := "11111111-1111-4111-8111-111111111111"
	operationID := "22222222-2222-4222-8222-222222222222"
	fixture := newInstallFixture(t)
	fixture.objects = append(fixture.objects, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "kos-system", "uid": "ns-uid", "annotations": map[string]any{InstallationUIDAnnotation: installationUID}},
	}})
	fixture.build(t, existingPlan())
	store := newStateStore(root, installationUID, operationID)
	if err := writeJSONFile(store.operationPath(), planlessOperation(root, installationUID, operationID)); err != nil {
		t.Fatalf("write operation WAL: %v", err)
	}
	if _, err := Recover(context.Background(), RecoverConfig{OperationID: operationID, StateRoot: root, Dynamic: fixture.dynamic}); err == nil || !strings.Contains(err.Error(), "InstallIdentityResidual") {
		t.Fatalf("Recover planless prepare with unverified namespace UID = %v, want InstallIdentityResidual", err)
	}
	if _, err := os.Stat(store.planPath()); !os.IsNotExist(err) {
		t.Fatalf("residual recovery wrote the state plan: %v", err)
	}
	live, err := fixture.dynamic.Resource(namespaceGVR).Get(context.Background(), "kos-system", metav1.GetOptions{})
	if err != nil || string(live.GetUID()) != "ns-uid" {
		t.Fatalf("namespace with unverified UID = %v, %v; want it preserved", live, err)
	}
}

func TestRecoverSettlesOneSidedStateFlush(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	root := t.TempDir()
	installationUID := "11111111-1111-4111-8111-111111111111"
	operationID := "22222222-2222-4222-8222-222222222222"
	store := newStateStore(root, installationUID, operationID)
	store.Plan = StatePlan{
		SchemaVersion: stateSchemaVersion, InstallationUID: installationUID, OperationID: operationID,
		StateRoot: root, InstallMode: "initial", D: StateD{Namespace: "kos-system"},
	}
	if err := store.writePlanAndOperation(PhaseDIdentityPrepare); err != nil {
		t.Fatalf("write prepare: %v", err)
	}
	// Simulate setOperationState writing the WAL and dying before the plan.
	operation := store.Operation
	operation.State = "committed"
	operation.CommitSequence = store.Plan.CommitSequence + 1
	operation.PrevDigest = store.Plan.OperationDigest
	operation.OperationDigest = operation.digest()
	if err := writeJSONFile(store.operationPath(), operation); err != nil {
		t.Fatalf("write one-sided operation WAL: %v", err)
	}
	result, err := Recover(context.Background(), RecoverConfig{OperationID: operationID, StateRoot: root, Dynamic: fixture.dynamic})
	if err != nil || result.State != "committed" {
		t.Fatalf("Recover one-sided state = %+v, %v", result, err)
	}
	loaded := newStateStore(root, installationUID, operationID)
	if err := loaded.load(); err != nil {
		t.Fatalf("load settled state: %v", err)
	}
	if loaded.Plan.CommitSequence != operation.CommitSequence || loaded.Plan.OperationDigest != operation.OperationDigest {
		t.Fatalf("plan did not catch up to the one-sided WAL: %+v", loaded.Plan)
	}
}

func TestRecoverSettlesOneSidedRolledBackStateFlush(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	root := t.TempDir()
	installationUID := "11111111-1111-4111-8111-111111111111"
	operationID := "22222222-2222-4222-8222-222222222222"
	store := newStateStore(root, installationUID, operationID)
	store.Plan = StatePlan{
		SchemaVersion: stateSchemaVersion, InstallationUID: installationUID, OperationID: operationID,
		StateRoot: root, InstallMode: "initial", D: StateD{Namespace: "kos-system"},
	}
	if err := store.writePlanAndOperation(PhaseDIdentityCommitted); err != nil {
		t.Fatalf("write state: %v", err)
	}
	// Simulate rollback finishing, then setOperationState dying before the plan.
	operation := store.Operation
	operation.State = "rolled_back"
	operation.CommitSequence = store.Plan.CommitSequence + 1
	operation.PrevDigest = store.Plan.OperationDigest
	operation.OperationDigest = operation.digest()
	if err := writeJSONFile(store.operationPath(), operation); err != nil {
		t.Fatalf("write one-sided rolled-back WAL: %v", err)
	}
	result, err := Recover(context.Background(), RecoverConfig{OperationID: operationID, StateRoot: root, Dynamic: fixture.dynamic})
	if err != nil || result.State != "rolled_back" {
		t.Fatalf("Recover one-sided rolled-back state = %+v, %v", result, err)
	}
	loaded := newStateStore(root, installationUID, operationID)
	if err := loaded.load(); err != nil {
		t.Fatalf("load settled state: %v", err)
	}
	if loaded.Plan.CommitSequence != operation.CommitSequence || loaded.Operation.State != "rolled_back" {
		t.Fatalf("settled state = plan %+v operation %+v", loaded.Plan, loaded.Operation)
	}
}

func TestRecoverSettlesOneSidedLedgerFlushAndRollsBack(t *testing.T) {
	root := t.TempDir()
	installationUID := "11111111-1111-4111-8111-111111111111"
	operationID := "22222222-2222-4222-8222-222222222222"
	recordRaw, _ := json.Marshal(InstallationRecord{SchemaVersion: 1, InstallationUID: installationUID, NamespaceName: "kos-system", NamespaceUID: "ns-uid"})
	fixture := newInstallFixture(t)
	fixture.objects = append(fixture.objects,
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{"name": "kos-system", "uid": "ns-uid", "annotations": map[string]any{InstallationUIDAnnotation: installationUID}},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": InstallationRecordName, "namespace": "kos-system", "uid": "rec-uid"},
			"data":     map[string]any{InstallationRecordKey: string(recordRaw)},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "extra", "namespace": "kos-system", "uid": "cm-uid"},
		}},
	)
	fixture.build(t, existingPlan())
	store := newStateStore(root, installationUID, operationID)
	store.Plan = StatePlan{
		SchemaVersion: stateSchemaVersion, InstallationUID: installationUID, OperationID: operationID,
		StateRoot: root, InstallMode: "initial",
		D: StateD{Namespace: "kos-system", NamespaceUID: "ns-uid", InstallationRecordUID: "rec-uid"},
	}
	if err := store.writePlanAndOperation(PhaseDIdentityCommitted); err != nil {
		t.Fatalf("write state: %v", err)
	}
	operation := store.Operation
	operation.CreatedObjects = []LedgerObject{
		{APIVersion: "v1", Kind: "ConfigMap", Namespace: "kos-system", Name: "extra", UID: "cm-uid", Verified: true},
		{APIVersion: "v1", Kind: "ConfigMap", Namespace: "kos-system", Name: InstallationRecordName, UID: "rec-uid", Verified: true},
		{APIVersion: "v1", Kind: "Namespace", Name: "kos-system", UID: "ns-uid", Verified: true},
	}
	operation.CommitSequence = store.Plan.CommitSequence + 1
	operation.PrevDigest = store.Plan.OperationDigest
	operation.OperationDigest = operation.digest()
	if err := writeJSONFile(store.operationPath(), operation); err != nil {
		t.Fatalf("write one-sided ledger WAL: %v", err)
	}
	result, err := Recover(context.Background(), RecoverConfig{OperationID: operationID, StateRoot: root, Dynamic: fixture.dynamic})
	if err != nil {
		t.Fatalf("Recover one-sided ledger: %v", err)
	}
	if result.State != "rolled_back" || len(result.Actions) < 3 {
		t.Fatalf("recover result = %+v", result)
	}
	for name, resource := range map[string]dynamic.ResourceInterface{
		"extra":  fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system"),
		"record": fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system"),
	} {
		objectName := name
		if name == "record" {
			objectName = InstallationRecordName
		}
		if _, err := resource.Get(context.Background(), objectName, metav1.GetOptions{}); err == nil {
			t.Fatalf("ledgered object %s survived recovery rollback", name)
		}
	}
	if _, err := fixture.dynamic.Resource(namespaceGVR).Get(context.Background(), "kos-system", metav1.GetOptions{}); err == nil {
		t.Fatal("installation namespace survived recovery rollback")
	}
}

func TestRecoverRollsBackCreatedCRDAndWorkloadByUID(t *testing.T) {
	fixture := newInstallFixture(t)
	crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	fixture.listKinds[crdGVR] = "CustomResourceDefinitionList"
	fixture.objects = append(fixture.objects,
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "kos-system", "uid": "ns-uid"},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": "kos-control-plane", "namespace": "kos-system", "uid": "dep-uid"},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
			"metadata": map[string]any{"name": "applications.kos.tsic.top", "uid": "crd-uid"},
		}},
	)
	fixture.build(t, existingPlan())
	store := newRecoverStore(t, "initial")
	store.Operation.CreatedObjects = []LedgerObject{
		{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "kos-system", Name: "kos-control-plane", UID: "dep-uid", Verified: true},
		{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition", Name: "applications.kos.tsic.top", UID: "crd-uid", Verified: true},
		{APIVersion: "v1", Kind: "Namespace", Name: "kos-system", UID: "ns-uid", Verified: true},
	}
	result := &RecoverResult{}
	if err := rollbackInitialOperation(context.Background(), fixture.dynamic, store, result); err != nil {
		t.Fatalf("rollbackInitialOperation: %v", err)
	}
	if len(result.Actions) != 3 {
		t.Fatalf("actions = %v, want CRD, Deployment and Namespace deletions", result.Actions)
	}
	if _, err := fixture.dynamic.Resource(crdGVR).Get(context.Background(), "applications.kos.tsic.top", metav1.GetOptions{}); err == nil {
		t.Fatal("create-by-this-operation CRD survived rollback")
	}
	if _, err := fixture.dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("kos-system").Get(context.Background(), "kos-control-plane", metav1.GetOptions{}); err == nil {
		t.Fatal("create-by-this-operation Deployment survived rollback")
	}
}

func TestRollbackInitialRefusesSameNameDifferentUID(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.objects = append(fixture.objects, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "foreign", "namespace": "kos-system", "uid": "live-uid"},
	}})
	fixture.build(t, existingPlan())
	store := newRecoverStore(t, "initial")
	store.Operation.CreatedObjects = []LedgerObject{
		{APIVersion: "v1", Kind: "ConfigMap", Namespace: "kos-system", Name: "foreign", UID: "recorded-uid", Verified: true},
	}
	result := &RecoverResult{}
	err := rollbackInitialOperation(context.Background(), fixture.dynamic, store, result)
	if err == nil || !strings.Contains(err.Error(), "does not match recorded UID") {
		t.Fatalf("rollback error = %v, want recorded UID mismatch", err)
	}
	live, getErr := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Get(context.Background(), "foreign", metav1.GetOptions{})
	if getErr != nil || string(live.GetUID()) != "live-uid" {
		t.Fatalf("same-name foreign object = %v, %v; want it untouched", live, getErr)
	}
}

func TestRecoverKeepsUnverifiedNamespaceUIDResidual(t *testing.T) {
	installationUID := "11111111-1111-4111-8111-111111111111"
	fixture := newInstallFixture(t)
	// Same-name namespace recreated with a new UID and a copied annotation.
	fixture.objects = append(fixture.objects, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "kos-system", "uid": "new-ns-uid", "annotations": map[string]any{InstallationUIDAnnotation: installationUID}},
	}})
	fixture.build(t, existingPlan())
	store := newRecoverStore(t, "initial")
	store.Operation.CreatedObjects = []LedgerObject{
		{APIVersion: "v1", Kind: "Namespace", Name: "kos-system", UID: ""},
	}
	if err := store.persistOperation(); err != nil {
		t.Fatalf("persist operation: %v", err)
	}
	result, err := Recover(context.Background(), RecoverConfig{OperationID: store.OperationID, StateRoot: store.Root, Dynamic: fixture.dynamic})
	if err == nil || !strings.Contains(err.Error(), "InstallIdentityResidual") {
		t.Fatalf("Recover unverified namespace UID = %+v, %v; want InstallIdentityResidual", result, err)
	}
	live, getErr := fixture.dynamic.Resource(namespaceGVR).Get(context.Background(), "kos-system", metav1.GetOptions{})
	if getErr != nil || string(live.GetUID()) != "new-ns-uid" {
		t.Fatalf("same-name new-UID namespace = %v, %v; want it untouched", live, getErr)
	}
	loaded := newStateStore(store.Root, store.InstallationUID, store.OperationID)
	if err := loaded.load(); err != nil {
		t.Fatalf("load residual state: %v", err)
	}
	if loaded.Operation.State != "residual" {
		t.Fatalf("state = %s, want residual", loaded.Operation.State)
	}
}

func TestSynchronousRollbackRefusesSameNameDifferentUID(t *testing.T) {
	fixture := newInstallFixture(t)
	fixture.build(t, existingPlan())
	if _, err := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "foreign", "namespace": "kos-system", "uid": "live-uid"},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed foreign ConfigMap: %v", err)
	}
	installer := &Installer{
		config:  Config{Kube: fixture.kubeClient, Dynamic: fixture.dynamic},
		created: []createdObject{{gvr: stateConfigMapGVR, namespace: "kos-system", name: "foreign", uid: "recorded-uid"}},
	}
	err := installer.rollback(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not match recorded UID") {
		t.Fatalf("rollback error = %v, want recorded UID mismatch", err)
	}
	live, getErr := fixture.dynamic.Resource(stateConfigMapGVR).Namespace("kos-system").Get(context.Background(), "foreign", metav1.GetOptions{})
	if getErr != nil || string(live.GetUID()) != "live-uid" {
		t.Fatalf("same-name foreign object = %v, %v; want it untouched", live, getErr)
	}
}

func TestFinishOperationStateMarksUnverifiedLedgerResidual(t *testing.T) {
	root := t.TempDir()
	store := newStateStore(root, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222")
	store.Plan = StatePlan{
		SchemaVersion: stateSchemaVersion, InstallationUID: store.InstallationUID, OperationID: store.OperationID,
		StateRoot: root, InstallMode: "initial", D: StateD{Namespace: "kos-system"},
	}
	if err := store.writePlanAndOperation(PhaseDIdentityPrepare); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := store.preregisterCreate(LedgerObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "kos-system", Name: "pending"}); err != nil {
		t.Fatalf("preregister: %v", err)
	}
	installer := &Installer{store: store, plan: Plan{Mode: ModeExisting, Namespace: "kos-system"}}
	if err := installer.finishOperationState(errors.New("create failed"), nil); err != nil {
		t.Fatalf("finishOperationState: %v", err)
	}
	loaded := newStateStore(root, store.InstallationUID, store.OperationID)
	if err := loaded.load(); err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Operation.State != "residual" {
		t.Fatalf("state = %s, want residual for an unverified ledger row", loaded.Operation.State)
	}
}
