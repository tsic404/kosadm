package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/markers"
)

// objectState builds one snapshot entry with the given labels and fields.
func objectState(labels map[string]string, fields map[string]string) ObjectState {
	if fields == nil {
		fields = map[string]string{}
	}
	return ObjectState{Labels: labels, Fields: fields}
}

// snapshotOf indexes entries by their key.
func snapshotOf(objects map[ObjectKey]ObjectState) *Snapshot {
	return &Snapshot{At: time.Now(), Objects: objects}
}

// TestVerdictAppliesTheWriterWhitelist pins C-15: the judgment is per writer,
// a KOS subject may write the kernel kinds, its namespace, an installed
// extension class and its own attributed downstream objects, and any other
// KOS write is a violation naming object and requester.
func TestVerdictAppliesTheWriterWhitelist(t *testing.T) {
	installer := "system:serviceaccount:kos-system:kos-installer"
	controller := "system:serviceaccount:kos-system:kos-control-plane"
	extensionKind := schema.GroupKind{Group: "widgets.example.test", Kind: "Widget"}

	downstreamKey := ObjectKey{Group: "apps", Kind: "Deployment", Namespace: "default", Name: "shop"}
	before := snapshotOf(map[ObjectKey]ObjectState{
		downstreamKey: objectState(nil, map[string]string{"spec.replicas": "1"}),
	})
	statefulKey := ObjectKey{Group: "apps", Kind: "StatefulSet", Namespace: "default", Name: "db"}
	roleBindingKey := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "RoleBinding", Namespace: "default", Name: ControlPlaneName}
	renderedBindingKey := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "RoleBinding", Namespace: "shop", Name: ControlPlaneName}
	extensionRoleKey := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "kube-system", Name: "widgets-reader"}
	after := snapshotOf(map[ObjectKey]ObjectState{
		downstreamKey: objectState(
			map[string]string{markers.ManagedBy: "kosd", markers.OwnerUID: "app-uid"},
			map[string]string{"spec.replicas": "2"},
		),
		statefulKey: objectState(map[string]string{markers.ManagedBy: "kosd"}, nil),
		roleBindingKey: objectState(nil, map[string]string{
			"roleRef.apiGroup": "rbac.authorization.k8s.io",
			"roleRef.kind":     "ClusterRole",
			"roleRef.name":     "cluster-admin",
		}),
		renderedBindingKey: objectState(nil, map[string]string{
			"roleRef.apiGroup": "rbac.authorization.k8s.io",
			"roleRef.kind":     "Role",
			"roleRef.name":     ControlPlaneName,
		}),
		extensionRoleKey: objectState(
			map[string]string{markers.ManagedBy: "kosd", markers.OwnerUID: "component-uid"}, nil,
		),
	})

	cases := []struct {
		name   string
		event  AuditEvent
		passed bool
	}{
		{
			name:   "kernel object",
			event:  AuditEvent{Verb: "update", User: installer, Object: v1beta1.ObjectRef{Group: "kos.tsic.top", Kind: "Application", Namespace: "default", Name: "shop"}},
			passed: true,
		},
		{
			name:   "installation namespace",
			event:  AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "kos-system", Name: "record"}},
			passed: true,
		},
		{
			name:   "extension class",
			event:  AuditEvent{Verb: "create", User: controller, Object: v1beta1.ObjectRef{Group: "widgets.example.test", Kind: "Widget", Namespace: "default", Name: "w"}},
			passed: true,
		},
		{
			name: "extension class definition",
			event: AuditEvent{Verb: "create", User: controller, Object: v1beta1.ObjectRef{
				Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition", Name: "widgets.widgets.example.test",
			}},
			passed: true,
		},
		{
			name: "rendered namespaced role",
			event: AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{
				Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "default", Name: ControlPlaneName,
			}},
			passed: true,
		},
		{
			name: "rendered-name role outside the granted namespaces",
			event: AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{
				Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "kube-system", Name: ControlPlaneName,
			}},
			passed: false,
		},
		{
			name: "binding that points at a cluster role",
			event: AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{
				Group: "rbac.authorization.k8s.io", Kind: "RoleBinding", Namespace: "default", Name: ControlPlaneName,
			}},
			passed: false,
		},
		{
			name: "rendered binding that points at the rendered role",
			event: AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{
				Group: "rbac.authorization.k8s.io", Kind: "RoleBinding", Namespace: "shop", Name: ControlPlaneName,
			}},
			passed: true,
		},
		{
			name: "extension role with attribution outside the granted namespaces",
			event: AuditEvent{Verb: "create", User: controller, Object: v1beta1.ObjectRef{
				Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "kube-system", Name: "widgets-reader",
			}},
			passed: true,
		},
		{
			name:   "attributed downstream object",
			event:  AuditEvent{Verb: "update", User: controller, Object: v1beta1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: "default", Name: "shop"}},
			passed: true,
		},
		{
			name:   "unattributed native object",
			event:  AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "kube-system", Name: "leak"}},
			passed: false,
		},
		{
			name:   "attributed native object without an owner",
			event:  AuditEvent{Verb: "create", User: controller, Object: v1beta1.ObjectRef{Group: "apps", Kind: "StatefulSet", Namespace: "default", Name: "db"}},
			passed: false,
		},
		{
			name:   "a cluster controller's write is not judged",
			event:  AuditEvent{Verb: "create", User: "system:serviceaccount:kube-system:statefulset-controller", Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "kube-system", Name: "leak"}},
			passed: true,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			verdict := Judgement{
				Before:          before,
				After:           after,
				Events:          []AuditEvent{testCase.event},
				Subjects:        []string{installer, controller},
				ExtensionKinds:  []schema.GroupKind{extensionKind},
				Namespace:       "kos-system",
				GrantNamespaces: []string{"default", "shop"},
			}.Verdict()
			if verdict.Passed != testCase.passed {
				t.Fatalf("passed = %v, want %v (%+v)", verdict.Passed, testCase.passed, verdict.Violations)
			}
			if !verdict.Measured {
				t.Fatalf("verdict = %+v, want a measured window", verdict)
			}
		})
	}
}

