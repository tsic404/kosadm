package maintenance

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/controlplane"
)

// TestPreflight__reportsPlacedApplicationsAndVolumesWithTheDeclaredDowntime
// covers C-65's preflight: the node-local application whose data sits on the
// node is named together with its volume, and the operator's estimate is
// carried into the report.
func TestPreflight__reportsPlacedApplicationsAndVolumesWithTheDeclaredDowntime(t *testing.T) {
	client := preflightClient(t,
		preflightNode("node-a"),
		preflightUnstructured(t, preflightVolume("shop", "data", "node-a")),
		preflightUnstructured(t, preflightApplication("shop", "web", "shop", []string{"data"},
			[]v1beta1.ObjectRef{{Kind: "Deployment", Namespace: "shop", Name: "web"}})),
	)
	report, failure := (&Service{Dynamic: client}).Preflight(context.Background(),
		controlplane.MaintenanceRequest{Node: "node-a", Downtime: "15m"})
	if failure != nil {
		t.Fatalf("preflight: %v", failure)
	}
	if report.Node != "node-a" {
		t.Fatalf("report node = %q, want node-a", report.Node)
	}
	if len(report.Applications) != 1 || report.Applications[0] != "shop/web" {
		t.Fatalf("applications = %v, want [shop/web]", report.Applications)
	}
	if len(report.Volumes) != 1 || report.Volumes[0] != "shop/data" {
		t.Fatalf("volumes = %v, want [shop/data]", report.Volumes)
	}
	if report.Downtime != "15m" {
		t.Fatalf("downtime = %q, want 15m", report.Downtime)
	}
	if len(report.Undetermined) != 0 {
		t.Fatalf("undetermined = %+v, want none", report.Undetermined)
	}
}

// TestPreflight__marksMissingDowntimeUndetermined covers C-65's refusal to
// guess: an undeclared estimate is an item the flow cannot judge, and a value
// it cannot parse is a validation failure rather than an empty estimate.
func TestPreflight__marksMissingDowntimeUndetermined(t *testing.T) {
	service := &Service{Dynamic: preflightClient(t, preflightNode("node-a"))}

	report, failure := service.Preflight(context.Background(), controlplane.MaintenanceRequest{Node: "node-a"})
	if failure != nil {
		t.Fatalf("preflight: %v", failure)
	}
	if report.Downtime != "" {
		t.Fatalf("downtime = %q, want none", report.Downtime)
	}
	if len(report.Undetermined) != 1 {
		t.Fatalf("undetermined = %+v, want the downtime item", report.Undetermined)
	}
	item := report.Undetermined[0]
	if item.Item != "downtime" || item.Reason == "" {
		t.Fatalf("undetermined item = %+v, want the downtime with a reason", item)
	}

	for _, downtime := range []string{"soon", "-5m"} {
		t.Run(downtime, func(t *testing.T) {
			_, failure := service.Preflight(context.Background(),
				controlplane.MaintenanceRequest{Node: "node-a", Downtime: downtime})
			if failure == nil || failure.Code != controlplane.CodeInvalidField {
				t.Fatalf("failure = %+v, want an invalid downtime field", failure)
			}
		})
	}
}

// TestPreflight__refusesAnUnknownNode covers C-65's entry check: a node the
// cluster does not hold fails the preflight and names it, so an empty report
// never reads as an unaffected node.
func TestPreflight__refusesAnUnknownNode(t *testing.T) {
	service := &Service{Dynamic: preflightClient(t, preflightNode("node-a"))}

	_, failure := service.Preflight(context.Background(),
		controlplane.MaintenanceRequest{Node: "node-b", Downtime: "10m"})
	if failure == nil || failure.Code != controlplane.CodeNotFound {
		t.Fatalf("failure = %+v, want the unknown node refused", failure)
	}
	if !strings.Contains(failure.Message, "node-b") {
		t.Fatalf("failure %q does not name node-b", failure.Message)
	}
}

// preflightClient is the fake dynamic client the maintenance reads go through.
func preflightClient(t *testing.T, objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("register the core kinds: %v", err)
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{
			volumeResource:      "VolumeList",
			applicationResource: "ApplicationList",
		}, objects...)
}

// preflightNode writes one node object.
func preflightNode(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{},
	}}
}

// preflightVolume writes one node-local volume bound to node.
func preflightVolume(namespace, name, node string) *v1beta1.Volume {
	return &v1beta1.Volume{
		TypeMeta: metav1.TypeMeta{
			APIVersion: api.Group + "/v1beta1",
			Kind:       "Volume",
		},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       v1beta1.VolumeSpec{Mobility: v1beta1.VolumeMobilityNodeLocal},
		Status:     v1beta1.VolumeStatus{Node: node},
	}
}

// preflightApplication writes one application that declares volumes and the
// objects it rendered.
func preflightApplication(namespace, name, target string, volumes []string, rendered []v1beta1.ObjectRef) *v1beta1.Application {
	return &v1beta1.Application{
		TypeMeta: metav1.TypeMeta{
			APIVersion: api.Group + "/v1beta1",
			Kind:       "Application",
		},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: v1beta1.ApplicationSpec{
			Namespace: target,
			Volumes:   volumes,
		},
		Status: v1beta1.ApplicationStatus{Rendered: rendered},
	}
}

// preflightUnstructured converts one typed object into the shape the dynamic
// client stores.
func preflightUnstructured(t *testing.T, object any) *unstructured.Unstructured {
	t.Helper()
	converted, err := runtime.DefaultUnstructuredConverter.ToUnstructured(object)
	if err != nil {
		t.Fatalf("convert %T: %v", object, err)
	}
	return &unstructured.Unstructured{Object: converted}
}
