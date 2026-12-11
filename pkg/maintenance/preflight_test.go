package maintenance

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/controlplane"
)

// preflightService builds the maintenance flow over fake cluster objects.
func preflightService(t *testing.T, objects ...runtime.Object) *Service {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, gvk := range []schema.GroupVersionKind{
		{Version: "v1", Kind: "Node"},
		{Group: "kos.tsic.top", Version: "v1beta1", Kind: "Volume"},
		{Group: "kos.tsic.top", Version: "v1beta1", Kind: "Application"},
	} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			volumeResource:      "VolumeList",
			applicationResource: "ApplicationList",
		},
		objects...,
	)
	return &Service{Dynamic: client}
}

// nodeObject is one run-kernel node.
func nodeObject(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": name},
	}}
}

// volumeObject is one kernel volume on a node.
func volumeObject(namespace, name, mobility, node string) *unstructured.Unstructured {
	status := map[string]any{}
	if node != "" {
		status["node"] = node
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kos.tsic.top/v1beta1",
		"kind":       "Volume",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec":       map[string]any{"mobility": mobility},
		"status":     status,
	}}
}

// applicationObject is one kernel application declaring volumes.
func applicationObject(namespace, name, declaredNamespace string, volumes ...string) *unstructured.Unstructured {
	declared := make([]any, 0, len(volumes))
	for _, name := range volumes {
		declared = append(declared, name)
	}
	spec := map[string]any{"volumes": declared}
	if declaredNamespace != "" {
		spec["namespace"] = declaredNamespace
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kos.tsic.top/v1beta1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec":       spec,
	}}
}

// TestPreflight__reportsApplicationsVolumesDowntimeAndUnhealthy pins C-65's
// preflight: the node-local application and the volume whose data sits on the
// node are reported, with the declared downtime.
func TestPreflight__reportsApplicationsVolumesDowntimeAndUnhealthy(t *testing.T) {
	service := preflightService(t,
		nodeObject("kos-a"),
		volumeObject("shop", "data", "node-local", "kos-a"),
		volumeObject("shop", "cache", "cluster-movable", ""),
		volumeObject("shop", "elsewhere", "node-local", "kos-b"),
		applicationObject("shop", "db", "", "data"),
		applicationObject("shop", "movable", "", "cache"),
	)
	report, failure := service.Preflight(context.Background(), controlplane.MaintenanceRequest{Node: "kos-a", Downtime: "15m"})
	if failure != nil {
		t.Fatalf("preflight: %v", failure)
	}
	if report.Node != "kos-a" || report.Downtime != "15m" {
		t.Fatalf("report = %+v, want the node and the declared downtime", report)
	}
	if strings.Join(report.Volumes, ",") != "shop/data" {
		t.Fatalf("volumes = %v, want only the node-local volume on kos-a", report.Volumes)
	}
	if strings.Join(report.Applications, ",") != "shop/db" {
		t.Fatalf("applications = %v, want only the application bound to that volume", report.Applications)
	}

	// An application may declare its objects in another namespace; the volume
	// is then named there.
	service = preflightService(t,
		nodeObject("kos-a"),
		volumeObject("team-a", "data", "node-local", "kos-a"),
		applicationObject("shop", "db", "team-a", "data"),
	)
	report, failure = service.Preflight(context.Background(), controlplane.MaintenanceRequest{Node: "kos-a", Downtime: "1m"})
	if failure != nil {
		t.Fatalf("preflight: %v", failure)
	}
	if strings.Join(report.Volumes, ",") != "team-a/data" || strings.Join(report.Applications, ",") != "shop/db" {
		t.Fatalf("report = %+v, want the declared namespace's volume and the application", report)
	}
}

// TestPreflight__marksWhatItCannotJudgeUndetermined pins the refusal rule: a
// missing downtime, a node-local volume with no recorded node and an
// application whose declared volume has no object are each undetermined, never
// approved by default.
func TestPreflight__marksWhatItCannotJudgeUndetermined(t *testing.T) {
	service := preflightService(t,
		nodeObject("kos-a"),
		volumeObject("shop", "orphan", "node-local", ""),
		applicationObject("shop", "web", "", "missing"),
	)
	report, failure := service.Preflight(context.Background(), controlplane.MaintenanceRequest{Node: "kos-a"})
	if failure != nil {
		t.Fatalf("preflight: %v", failure)
	}
	if report.Downtime != "" || len(report.Applications) != 0 || len(report.Volumes) != 0 {
		t.Fatalf("report = %+v, want no approved application or volume", report)
	}
	want := map[string]string{
		"downtime":      "未声明",
		"卷 shop/orphan": "没有记录",
		"应用 shop/web":   "没有卷对象",
	}
	if len(report.Undetermined) != len(want) {
		t.Fatalf("undetermined = %+v, want %d items", report.Undetermined, len(want))
	}
	for _, item := range report.Undetermined {
		fragment, ok := want[item.Item]
		if !ok {
			t.Fatalf("unexpected undetermined item %+v", item)
		}
		if !strings.Contains(item.Reason, fragment) {
			t.Fatalf("item %q reason = %q, want %q", item.Item, item.Reason, fragment)
		}
	}
}

// TestPreflight__refusesADowntimeItCannotParse pins the field judgment: a
// duration Go cannot parse, or a negative one, is a validation failure rather
// than a report the flow proceeds with.
func TestPreflight__refusesADowntimeItCannotParse(t *testing.T) {
	service := preflightService(t, nodeObject("kos-a"))
	for _, downtime := range []string{"soon", "-5m"} {
		_, failure := service.Preflight(context.Background(), controlplane.MaintenanceRequest{Node: "kos-a", Downtime: downtime})
		if failure == nil {
			t.Fatalf("downtime %q was accepted", downtime)
		}
		if failure.Code != controlplane.CodeInvalidField || failure.Stage != controlplane.StageValidate {
			t.Fatalf("failure = %+v, want a validation failure", failure)
		}
	}
}

// TestPreflight__reportsAMissingNodeAsANotFound pins the read: a node the
// cluster does not hold names the reason and asks the operator to act, instead
// of reporting an empty maintenance.
func TestPreflight__reportsAMissingNodeAsANotFound(t *testing.T) {
	service := preflightService(t)
	_, failure := service.Preflight(context.Background(), controlplane.MaintenanceRequest{Node: "kos-z", Downtime: "5m"})
	if failure == nil || failure.Code != controlplane.CodeNotFound {
		t.Fatalf("failure = %+v, want a not-found result", failure)
	}
	if !strings.Contains(failure.Message, "kos-z") {
		t.Fatalf("message = %q, want the node named", failure.Message)
	}
}

// TestPreflight__reportsAnUnreadablePlacementAsAReadFailure pins the read path:
// a list the server refuses fails the preflight instead of reporting an empty
// placement.
func TestPreflight__reportsAnUnreadablePlacementAsAReadFailure(t *testing.T) {
	service := preflightService(t, nodeObject("kos-a"))
	service.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "volumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("store unavailable"))
	})
	_, failure := service.Preflight(context.Background(), controlplane.MaintenanceRequest{Node: "kos-a", Downtime: "5m"})
	if failure == nil || failure.Stage != controlplane.StageRead {
		t.Fatalf("failure = %+v, want a read failure", failure)
	}
	if failure.Code == "" {
		t.Fatalf("failure = %+v, want a kernel error code", failure)
	}
}