// TestVerdictNamesObjectRequesterAndFields pins the judgment output C-15
// requires.
func TestVerdictNamesObjectRequesterAndFields(t *testing.T) {
	installer := "system:serviceaccount:kos-system:kos-installer"
	key := ObjectKey{Kind: "ConfigMap", Namespace: "kube-system", Name: "leak"}
	verdict := Judgement{
		Before: snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{"data.value": "old"})}),
		After:  snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{"data.value": "new"})}),
		Events: []AuditEvent{{
			Verb: "update", User: installer,
			Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "kube-system", Name: "leak"},
		}},
		Subjects:  []string{installer},
		Namespace: "kos-system",
	}.Verdict()
	if len(verdict.Violations) != 1 {
		t.Fatalf("violations = %+v, want one", verdict.Violations)
	}
	violation := verdict.Violations[0]
	if violation.Object.Name != "leak" || violation.Object.Namespace != "kube-system" ||
		violation.Object.Kind != "ConfigMap" || violation.Requester != installer {
		t.Fatalf("violation = %+v, want the object and requester named", violation)
	}
	if len(violation.Fields) != 1 || violation.Fields[0] != "data.value" {
		t.Fatalf("fields = %v, want the changed path", violation.Fields)
	}
}

// TestVerdictIsUnmeasuredWithoutAudit pins ADR-017: a window that could not be
// measured is not a pass.
func TestVerdictIsUnmeasuredWithoutAudit(t *testing.T) {
	for name, judgement := range map[string]Judgement{
		"no audit":      {AuditError: ErrAuditUnavailable},
		"unknown scope": {ScopeError: errors.New("extension declaration unreadable")},
	} {
		t.Run(name, func(t *testing.T) {
			verdict := judgement.Verdict()
			if verdict.Measured || verdict.Passed {
				t.Fatalf("verdict = %+v, want unmeasured and not passed", verdict)
			}
			if verdict.Reason == "" {
				t.Fatal("an unmeasured verdict carries no reason")
			}
		})
	}
}

// TestQuietWindowIsTheContractValue pins the C-15 observation point while the
// acceptance cases shorten it for run time.
func TestQuietWindowIsTheContractValue(t *testing.T) {
	if DefaultQuietWindow != 60*time.Second {
		t.Fatalf("quiet window = %s, want 60s", DefaultQuietWindow)
	}
}

// TestPlanNormalizeRefusesFormsItCannotHonour pins the installation forms of
// C-54: the external-control-plane form needs the managed cluster's address, an
// existing cluster declares no nodes, and a bootstrap install declares at least
// one.
func TestPlanNormalizeRefusesFormsItCannotHonour(t *testing.T) {
	cases := []struct {
		name    string
		plan    Plan
		wantErr string
	}{
		{name: "external form without address", plan: Plan{Mode: ModeExternal, Owner: "owner"}, wantErr: "managed cluster's address"},
		{name: "external form with nodes", plan: Plan{Mode: ModeExternal, Owner: "owner", Nodes: 2, Managed: ManagedEndpoint{Server: "https://managed.test"}}, wantErr: "declares no nodes"},
		{name: "external form without certificate authority", plan: Plan{Mode: ModeExternal, Owner: "owner", Managed: ManagedEndpoint{Server: "https://managed.test"}}, wantErr: "certificate authority"},
		{name: "missing owner", plan: Plan{Mode: ModeExisting}, wantErr: "first Owner"},
		{name: "existing with nodes", plan: Plan{Mode: ModeExisting, Owner: "owner", Nodes: 3}, wantErr: "declares no nodes"},
		{name: "bootstrap without nodes", plan: Plan{Mode: ModeBootstrap, Owner: "owner"}, wantErr: "nodes"},
		{name: "application namespace equals own", plan: Plan{Mode: ModeExisting, Owner: "owner", Namespace: "kos-system", Applications: []string{"kos-system"}}, wantErr: "application namespace"},
		{name: "database with a relative path", plan: Plan{Mode: ModeExisting, Owner: "owner", Database: &DatabaseDelivery{Path: "kos.db", Node: "node-a"}}, wantErr: "absolute path"},
		{name: "database naming no file", plan: Plan{Mode: ModeExisting, Owner: "owner", Database: &DatabaseDelivery{Path: "/", Node: "node-a"}}, wantErr: "names no file"},
		{name: "database delivery without a path", plan: Plan{Mode: ModeExisting, Owner: "owner", Database: &DatabaseDelivery{Node: "node-a"}}, wantErr: "names no file"},
		{name: "database inside the read-only package directory", plan: Plan{Mode: ModeExisting, Owner: "owner", Database: &DatabaseDelivery{Path: PackageDirectory + "/kos.db", Node: "node-a"}}, wantErr: "read-only for packages"},
		{name: "database pinned to a name that is not a node", plan: Plan{Mode: ModeExisting, Owner: "owner", Database: &DatabaseDelivery{Path: "/var/lib/kosd/kos.db", Node: "Node_A"}}, wantErr: "not a node name"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := testCase.plan.Normalize()
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("Normalize() error = %v, want one naming %q", err, testCase.wantErr)
			}
		})
	}
}

