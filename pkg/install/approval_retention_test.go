package install

import (
	"context"
	"errors"
	"reflect"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/pkg/approval"
)

var (
	approvalConfigMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	approvalNamespacesGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// TestInstall__retainsApprovalLedgerAcrossWorkloadFailure pins ADM-C-71: a
// clean install that fails while producing or readying the control-plane
// workload keeps the run registration ledger (revision 0 or an accepted
// revision 1), status reports ready without a workload, and a retry neither
// rolls the ledger back nor overwrites it.
func TestInstall__retainsApprovalLedgerAcrossWorkloadFailure(t *testing.T) {
	supported := digestOf("a")
	entry := approvalEntry("shop", "demo-widgets", "widgets", "widgets", supported)
	cases := []struct {
		name     string
		revision string
		accepted []approval.Entry
		workload string
	}{
		{name: "workload update failure keeps revision zero", revision: "0", workload: "workload"},
		{name: "readiness failure keeps revision zero", revision: "0", workload: "ready"},
		{name: "readiness failure keeps accepted revision one", revision: "1", accepted: []approval.Entry{entry}, workload: "ready"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newInstallFixture(t)
			plan := existingPlan()
			canonicalEntries := approval.CanonicalEntries(testCase.accepted)
			if len(testCase.accepted) > 0 {
				argument, err := approval.CanonicalInput(approval.Input{Revision: testCase.revision, Entries: testCase.accepted})
				if err != nil {
					t.Fatalf("canonical approval input: %v", err)
				}
				plan.ApprovalArgument = argument
			}
			readyAttempts := 0
			if testCase.workload == "workload" {
				fixture.injections = []Injection{{Point: StepControlPlane, Hit: 1}}
			} else {
				fixture.ready = func(context.Context) error {
					readyAttempts++
					if readyAttempts == 1 {
						if len(testCase.accepted) > 0 {
							updateRegistrationLedger(t, fixture.dynamic, testCase.revision, testCase.accepted)
						}
						return errors.New("control plane is not ready")
					}
					return nil
				}
			}
			runner := fixture.build(t, plan)
			first, err := runner.Install(context.Background())
			if err == nil {
				t.Fatalf("first install succeeded despite the injected failure: %+v", first)
			}
			if !first.RolledBack {
				t.Fatalf("first install rollback failed: %+v", first)
			}

			// The ledger and its namespace survive; the workload does not.
			if _, err := fixture.dynamic.Resource(approvalNamespacesGVR).Get(context.Background(), plan.Namespace, metav1.GetOptions{}); err != nil {
				t.Fatalf("installation namespace was rolled back with the retained ledger: %v", err)
			}
			if _, err := fixture.kube.AppsV1().Deployments(plan.Namespace).Get(context.Background(), ControlPlaneName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("control-plane deployment survived the failed install: %v", err)
			}
			before := approvalRegistrationData(t, fixture)
			ledgerBefore, present, err := approval.ParseLedger(before)
			if err != nil || !present {
				t.Fatalf("retained ledger = %+v present=%v err=%v, want present and valid", ledgerBefore, present, err)
			}
			if ledgerBefore.LastAcceptedRevision != testCase.revision ||
				!reflect.DeepEqual(approval.CanonicalEntries(ledgerBefore.Entries), canonicalEntries) {
				t.Fatalf("retained ledger = %+v, want revision %q with entries %+v", ledgerBefore, testCase.revision, canonicalEntries)
			}

			status, err := ReadInstallationStatus(context.Background(), fixture.kube, fixture.dynamic, plan.Namespace, EmbeddedCapabilityIndex())
			if err != nil {
				t.Fatalf("read status after failed install: %v", err)
			}
			statusEntries := canonicalEntries
			if statusEntries == nil {
				statusEntries = []approval.Entry{}
			}
			if status.State != ApprovalStateReady || status.ControllerImageDigest != "" ||
				status.ControllerSupport != ControllerUnknown || status.LastAcceptedRevision == nil ||
				*status.LastAcceptedRevision != testCase.revision ||
				!reflect.DeepEqual(status.Entries, statusEntries) || len(status.ApprovalDiagnostics) != 0 {
				t.Fatalf("status after failed install = %+v, want ready with the retained ledger", status)
			}

			// The retry finishes and leaves the retained ledger byte-for-byte
			// unchanged rather than resetting it to revision 0.
			if testCase.workload == "workload" {
				runner.injections = nil
			}
			second, err := runner.Install(context.Background())
			if err != nil {
				t.Fatalf("retry install: %v", err)
			}
			if !second.Completed {
				t.Fatalf("retry install = %+v, want completed", second)
			}
			after := approvalRegistrationData(t, fixture)
			ledgerAfter, present, err := approval.ParseLedger(after)
			if err != nil || !present {
				t.Fatalf("ledger after retry = %+v present=%v err=%v", ledgerAfter, present, err)
			}
			if ledgerAfter.LastAcceptedRevision != testCase.revision ||
				!reflect.DeepEqual(approval.CanonicalEntries(ledgerAfter.Entries), canonicalEntries) {
				t.Fatalf("retry changed the ledger: %+v -> %+v", ledgerBefore, ledgerAfter)
			}
		})
	}
}

func approvalRegistrationData(t *testing.T, fixture *installFixture) map[string]string {
	t.Helper()
	object, err := fixture.dynamic.Resource(approvalConfigMapsGVR).Namespace("kos-system").Get(
		context.Background(), ControllerRuntimeConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read retained run registration: %v", err)
	}
	data, _, err := unstructured.NestedStringMap(object.Object, "data")
	if err != nil {
		t.Fatalf("decode retained run registration: %v", err)
	}
	return data
}

func updateRegistrationLedger(t *testing.T, client dynamic.Interface, revision string, entries []approval.Entry) {
	t.Helper()
	resource := client.Resource(approvalConfigMapsGVR).Namespace("kos-system")
	object, err := resource.Get(context.Background(), ControllerRuntimeConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read registration to accept revision %s: %v", revision, err)
	}
	data, _, err := unstructured.NestedStringMap(object.Object, "data")
	if err != nil {
		t.Fatalf("decode registration data: %v", err)
	}
	states := map[string]string{}
	for _, entry := range entries {
		states[entry.CanonicalKey()] = approval.StatePending
	}
	ledgerData, err := approval.LedgerData(approval.Ledger{
		LastAcceptedRevision: revision,
		Entries:              entries,
		States:               states,
		Bindings:             []approval.Binding{},
	})
	if err != nil {
		t.Fatalf("render accepted ledger: %v", err)
	}
	for key, value := range ledgerData {
		data[key] = value
	}
	data[approval.DiagnosticsKey] = "[]"
	if err := unstructured.SetNestedStringMap(object.Object, data, "data"); err != nil {
		t.Fatalf("encode accepted ledger: %v", err)
	}
	if _, err := resource.Update(context.Background(), object, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("write accepted ledger: %v", err)
	}
}
