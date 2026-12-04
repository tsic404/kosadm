package main

import (
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/tsic404/kosadm/pkg/install"
)

// claimServedWorkload is a running control plane whose database lives on the
// installation's state claim: the file is cluster storage, not a host path.
func claimServedWorkload() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: install.ControlPlaneName, Namespace: install.DefaultNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:         install.ControlPlaneName,
					Args:         []string{"-database", install.DatabasePath},
					VolumeMounts: []corev1.VolumeMount{{Name: install.DataVolume, MountPath: install.StateDirectory}},
				}},
				Volumes: []corev1.Volume{{Name: install.DataVolume, VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: install.DataClaimName},
				}}},
			}},
		},
	}
}

// TestSettleUpgradeDeliveryRefusesAClaimBackedDatabase pins the upgrade of a
// claim-backed installation: the running workload reads its database from the
// state claim, and this package cannot re-render that delivery or open the
// claim's file. Any upgrade would replace a live database with a host file that
// does not hold its accounts, so the run refuses and names the recovery
// instead of starting the control plane on an empty database (C-54, C-61).
func TestSettleUpgradeDeliveryRefusesAClaimBackedDatabase(t *testing.T) {
	path := databaseOnThisHost(t)
	cases := map[string]string{
		"no flags":        "",
		"seeded database": path,
		"node pin only":   "",
	}
	for name, identity := range cases {
		t.Run(name, func(t *testing.T) {
			namedNode := ""
			if name == "seeded database" || name == "node pin only" {
				namedNode = "node-a"
			}
			_, err := settleOnHost(t, "node-a", identity, namedNode,
				claimServedWorkload(), clusterNode("node-a", "node-a"))
			if err == nil {
				t.Fatal("the upgrade accepted a claim-backed database")
			}
			var coded exitError
			if !errors.As(err, &coded) || coded.code != 2 {
				t.Fatalf("refusal = %v, want a usage error", err)
			}
			for _, want := range []string{install.DataClaimName, "PersistentVolumeClaim", "--identity-database"} {
				if !strings.Contains(coded.message, want) {
					t.Fatalf("refusal %q does not name %q", coded.message, want)
				}
			}
		})
	}
}