// TestRenderKeepsTheSingleReplicaPromise pins C-54 and F13: the control plane
// has one replica and the single-node notice claims no high availability.
func TestRenderKeepsTheSingleReplicaPromise(t *testing.T) {
	plan := Plan{Mode: ModeBootstrap, Owner: "owner", Nodes: 1}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, document := range documents {
		if document.GVR.Resource == "poddisruptionbudgets" {
			t.Fatalf("the render carries a disruption budget, which would promise availability")
		}
	}
	if replicas := deploymentReplicas(t, controlPlaneDeploymentIn(t, documents)); replicas != 1 {
		t.Fatalf("replicas = %d, want one", replicas)
	}
	single := Plan{Mode: ModeBootstrap, Owner: "owner", Nodes: 1}.Commitment()
	if single.Replicas != 1 || single.AutomaticMigration {
		t.Fatalf("commitment = %+v, want one replica and no migration", single)
	}
	if !strings.Contains(single.Notice, "不承诺高可用") || !strings.Contains(single.Notice, "单节点") {
		t.Fatalf("notice = %q, want the single-node degradation stated", single.Notice)
	}
	multi := Plan{Mode: ModeBootstrap, Owner: "owner", Nodes: 3}.Commitment()
	if !strings.Contains(multi.Notice, "3 个节点") || !strings.Contains(multi.Notice, "不承诺高可用") {
		t.Fatalf("notice = %q, want the declared node count and no availability promise", multi.Notice)
	}
	existing := Plan{Mode: ModeExisting, Owner: "owner"}.Commitment()
	if strings.Contains(existing.Notice, "单节点") || !strings.Contains(existing.Notice, "不承诺高可用") {
		t.Fatalf("notice = %q, want no node-count claim for an existing cluster", existing.Notice)
	}
}

// replicaPlanCase is one installation plan whose control-plane replica count
// must stay one. Existing-cluster and external plans cannot declare cluster
// node counts; the install and upgrade cases exercise those topologies with
// actual node fixtures.
type replicaPlanCase struct {
	name     string
	plan     Plan
	external bool
}

func existingReplicaPlan() Plan {
	return Plan{Mode: ModeExisting, Namespace: "kos-system", Owner: "admin", Applications: []string{"shop"}}
}

func bootstrapReplicaPlan(nodes int) Plan {
	return Plan{Mode: ModeBootstrap, Namespace: "kos-system", Owner: "admin", Nodes: nodes, Applications: []string{"shop"}}
}

func externalReplicaPlan() Plan {
	return Plan{
		Mode: ModeExternal, Namespace: "kos-system", Owner: "admin", Applications: []string{"shop"},
		Managed: ManagedEndpoint{
			Server:    "https://managed.example.test:6443",
			Authority: []byte("managed-authority"),
		},
	}
}

// controlPlaneReplicaPlans lists the four plans an operator can express: the
// existing-cluster form, bootstrap at one and at multiple nodes, and the
// external-control-plane form.
func controlPlaneReplicaPlans() []replicaPlanCase {
	return []replicaPlanCase{
		{name: "existing cluster", plan: existingReplicaPlan()},
		{name: "bootstrap, single node", plan: bootstrapReplicaPlan(1)},
		{name: "bootstrap, multi node", plan: bootstrapReplicaPlan(3)},
		{name: "external control plane", plan: externalReplicaPlan(), external: true},
	}
}

// replicaTopologyCase is one ADM-TC-93 precondition with the node counts of
// the clusters that run the installation and the upgrade. Install and upgrade
// cases register real Node objects in the clients they pass in and read the
// node list back from those clients.
type replicaTopologyCase struct {
	name         string
	plan         Plan
	external     bool
	carrierNodes int
	managedNodes int
}

// controlPlaneReplicaTopologies lists the eight topology preconditions:
// existing-cluster and bootstrap forms at one and at multiple nodes, and the
// external form's four carrier-by-managed node-count combinations.
func controlPlaneReplicaTopologies() []replicaTopologyCase {
	return []replicaTopologyCase{
		{name: "existing cluster, single node", plan: existingReplicaPlan(), managedNodes: 1},
		{name: "existing cluster, multi node", plan: existingReplicaPlan(), managedNodes: 3},
		{name: "bootstrap, single node", plan: bootstrapReplicaPlan(1), managedNodes: 1},
		{name: "bootstrap, multi node", plan: bootstrapReplicaPlan(3), managedNodes: 3},
		{name: "external control plane, carrier 1 managed 1", plan: externalReplicaPlan(), external: true, carrierNodes: 1, managedNodes: 1},
		{name: "external control plane, carrier 1 managed 3", plan: externalReplicaPlan(), external: true, carrierNodes: 1, managedNodes: 3},
		{name: "external control plane, carrier 3 managed 1", plan: externalReplicaPlan(), external: true, carrierNodes: 3, managedNodes: 1},
		{name: "external control plane, carrier 3 managed 3", plan: externalReplicaPlan(), external: true, carrierNodes: 3, managedNodes: 3},
	}
}

// controlPlaneDeploymentIn returns the one rendered control-plane Deployment.
func controlPlaneDeploymentIn(t *testing.T, documents []Document) *unstructured.Unstructured {
	t.Helper()
	var found *unstructured.Unstructured
	for _, document := range documents {
		if document.GVR.Resource != "deployments" || document.Object.GetName() != ControlPlaneName {
			continue
		}
		if found != nil {
			t.Fatalf("rendered more than one control-plane Deployment")
		}
		found = document.Object
	}
	if found == nil {
		t.Fatal("rendered no control-plane Deployment")
	}
	return found
}

