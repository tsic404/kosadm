package maintenance

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/controlplane"
	"github.com/tsic404/kosd/pkg/write"
)

// TestCordon__writesTheUnschedulableFieldAndRecordsPlannedMaintenance covers
// C-65's second step: the node object carries the unschedulable field after the
// write, and the trail attributes the planned maintenance to the caller.
func TestCordon__writesTheUnschedulableFieldAndRecordsPlannedMaintenance(t *testing.T) {
	client := preflightClient(t, cordonNode("node-a", false))
	auditor := &recordingAuditor{}
	service := &Service{
		Dynamic: client,
		Writer:  &write.Writer{Dynamic: client},
		Auditor: auditor,
	}

	report, wrote, failure := service.Cordon(context.Background(),
		controlplane.MaintenanceRequest{Node: "node-a", Downtime: "10m"}, "owner")
	if failure != nil {
		t.Fatalf("cordon: %v", failure)
	}
	if !wrote {
		t.Fatal("the cordon reports no write although the node was schedulable")
	}
	if report.Node != "node-a" {
		t.Fatalf("report node = %q, want node-a", report.Node)
	}
	if !cordonUnschedulable(t, client, "node-a") {
		t.Fatal("the stored node is still schedulable")
	}
	if len(auditor.records) != 1 {
		t.Fatalf("records = %+v, want the planned maintenance", auditor.records)
	}
	record := auditor.records[0]
	if record.Verb != controlplane.VerbMaintain || record.Result != controlplane.ResultAccepted {
		t.Fatalf("record = %+v, want an accepted maintenance", record)
	}
	if record.Actor != "owner" || record.Object.Kind != "Node" || record.Object.Name != "node-a" {
		t.Fatalf("record = %+v, want node-a attributed to owner", record)
	}
	if record.Source != controlplane.SourceAPI {
		t.Fatalf("record source = %q, want the API", record.Source)
	}
}

// TestRestore__liftsTheCordonAndRecordsTheRestore covers C-65's fourth step: the
// field comes off the stored node and the trail carries the restore.
func TestRestore__liftsTheCordonAndRecordsTheRestore(t *testing.T) {
	client := preflightClient(t, cordonNode("node-a", true))
	auditor := &recordingAuditor{}
	service := &Service{
		Dynamic: client,
		Writer:  &write.Writer{Dynamic: client},
		Auditor: auditor,
	}

	if failure := service.Restore(context.Background(), "node-a", "owner"); failure != nil {
		t.Fatalf("restore: %v", failure)
	}
	if cordonUnschedulable(t, client, "node-a") {
		t.Fatal("the stored node is still unschedulable")
	}
	if len(auditor.records) != 1 {
		t.Fatalf("records = %+v, want the restore", auditor.records)
	}
	record := auditor.records[0]
	if record.Verb != controlplane.VerbRestore || record.Result != controlplane.ResultAccepted {
		t.Fatalf("record = %+v, want an accepted restore", record)
	}
	if record.Actor != "owner" || record.Object.Name != "node-a" {
		t.Fatalf("record = %+v, want node-a attributed to owner", record)
	}
}

// TestCordon__alreadyUnschedulableWritesNothingAndRecordsNothing covers C-65's
// no-second-write rule: a node another writer already cordoned keeps its cordon
// and the caller's trail gains no entry.
func TestCordon__alreadyUnschedulableWritesNothingAndRecordsNothing(t *testing.T) {
	client := preflightClient(t, cordonNode("node-a", true))
	auditor := &recordingAuditor{}
	service := &Service{
		Dynamic: client,
		Writer:  &write.Writer{Dynamic: client},
		Auditor: auditor,
	}

	report, wrote, failure := service.Cordon(context.Background(),
		controlplane.MaintenanceRequest{Node: "node-a", Downtime: "10m"}, "owner")
	if failure != nil {
		t.Fatalf("cordon: %v", failure)
	}
	if wrote {
		t.Fatal("the cordon claims a write it did not make")
	}
	if report.Node != "node-a" {
		t.Fatalf("report node = %q, want the preflight report of node-a", report.Node)
	}
	for _, action := range client.Actions() {
		switch action.GetVerb() {
		case "patch", "update", "create", "delete":
			t.Fatalf("the fake client saw a write: %s %s", action.GetVerb(), action.GetResource())
		}
	}
	if len(auditor.records) != 0 {
		t.Fatalf("records = %+v, want none", auditor.records)
	}
}

// TestCordon__recordsAFailedWriteWithItsReason covers C-14 over a failed
// maintenance: the refused write leaves a failed record, its reason reaches the
// trail, and the caller learns the failure.
func TestCordon__recordsAFailedWriteWithItsReason(t *testing.T) {
	client := preflightClient(t, cordonNode("node-a", false))
	client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the node write was refused")
	})
	auditor := &recordingAuditor{}
	logs := &bytes.Buffer{}
	service := &Service{
		Dynamic: client,
		Writer:  &write.Writer{Dynamic: client},
		Auditor: auditor,
		Log:     slog.New(slog.NewTextHandler(logs, nil)),
	}

	_, wrote, failure := service.Cordon(context.Background(),
		controlplane.MaintenanceRequest{Node: "node-a", Downtime: "10m"}, "owner")
	if failure == nil || failure.Code != controlplane.CodeWriteFailed {
		t.Fatalf("failure = %+v, want the refused write", failure)
	}
	if failure.Message == "" {
		t.Fatal("the failure carries no reason")
	}
	if wrote {
		t.Fatal("the failed cordon reports a write")
	}
	if len(auditor.records) != 1 {
		t.Fatalf("records = %+v, want the failed attempt", auditor.records)
	}
	record := auditor.records[0]
	if record.Verb != controlplane.VerbMaintain || record.Result != controlplane.ResultFailed {
		t.Fatalf("record = %+v, want a failed maintenance", record)
	}
	if !strings.Contains(logs.String(), "the node write was refused") {
		t.Fatalf("trail %q does not carry the write's reason", logs.String())
	}
}

// cordonNode writes one node object in the requested scheduling state. It is
// typed so the fake server stores a Node the apply patch can merge into.
func cordonNode(name string, unschedulable bool) *corev1.Node {
	return &corev1.Node{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
	}
}

// cordonUnschedulable reads the stored scheduling state of one node.
func cordonUnschedulable(t *testing.T, client dynamic.Interface, name string) bool {
	t.Helper()
	object, err := client.Resource(nodeResource).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read node %s: %v", name, err)
	}
	cordoned, _, err := unstructured.NestedBool(object.Object, "spec", "unschedulable")
	if err != nil {
		t.Fatalf("read node %s scheduling state: %v", name, err)
	}
	return cordoned
}
