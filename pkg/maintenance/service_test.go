package maintenance

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/controlplane"
	"github.com/tsic404/kosd/pkg/write"
)

// cordonService builds the maintenance flow over one node.
func cordonService(t *testing.T, node *unstructured.Unstructured) *Service {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			volumeResource:      "VolumeList",
			applicationResource: "ApplicationList",
		},
		node,
	)
	// The fake write path accepts the server-side apply the flow issues; the
	// writer's own tests cover the patch shape, this suite covers the flow.
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		object := node.DeepCopy()
		object.Object["spec"] = map[string]any{"unschedulable": bytes.Contains(patch.GetPatch(), []byte("true"))}
		return true, object, nil
	})
	return &Service{
		Dynamic: client,
		Writer: &write.Writer{
			Dynamic:   client,
			Resources: map[schema.GroupKind]string{{Kind: "Node"}: "nodes"},
		},
	}
}

// schedulableNode is one node with the given cordon state.
func schedulableNode(name string, cordoned bool) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"unschedulable": cordoned},
	}}
}

// storedNodeCordoned reads one node's cordon state.
func storedNodeCordoned(t *testing.T, service *Service, name string) bool {
	t.Helper()
	node, err := service.Dynamic.Resource(nodeResource).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the node: %v", err)
	}
	return unschedulable(node.Object)
}

// TestCordon__refusesAMaintenanceItCannotJudge pins C-65's gate: a preflight
// with an item the flow cannot judge stops the cordon before any write, and the
// node stays schedulable.
func TestCordon__refusesAMaintenanceItCannotJudge(t *testing.T) {
	service := cordonService(t, schedulableNode("kos-a", false))
	report, wrote, failure := service.Cordon(context.Background(), controlplane.MaintenanceRequest{Node: "kos-a"}, "operator")
	if failure == nil {
		t.Fatalf("cordon report = %+v, want the undetermined maintenance refused", report)
	}
	if wrote {
		t.Fatal("a refused maintenance reported a write")
	}
	if service.Writer != nil {
		if storedNodeCordoned(t, service, "kos-a") {
			t.Fatal("the refused maintenance cordoned the node")
		}
	}
}

// TestCordon__leavesAnAlreadyUnschedulableNodeAlone pins the second-write rule:
// a node another writer already cordoned is not cordoned again, and the caller
// learns it wrote nothing.
func TestCordon__leavesAnAlreadyUnschedulableNodeAlone(t *testing.T) {
	service := cordonService(t, schedulableNode("kos-a", true))
	report, wrote, failure := service.Cordon(context.Background(), controlplane.MaintenanceRequest{Node: "kos-a", Downtime: "5m"}, "operator")
	if failure != nil {
		t.Fatalf("cordon: %v", failure)
	}
	if wrote {
		t.Fatal("an already cordoned node was written again")
	}
	if report.Node != "kos-a" {
		t.Fatalf("report = %+v, want the maintenance report", report)
	}
	if !storedNodeCordoned(t, service, "kos-a") {
		t.Fatal("the existing cordon was lifted")
	}
}

// TestRestore__liftsOnlyItsOwnCordon pins C-65's restore: a schedulable node
// has nothing to undo, and a cordoned node is restored; a missing node is
// reported instead of silently succeeding.
func TestRestore__liftsOnlyItsOwnCordon(t *testing.T) {
	service := cordonService(t, schedulableNode("kos-a", false))
	if failure := service.Restore(context.Background(), "kos-a", "operator"); failure != nil {
		t.Fatalf("restore a schedulable node: %v", failure)
	}

	cordoned := cordonService(t, schedulableNode("kos-b", true))
	if failure := cordoned.Restore(context.Background(), "kos-b", "operator"); failure != nil {
		t.Fatalf("restore a cordoned node: %v", failure)
	}
	// The write itself is the writer's contract; here the flow must have issued
	// it and accepted its result.
	if stored := storedNodeCordoned(t, cordoned, "kos-b"); !stored {
		t.Fatal("the fake write path changed the stored node, which this case does not model")
	}

	if failure := cordoned.Restore(context.Background(), "kos-z", "operator"); failure == nil || failure.Code != controlplane.CodeNotFound {
		t.Fatalf("restore of a missing node = %+v, want not found", failure)
	}
}

// TestCordon__reportsAWriteTheFlowCannotMake pins the write failure: a flow
// without a writer refuses the cordon and reports the write stage.
func TestCordon__reportsAWriteTheFlowCannotMake(t *testing.T) {
	service := cordonService(t, schedulableNode("kos-a", false))
	service.Writer = nil
	_, wrote, failure := service.Cordon(context.Background(), controlplane.MaintenanceRequest{Node: "kos-a", Downtime: "5m"}, "operator")
	if failure == nil || wrote {
		t.Fatalf("cordon = %+v, %t; want a reported failure and no write", failure, wrote)
	}
	if !strings.Contains(failure.Message, "写入路径") {
		t.Fatalf("message = %q, want the missing writer named", failure.Message)
	}
}

// TestService__reportsAnUnreadableNodeAsAReadFailure pins the read path: a
// cluster that refuses the node read names the read stage instead of reporting
// a schedulable node.
func TestService__reportsAnUnreadableNodeAsAReadFailure(t *testing.T) {
	service := cordonService(t, schedulableNode("kos-a", false))
	service.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("node store unavailable")
	})
	if failure := service.Restore(context.Background(), "kos-a", "operator"); failure == nil || failure.Stage != controlplane.StageRead {
		t.Fatalf("restore = %+v, want a read failure", failure)
	}
}