// deploymentReplicas reads the desired replica count of one Deployment.
func deploymentReplicas(t *testing.T, deployment *unstructured.Unstructured) int64 {
	t.Helper()
	replicas, found, err := unstructured.NestedInt64(deployment.Object, "spec", "replicas")
	if err != nil || !found {
		t.Fatalf("deployment %s replicas: found=%v err=%v", deployment.GetName(), found, err)
	}
	return replicas
}

// TestRender__fixesOneControlPlaneReplicaForEveryInstallPlan pins ADM-C-54's
// fixed replica count and ADM-TC-93's T at the plan and render layers: every
// plan an operator can express reports one replica, the rendered control-plane
// Deployment asks for one, and the external form renders no control-plane
// workload into the managed cluster.
func TestRender__fixesOneControlPlaneReplicaForEveryInstallPlan(t *testing.T) {
	for _, testCase := range controlPlaneReplicaPlans() {
		t.Run(testCase.name, func(t *testing.T) {
			plan, err := testCase.plan.Normalize()
			if err != nil {
				t.Fatalf("normalize: %v", err)
			}
			if got := plan.Commitment().Replicas; got != 1 {
				t.Fatalf("plan commitment replicas = %d, want 1", got)
			}
			if testCase.external {
				managed, err := Render(plan)
				if err != nil {
					t.Fatalf("render managed cluster: %v", err)
				}
				if deployments := documentsOfKind(managed, "Deployment"); len(deployments) != 0 {
					t.Fatalf("managed cluster renders %d control-plane Deployments, want 0", len(deployments))
				}
				carrier, err := RenderControlPlane(plan)
				if err != nil {
					t.Fatalf("render control-plane cluster: %v", err)
				}
				if got := deploymentReplicas(t, controlPlaneDeploymentIn(t, carrier)); got != 1 {
					t.Fatalf("rendered control-plane replicas = %d, want 1", got)
				}
				return
			}
			documents, err := Render(plan)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			if got := deploymentReplicas(t, controlPlaneDeploymentIn(t, documents)); got != 1 {
				t.Fatalf("rendered control-plane replicas = %d, want 1", got)
			}
		})
	}
}

// isReferenceGateRule reports the one cluster-scoped write the control-plane
// role holds: the admission configuration that orders reference introduction
// (KOSD-C-97, KOSD-C-98, KOSD-C-99).
func isReferenceGateRule(groups, resources []string) bool {
	if len(groups) != 1 || groups[0] != "admissionregistration.k8s.io" {
		return false
	}
	return len(resources) == 1 && resources[0] == "validatingwebhookconfigurations"
}

