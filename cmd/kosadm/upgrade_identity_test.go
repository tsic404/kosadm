package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosd/pkg/windowrouting"
)

// seedUpgradeIdentityState writes the installation fence and route the
// platform upgrade tests start from, matching the live dynamic objects.
func seedUpgradeIdentityState(t *testing.T, fakes *commandFakes) {
	t.Helper()
	root := filepath.Join(os.Getenv("XDG_STATE_HOME"), "kosadm")
	uid := "22222222-2222-4222-8222-222222222222"
	opID := "11111111-1111-4111-8111-111111111111"
	namespaceUID := "kos-system-uid"
	recordUID := "installation-record-uid"
	namespaceGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	configMapGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	namespace := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name":        install.DefaultNamespace,
			"uid":         namespaceUID,
			"annotations": map[string]any{install.InstallationUIDAnnotation: uid},
		},
	}}
	if _, err := fakes.dynamic.Resource(namespaceGVR).Create(context.Background(), namespace, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("seed installation namespace: %v", err)
	}
	record := install.InstallationRecord{SchemaVersion: 1, InstallationUID: uid, NamespaceName: install.DefaultNamespace, NamespaceUID: namespaceUID}
	content, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("encode installation record: %v", err)
	}
	configMaps := []*unstructured.Unstructured{
		{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": install.InstallationRecordName, "namespace": install.DefaultNamespace, "uid": recordUID},
			"data":     map[string]any{install.InstallationRecordKey: string(content)},
		}},
		{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": windowrouting.RoutingConfigMapName, "namespace": install.DefaultNamespace, "uid": "routing-uid"},
			"data":     map[string]any{},
		}},
		{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": windowrouting.OriginsConfigMapName, "namespace": install.DefaultNamespace, "uid": "origins-uid"},
			"data":     map[string]any{windowrouting.ClaimsKey: "{}"},
		}},
	}
	for _, object := range configMaps {
		if _, err := fakes.dynamic.Resource(configMapGVR).Namespace(install.DefaultNamespace).Create(context.Background(), object, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("seed %s: %v", object.GetName(), err)
		}
	}
	planDir := filepath.Join(root, "installations", uid)
	operationDir := filepath.Join(planDir, "operations")
	if err := os.MkdirAll(operationDir, 0o700); err != nil {
		t.Fatalf("create state directories: %v", err)
	}
	planPath := filepath.Join(planDir, "plan.json")
	operationPath := filepath.Join(operationDir, opID+".json")
	operation := install.OperationRecord{
		SchemaVersion: 1, OperationID: opID, InstallationUID: uid,
		Phase: install.PhaseDIdentityCommitted, State: "committed", InstallMode: "initial",
		StateRoot: root, PlanPath: planPath, OperationPath: operationPath, DName: install.DefaultNamespace,
		DIdentity: install.DIdentity{
			Namespace: install.DefaultNamespace, NamespaceUID: namespaceUID,
			InstallationAnnotation: uid, InstallationRecordUID: recordUID, RecordContent: string(content),
		},
		CommitSequence: 1,
	}
	digest := operationDigestForTest(operation)
	operation.OperationDigest = digest
	plan := install.StatePlan{
		SchemaVersion: 1, InstallationUID: uid, OperationID: opID,
		Phase: install.PhaseDIdentityCommitted, InstallMode: "initial",
		D:         install.StateD{Preexisting: false, Namespace: install.DefaultNamespace, NamespaceUID: namespaceUID, InstallationRecordUID: recordUID},
		StateRoot: root, CommitSequence: 1, OperationDigest: digest,
	}
	writeUpgradeStateFile(t, planPath, plan)
	writeUpgradeStateFile(t, operationPath, operation)
}

func operationDigestForTest(operation install.OperationRecord) string {
	copy := operation
	copy.OperationDigest = ""
	raw, _ := json.Marshal(copy)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func writeUpgradeStateFile(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatalf("encode state %s: %v", path, err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write state %s: %v", path, err)
	}
}
