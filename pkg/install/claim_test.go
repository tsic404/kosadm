package install

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
)

// claimWorkload is a control-plane workload whose database lives on the
// installation's state claim: the file is cluster storage, not a host path.
func claimWorkload() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: ControlPlaneName, Namespace: DefaultNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:         ControlPlaneName,
					Args:         []string{"-database", DatabasePath},
					VolumeMounts: []corev1.VolumeMount{{Name: DataVolume, MountPath: StateDirectory}},
				}},
				Volumes: []corev1.Volume{{Name: DataVolume, VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: DataClaimName},
				}}},
			}},
		},
	}
}

// TestServedDatabaseReportsAClaimBackedDatabase pins the claim form as its own
// delivery: the file is served from cluster storage, so the read reports the
// claim and no node. Mistaking it for a host path is what would make an upgrade
// rebuild the running database as one node's file (C-54, C-61).
func TestServedDatabaseReportsAClaimBackedDatabase(t *testing.T) {
	served, found, err := ServedDatabase(context.Background(),
		kubernetesfake.NewSimpleClientset(claimWorkload()), DefaultNamespace)
	if err != nil {
		t.Fatalf("read the served database: %v", err)
	}
	if !found {
		t.Fatal("the workload serves a database and none was read")
	}
	if served.Claim != DataClaimName || served.Path != DatabasePath || served.Node != "" {
		t.Fatalf("served = %+v, want the claim %s serving %s without a node", served, DataClaimName, DatabasePath)
	}
}

// TestInheritDatabaseDeliveryLeavesAClaimAlone pins the inheritance rule: a
// claim delivery is never filled into Database, because rendering it as a host
// path would point the workload at a file the claim's data is not under.
func TestInheritDatabaseDeliveryLeavesAClaimAlone(t *testing.T) {
	inherited := InheritDatabaseDelivery(Plan{Mode: ModeExisting, Owner: "owner"},
		DatabaseDelivery{Path: DatabasePath, Claim: DataClaimName}, true)
	if inherited.Database != nil {
		t.Fatalf("inherited database = %+v, want the claim delivery left uninherited", inherited.Database)
	}
}