// TestRenderKeepsClusterScopedWritesWithTheInstallPath pins C-04: the rendered
// cluster role grants the kernel objects and read-only cluster facts, while
// namespaced writes are roles in the namespaces the plan declares. The
// reference gate configuration is the one cluster-scoped write the
// control-plane identity holds (KOSD-C-99).
func TestRenderKeepsClusterScopedWritesWithTheInstallPath(t *testing.T) {
	plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"shop"}}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	clusterRoles := documentsOfKind(documents, "ClusterRole")
	if len(clusterRoles) != 4 {
		t.Fatalf("rendered %d cluster roles, want the control plane, the node agent, the read-grant controller and the extension executor", len(clusterRoles))
	}
	for _, document := range clusterRoles {
		if document.Object.GetName() == InstallerServiceAccount {
			rules := nestedSlice(t, document.Object, "rules")
			// The named role write, the object-definition write, the component
			// read, the four grant writes (roles, rolebindings, clusterroles,
			// clusterrolebindings) and the permission check the backend
			// registration needs (ADR-051, KOSD-C-107).
			if len(rules) != 8 {
				t.Fatalf("installer role has %d rules, want the named role write, the object-definition write, the component read, the four grant writes and the permission check", len(rules))
			}
			check := rules[7].(map[string]any)
			if groups := stringsOf(check["apiGroups"]); len(groups) != 1 || groups[0] != "authorization.k8s.io" {
				t.Fatalf("permission-check rule groups = %v", groups)
			}
			if verbs := stringsOf(check["verbs"]); len(verbs) != 1 || verbs[0] != "create" {
				t.Fatalf("permission-check verbs = %v", verbs)
			}
			rule, ok := rules[0].(map[string]any)
			if !ok {
				t.Fatalf("installer role carries no rule object")
			}
			if names := stringsOf(rule["resourceNames"]); len(names) != 1 || names[0] != ControlPlaneName {
				t.Fatalf("installer role writes %v, want the control-plane role only", rule["resourceNames"])
			}
			// The installation writes the object definitions itself, so the
			// cluster-scoped write sits with the install path, not the control
			// plane (ADR-046, KOSD-C-04).
			definitions := rules[1].(map[string]any)
			if groups := stringsOf(definitions["apiGroups"]); len(groups) != 1 || groups[0] != "apiextensions.k8s.io" {
				t.Fatalf("definition rule groups = %v", groups)
			}
			if verbs := stringsOf(definitions["verbs"]); !containsAll(verbs, "get", "list", "watch", "create", "update", "patch") {
				t.Fatalf("definition rule verbs = %v, want the read and the definition writes", verbs)
			}
			// The installation is also the writer of the dedicated extension
			// user-write grants (ADR-048, KOSD-C-103). bind and escalate sit on
			// the role rows only; the binding rows carry the write verbs
			// (ADR-051, KOSD-C-115).
			for _, index := range []int{3, 5} {
				grant := rules[index].(map[string]any)
				if verbs := stringsOf(grant["verbs"]); !containsAll(verbs, "create", "update", "delete", "bind", "escalate") {
					t.Fatalf("grant rule %d verbs = %v, want the grant writes, bind and escalate", index, verbs)
				}
			}
			for _, index := range []int{4, 6} {
				grant := rules[index].(map[string]any)
				if verbs := stringsOf(grant["verbs"]); !containsAll(verbs, "create", "update", "delete") {
					t.Fatalf("binding rule %d verbs = %v, want the grant writes", index, verbs)
				} else if containsAny(verbs, "bind", "escalate") {
					t.Fatalf("binding rule %d verbs = %v, want neither bind nor escalate", index, verbs)
				}
			}
			continue
		}
		for _, raw := range nestedSlice(t, document.Object, "rules") {
			rule := raw.(map[string]any)
			groups := stringsOf(rule["apiGroups"])
			verbs := stringsOf(rule["verbs"])
			if containsString(groups, api.Group) {
				continue
			}
			if document.Object.GetName() == WriteExecutorServiceAccount &&
				containsString(groups, "authentication.k8s.io") {
				// The executor authenticates its caller's token; that is not a
				// cluster-data write (ADR-048).
				continue
			}
			if document.Object.GetName() == ControlPlaneName &&
				isReferenceGateRule(groups, stringsOf(rule["resources"])) {
				// The gate writes its configuration when it becomes ready and
				// removes it before it stops, so that one write cannot sit with
				// the install path (KOSD-C-99).
				continue
			}
			for _, verb := range verbs {
				if verb == "*" || verb == "create" || verb == "update" || verb == "patch" || verb == "delete" {
					t.Fatalf("cluster role %s grants %q on %v; cluster-scoped writes belong to the install path",
						document.Object.GetName(), verb, groups)
				}
			}
		}
	}
	roles := documentsOfKind(documents, "Role")
	if len(roles) != 5 {
		t.Fatalf("rendered %d roles, want the control-plane, declared-namespace, installer, origin and readback roles", len(roles))
	}
	namespaces := make(map[string]bool)
	for _, role := range roles {
		namespaces[role.Object.GetNamespace()] = true
	}
	if !namespaces[DefaultNamespace] || !namespaces["shop"] {
		t.Fatalf("roles live in %v, want the installation and the declared namespace", namespaces)
	}
	bindings := documentsOfKind(documents, "RoleBinding")
	if len(bindings) != 5 {
		t.Fatalf("rendered %d role bindings, want one per granted namespace, the installer, origin and readback bindings", len(bindings))
	}
	for _, binding := range bindings {
		roleKind, _, _ := unstructured.NestedString(binding.Object.Object, "roleRef", "kind")
		roleName, _, _ := unstructured.NestedString(binding.Object.Object, "roleRef", "name")
		if roleName == InstallerServiceAccount {
			subjects := nestedSlice(t, binding.Object, "subjects")
			if len(subjects) != 1 || subjects[0].(map[string]any)["name"] != InstallerServiceAccount {
				t.Fatalf("binding %s/%s binds %v, want the installer identity",
					binding.Object.GetNamespace(), binding.Object.GetName(), subjects)
			}
			continue
		}
		if roleName == OriginRoleName || roleName == AssetReadbackServiceAccount {
			wantSubject := OriginServiceAccount
			if roleName == AssetReadbackServiceAccount {
				wantSubject = AssetReadbackServiceAccount
			}
			if roleKind != "Role" {
				t.Fatalf("binding %s/%s points at %s/%s, want Role/%s",
					binding.Object.GetNamespace(), binding.Object.GetName(), roleKind, roleName, roleName)
			}
			subjects := nestedSlice(t, binding.Object, "subjects")
			if len(subjects) != 1 || subjects[0].(map[string]any)["name"] != wantSubject {
				t.Fatalf("binding %s/%s binds %v, want %s",
					binding.Object.GetNamespace(), binding.Object.GetName(), subjects, wantSubject)
			}
			continue
		}
		if roleKind != "Role" || roleName != ControlPlaneName {
			t.Fatalf("binding %s/%s points at %s/%s, want Role/%s",
				binding.Object.GetNamespace(), binding.Object.GetName(), roleKind, roleName, ControlPlaneName)
		}
		subjects := nestedSlice(t, binding.Object, "subjects")
		if len(subjects) != 1 {
			t.Fatalf("binding %s/%s has %d subjects, want the control-plane identity only",
				binding.Object.GetNamespace(), binding.Object.GetName(), len(subjects))
		}
		subject, ok := subjects[0].(map[string]any)
		if !ok {
			t.Fatalf("binding %s/%s carries no subject object", binding.Object.GetNamespace(), binding.Object.GetName())
		}
		if subject["kind"] != "ServiceAccount" || subject["name"] != ControlPlaneServiceAccount ||
			subject["namespace"] != DefaultNamespace {
			t.Fatalf("binding %s/%s binds %v, want ServiceAccount %s/%s",
				binding.Object.GetNamespace(), binding.Object.GetName(), subject, DefaultNamespace, ControlPlaneServiceAccount)
		}
	}
}

