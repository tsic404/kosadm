package install

import (
	"testing"
)

// TestRender__InstallsTheExtensionExecutorIdentity pins the deployable boundary
// ADR-048 requires: an account of its own, the two cluster facts it reads, the
// workload and the service the control plane calls, with the control-plane
// database and the package directory mounted read-only.
func TestRender__InstallsTheExtensionExecutorIdentity(t *testing.T) {
	plan := Plan{
		Mode: ModeExisting, Owner: "owner", Applications: []string{"shop"},
		Database: &DatabaseDelivery{Path: DatabasePath, Node: "node-1", Owner: DatabaseIdentity{UID: 1000, GID: 1000}},
	}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	documentByName(t, documents, "ServiceAccount", WriteExecutorServiceAccount)
	binding := documentByName(t, documents, "ClusterRoleBinding", WriteExecutorServiceAccount)
	subjects := nestedSlice(t, binding, "subjects")
	if len(subjects) != 1 {
		t.Fatalf("subjects = %v, want the executor alone", subjects)
	}
	subject := subjects[0].(map[string]any)
	if subject["name"] != WriteExecutorServiceAccount || subject["namespace"] != DefaultNamespace {
		t.Fatalf("subject = %v, want the executor account", subject)
	}
	documentByName(t, documents, "Service", WriteExecutorName)

	executor := documentByName(t, documents, "Deployment", WriteExecutorName)
	containers := nestedSlice(t, executor, "spec", "template", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("containers = %v, want one executor", containers)
	}
	container := containers[0].(map[string]any)
	if !carriesArgument(container, "write-executor") {
		t.Fatalf("args = %v, want the executor mode", container["args"])
	}
	for _, pair := range [][2]string{
		{"--packages", PackageDirectory},
		{"--address", ":9444"},
		{"--caller-account", "system:serviceaccount:" + DefaultNamespace + ":" + ControlPlaneServiceAccount},
	} {
		if !hasArgument(container, pair[0], pair[1]) {
			t.Fatalf("args = %v, want %s %s", container["args"], pair[0], pair[1])
		}
	}
	if !hasArgument(container, "--application", "shop") {
		t.Fatalf("args = %v, want the approved application namespace", container["args"])
	}
	mounts, _ := container["volumeMounts"].([]any)
	if !hasReadOnlyMount(mounts, PackageVolume, PackageDirectory) {
		t.Fatalf("volumeMounts = %v, want the package directory read-only", mounts)
	}
	if !hasReadOnlyMount(mounts, DatabaseVolume, StateDirectory) {
		t.Fatalf("volumeMounts = %v, want the database directory read-only", mounts)
	}
	if !hasArgument(controlPlaneContainer(t, deploymentDocument(t, documents)), "-extension-writer-url",
		"http://"+WriteExecutorName+"."+DefaultNamespace+".svc:9444") {
		t.Fatalf("the control plane is not pointed at the executor")
	}
}

// TestRender__KeepsExtensionWritesOffTheControlPlaneIdentity pins the other half
// of the boundary: neither the control-plane role nor the executor's static role
// reaches an extension group. The per-instance grants are written later by the
// installation's controller (KOSD-C-103).
func TestRender__KeepsExtensionWritesOffTheControlPlaneIdentity(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"shop"}})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, name := range []string{ControlPlaneName, WriteExecutorServiceAccount} {
		role := documentByName(t, documents, "ClusterRole", name)
		for _, raw := range nestedSlice(t, role, "rules") {
			rule := raw.(map[string]any)
			groups := stringsOf(rule["apiGroups"])
			if containsString(groups, "*") {
				t.Fatalf("cluster role %s grants a wildcard group: %v", name, groups)
			}
			for _, group := range groups {
				if group == "kos.tsic.top" || group == "" || group == "admissionregistration.k8s.io" ||
					group == "apiextensions.k8s.io" || group == "authentication.k8s.io" ||
					group == "rbac.authorization.k8s.io" || group == "storage.k8s.io" ||
					group == "networking.k8s.io" || group == "apps" {
					continue
				}
				t.Fatalf("cluster role %s reaches extension group %q", name, group)
			}
		}
	}
}

// carriesArgument reports whether one argument list names a bare flag.
func carriesArgument(container map[string]any, flag string) bool {
	args, _ := container["args"].([]any)
	for _, raw := range args {
		if text, _ := raw.(string); text == flag {
			return true
		}
	}
	return false
}