// TestRenderGrantsControlPlaneTheReferenceGateConfiguration pins KOSD-C-97,
// KOSD-C-98 and KOSD-C-99 in the rendered control-plane cluster role: the gate
// creates its single validating webhook configuration once it is ready and
// removes it before it stops, so the control-plane identity needs the whole
// write set on exactly that resource.
func TestRenderGrantsControlPlaneTheReferenceGateConfiguration(t *testing.T) {
	plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"shop"}}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	role := documentByName(t, documents, "ClusterRole", ControlPlaneName)
	want := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	matched := 0
	for _, raw := range nestedSlice(t, role, "rules") {
		rule := raw.(map[string]any)
		if !containsString(stringsOf(rule["apiGroups"]), "admissionregistration.k8s.io") {
			continue
		}
		matched++
		resources := stringsOf(rule["resources"])
		if len(resources) != 1 || resources[0] != "validatingwebhookconfigurations" {
			t.Fatalf("reference gate rule reaches %v, want validatingwebhookconfigurations only", resources)
		}
		verbs := stringsOf(rule["verbs"])
		if len(verbs) != len(want) {
			t.Fatalf("reference gate rule grants %v, want %v", verbs, want)
		}
		for _, verb := range want {
			if !containsString(verbs, verb) {
				t.Fatalf("reference gate rule grants %v, want %v", verbs, want)
			}
		}
	}
	if matched != 1 {
		t.Fatalf("control-plane cluster role carries %d admission registration rules, want exactly the reference gate", matched)
	}
}

// TestRenderGrantsControlPlaneClusterWideRouteReads pins KOSD-C-43, KOSD-C-44
// and KOSD-C-64 in the rendered cluster role: the endpoint reconciler rebuilds
// its ledger and releases stale routes by listing every namespace's services
// and ingresses, and the overview reads events cluster-wide. A namespaced Role
// cannot grant those reads, so the control-plane cluster role must carry them.
func TestRenderGrantsControlPlaneClusterWideRouteReads(t *testing.T) {
	plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"shop"}}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	role := documentByName(t, documents, "ClusterRole", ControlPlaneName)
	type resourceKey struct{ group, resource string }
	reads := make(map[resourceKey]map[string]bool)
	for _, raw := range nestedSlice(t, role, "rules") {
		rule := raw.(map[string]any)
		for _, group := range stringsOf(rule["apiGroups"]) {
			for _, resource := range stringsOf(rule["resources"]) {
				key := resourceKey{group: group, resource: resource}
				if reads[key] == nil {
					reads[key] = make(map[string]bool)
				}
				for _, verb := range stringsOf(rule["verbs"]) {
					reads[key][verb] = true
				}
			}
		}
	}
	for _, key := range []resourceKey{
		{group: "", resource: "events"},
		{group: "", resource: "services"},
		{group: "networking.k8s.io", resource: "ingresses"},
	} {
		verbs, found := reads[key]
		if !found {
			t.Fatalf("control-plane cluster role does not reach %q in group %q; the startup rebuild and the event read list it across namespaces",
				key.resource, key.group)
		}
		for _, verb := range []string{"get", "list", "watch"} {
			if !verbs[verb] {
				t.Fatalf("control-plane cluster role grants %v on %q in group %q, want get, list and watch",
					verbs, key.resource, key.group)
			}
		}
	}
}

// TestRenderDeliversTheThreeArtifacts pins C-54: an installation delivers the
// control plane, the per-node agent and the management CLI. The render carries
// the first two; the CLI is the binary this repository builds.
func TestRenderDeliversTheThreeArtifacts(t *testing.T) {
	for _, mode := range []Mode{ModeExisting, ModeBootstrap, ModeExternal} {
		plan := Plan{Mode: mode, Owner: "owner"}
		if mode == ModeBootstrap {
			plan.Nodes = 1
		}
		if mode == ModeExternal {
			plan.Managed = ManagedEndpoint{Server: "https://managed.test:6443", Authority: []byte("authority")}
		}
		documents, err := Render(plan)
		if err != nil {
			t.Fatalf("render %s: %v", mode, err)
		}
		if len(documentsOfKind(documents, "DaemonSet")) != 1 {
			t.Fatalf("%s render carries %d node agents, want one", mode, len(documentsOfKind(documents, "DaemonSet")))
		}
		agent := documentByKind(t, documents, "DaemonSet")
		if agent.GetName() != NodeAgentName || agent.GetNamespace() != DefaultNamespace {
			t.Fatalf("node agent = %s/%s, want %s/%s", agent.GetNamespace(), agent.GetName(), DefaultNamespace, NodeAgentName)
		}
		pod := nestedMap(t, agent, "spec", "template", "spec")
		if pod["serviceAccountName"] != NodeAgentServiceAccount {
			t.Fatalf("node agent runs as %v, want %s", pod["serviceAccountName"], NodeAgentServiceAccount)
		}
		// The agent names its device fact after the host, so the pod has to
		// see the host name; it reads the host device tree read-only.
		if host, _ := pod["hostNetwork"].(bool); !host {
			t.Fatal("the node agent does not share the host network, so it cannot name its own node")
		}
		containers := nestedSlice(t, agent, "spec", "template", "spec", "containers")
		container := containers[0].(map[string]any)
		if container["image"] != DefaultNodeAgentImage {
			t.Fatalf("node agent image = %v, want %s", container["image"], DefaultNodeAgentImage)
		}
		mounts, _ := container["volumeMounts"].([]any)
		if len(mounts) != 1 || mounts[0].(map[string]any)["mountPath"] != "/host/sys" {
			t.Fatalf("node agent mounts %v, want the host device tree at /host/sys", mounts)
		}
		volumes := nestedSlice(t, agent, "spec", "template", "spec", "volumes")
		if len(volumes) != 1 {
			t.Fatalf("node agent has %d volumes, want the host device tree", len(volumes))
		}
		hostPath, _ := volumes[0].(map[string]any)["hostPath"].(map[string]any)
		if hostPath["path"] != "/sys" {
			t.Fatalf("node agent mounts host path %v, want /sys", hostPath["path"])
		}
		// The agent writes its device fact and nothing else.
		role := documentByName(t, documents, "ClusterRole", NodeAgentName)
		for _, raw := range nestedSlice(t, role, "rules") {
			rule := raw.(map[string]any)
			if !containsString(stringsOf(rule["apiGroups"]), api.Group) {
				t.Fatalf("%s node agent role reaches outside the kernel group: %v", mode, rule)
			}
			if strings.Join(stringsOf(rule["resources"]), ",") != "nodedevices" {
				t.Fatalf("%s node agent role writes %v, want the device facts only", mode, rule["resources"])
			}
		}
		if mode != ModeExternal {
			if len(documentsOfKind(documents, "Deployment")) != 3 {
				t.Fatalf("%s render carries %d deployments, want the control plane, the read-grant controller and the extension executor", mode, len(documentsOfKind(documents, "Deployment")))
			}
			documentByName(t, documents, "Deployment", InstallerServiceAccount)
			documentByName(t, documents, "Deployment", WriteExecutorName)
		}
	}
}

// documentByName returns the one document of a kind and name.
func documentByName(t *testing.T, documents []Document, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, document := range documents {
		if document.Object.GetKind() == kind && document.Object.GetName() == name {
			return document.Object
		}
	}
	t.Fatalf("rendered no %s named %s", kind, name)
	return nil
}

// documentByKind returns the one document of a kind.
func documentByKind(t *testing.T, documents []Document, kind string) *unstructured.Unstructured {
	t.Helper()
	found := documentsOfKind(documents, kind)
	if len(found) != 1 {
		t.Fatalf("rendered %d %s documents, want one", len(found), kind)
	}
	return found[0].Object
}

// documentsOfKind returns every document of a kind.
func documentsOfKind(documents []Document, kind string) []Document {
	found := make([]Document, 0)
	for _, document := range documents {
		if document.Object.GetKind() == kind {
			found = append(found, document)
		}
	}
	return found
}

// nestedSlice reads one slice field.
func nestedSlice(t *testing.T, object *unstructured.Unstructured, path ...string) []any {
	t.Helper()
	value, found, err := unstructured.NestedSlice(object.Object, path...)
	if err != nil || !found {
		t.Fatalf("read %v: found=%v err=%v", path, found, err)
	}
	return value
}

// nestedMap reads one map field.
func nestedMap(t *testing.T, object *unstructured.Unstructured, path ...string) map[string]any {
	t.Helper()
	value, found, err := unstructured.NestedMap(object.Object, path...)
	if err != nil || !found {
		t.Fatalf("read %v: found=%v err=%v", path, found, err)
	}
	return value
}

// stringsOf converts one unstructured string slice.
func stringsOf(value any) []string {
	raw, _ := value.([]any)
	converted := make([]string, 0, len(raw))
	for _, entry := range raw {
		if text, ok := entry.(string); ok {
			converted = append(converted, text)
		}
	}
	return converted
}

// containsString reports one element in a string slice.
func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// containsAll reports whether values carries every want.
func containsAny(values []string, want ...string) bool {
	for _, entry := range want {
		if containsString(values, entry) {
			return true
		}
	}
	return false
}

func containsAll(values []string, want ...string) bool {
	for _, entry := range want {
		if !containsString(values, entry) {
			return false
		}
	}
	return true
}

// TestInjectionListStopsTwiceAtTheSameStep pins C-58: the same list fails at
// the same step, and a list naming no step or the same step twice is refused.
func TestInjectionListStopsTwiceAtTheSameStep(t *testing.T) {
	injections, err := ParseInjections("control-plane=1,definitions=2")
	if err != nil {
		t.Fatalf("parse injections: %v", err)
	}
	stop := func() string {
		injector, err := NewInjector(injections)
		if err != nil {
			t.Fatalf("build injector: %v", err)
		}
		for _, step := range Steps() {
			if err := injector.At(step); err != nil {
				var injected *InjectedFailure
				if !errors.As(err, &injected) {
					t.Fatalf("step %s failed with %v, want an injected failure", step, err)
				}
				return injected.Point
			}
		}
		return ""
	}
	first, second := stop(), stop()
	if first != StepControlPlane || second != first {
		t.Fatalf("stops = %q and %q, want %q twice", first, second, StepControlPlane)
	}
	for _, text := range []string{"nowhere=1", "control-plane=0", "control-plane=1,control-plane=2"} {
		if _, err := ParseInjections(text); err == nil {
			t.Fatalf("injections %q were accepted", text)
		}
	}
}

// TestClaimInstructionFollowsTheWindow pins the result contract of the external
// form: a run that never opened the claim window prints no claim instruction, so
// a failed installation cannot hand out an address that answers bootstrap_closed
// (C-68).
func TestClaimInstructionFollowsTheWindow(t *testing.T) {
	installer := &Installer{plan: Plan{Mode: ModeExternal, Owner: "owner"}}
	if claim := installer.partial(Result{}).OwnerClaim; claim != (OwnerClaim{}) {
		t.Fatalf("claim of a run without a window = %+v, want none", claim)
	}
	installer.claimOpened = true
	claim := installer.partial(Result{}).OwnerClaim
	if claim.URL == "" || claim.Instruction == "" {
		t.Fatalf("claim of a run that opened the window = %+v, want an address and an instruction", claim)
	}
}

// TestDefinitionsAdmitOnlyObjectClasses pins F-2: the install path writes the
// release's object definitions and nothing else, so a manifest that carries a
// webhook never reaches the cluster through it.
func TestDefinitionsAdmitOnlyObjectClasses(t *testing.T) {
	directory := t.TempDir()
	manifest := `apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: must-not-be-installed
webhooks:
  - name: example.test
    clientConfig:
      url: https://example.test/mutate
    sideEffects: None
    admissionReviewVersions: ["v1"]
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.example.test
spec:
  group: example.test
  scope: Namespaced
  names:
    plural: widgets
    singular: widget
    kind: Widget
    listKind: WidgetList
  versions:
    - name: v1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
`
	if err := os.WriteFile(filepath.Join(directory, "definitions.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("write the definition manifests: %v", err)
	}
	definitions, err := CRDDirectory{FS: os.DirFS(directory)}.Definitions(context.Background())
	if err != nil {
		t.Fatalf("read the definitions: %v", err)
	}
	if len(definitions) != 1 || definitions[0].GetKind() != "CustomResourceDefinition" {
		t.Fatalf("definitions = %v, want the object class only", definitions)
	}
}

// TestRenderGrantsControlPlaneExtensionReads pins KOSD-C-79 at the install
// boundary: the control-plane role reads exactly the API groups the installed
// classes declare, and the installation remains the only writer of the grant
// (KOSD-C-04).
func TestRenderGrantsControlPlaneExtensionReads(t *testing.T) {
	plan := Plan{
		Mode:            ModeExisting,
		Owner:           "owner",
		ExtensionGroups: []string{"widgets.example.test", "notification.kos.tsic.top"},
	}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	role := documentByName(t, documents, "ClusterRole", ControlPlaneName)
	want := []string{"notification.kos.tsic.top", "widgets.example.test"}
	found := false
	for _, raw := range nestedSlice(t, role, "rules") {
		rule := raw.(map[string]any)
		groups := stringsOf(rule["apiGroups"])
		if len(groups) != len(want) {
			continue
		}
		matches := true
		for index := range want {
			if groups[index] != want[index] {
				matches = false
				break
			}
		}
		if !matches {
			continue
		}
		resources := stringsOf(rule["resources"])
		verbs := stringsOf(rule["verbs"])
		if len(resources) != 1 || resources[0] != "*" ||
			len(verbs) != 3 || !containsString(verbs, "get") || !containsString(verbs, "list") || !containsString(verbs, "watch") {
			t.Fatalf("extension read rule = groups %v resources %v verbs %v, want get/list/watch on every resource",
				groups, resources, verbs)
		}
		found = true
	}
	if !found {
		t.Fatalf("control-plane role carries no rule for %v", want)
	}
}

// TestRenderReadGrantControllerCarriesThePackageChannel pins the delivery the
// definition writer needs: the installation's controller reads the same package
// directory as the control plane, so the definitions it writes come from the
// installed components' verified packages (ADR-046, KOSD-C-17).
func TestRenderReadGrantControllerCarriesThePackageChannel(t *testing.T) {
	documents, err := Render(Plan{Mode: ModeExisting, Owner: "owner"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	deployment := documentByName(t, documents, "Deployment", InstallerServiceAccount)
	containers := nestedSlice(t, deployment, "spec", "template", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("controller workload carries %d containers, want one", len(containers))
	}
	container := containers[0].(map[string]any)
	command := stringsOf(container["command"])
	if len(command) != 2 || command[1] != "authorize-reads" {
		t.Fatalf("command = %v, want the authorize mode", command)
	}
	if !hasArgument(container, "--packages", PackageDirectory) {
		t.Fatalf("args = %v, want --packages %s", container["args"], PackageDirectory)
	}
	mounts, _ := container["volumeMounts"].([]any)
	if !hasPackageMount(mounts) {
		t.Fatalf("volumeMounts = %v, want the package directory read-only", mounts)
	}
	volumes := nestedSlice(t, deployment, "spec", "template", "spec", "volumes")
	if !hasPackageVolume(volumes) {
		t.Fatalf("volumes = %v, want the host package directory", volumes)
	}
	strategy, _, _ := unstructured.NestedString(deployment.Object, "spec", "strategy", "type")
	if strategy != "Recreate" {
		t.Fatalf("strategy = %q, want Recreate so a replacement stops the old workload first", strategy)
	}
}

// TestPlanNormalizeExtensionGroups rejects a group that is not a DNS
// subdomain and deduplicates the rest, leaving the kernel group out.
func TestPlanNormalizeExtensionGroups(t *testing.T) {
	plan := Plan{
		Mode:            ModeExisting,
		Owner:           "owner",
		ExtensionGroups: []string{"b.example.test", "a.example.test", "b.example.test", api.Group, ""},
	}
	normalized, err := plan.Normalize()
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	want := []string{"a.example.test", "b.example.test"}
	if len(normalized.ExtensionGroups) != len(want) {
		t.Fatalf("groups = %v, want %v", normalized.ExtensionGroups, want)
	}
	for index := range want {
		if normalized.ExtensionGroups[index] != want[index] {
			t.Fatalf("groups = %v, want %v", normalized.ExtensionGroups, want)
		}
	}
	if _, err := (Plan{Mode: ModeExisting, Owner: "owner", ExtensionGroups: []string{"bad group"}}).Normalize(); err == nil {
		t.Fatal("normalized an invalid extension group")
	}
}
