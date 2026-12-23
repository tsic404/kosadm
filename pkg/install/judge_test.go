package install

import (
	"errors"
	"strings"
	"testing"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/markers"
)

// violationFor judges one write as one subject and returns the verdict.
func violationFor(t *testing.T, subject string, judgement Judgement, event AuditEvent) Verdict {
	t.Helper()
	judgement.Subjects = []string{subject}
	judgement.Events = []AuditEvent{event}
	return judgement.Verdict()
}

// TestJudgement__failsARenderedPermissionOutsideTheGrantedNamespace pins the
// grant boundary: the rendered namespaced permission pair is covered only in
// the namespaces the installation grants, so the same names in another
// namespace are an unattributed KOS write (C-15).
func TestJudgement__failsARenderedPermissionOutsideTheGrantedNamespace(t *testing.T) {
	const installer = "system:serviceaccount:kos-system:kos-installer"
	judgement := Judgement{
		Before:          snapshotOf(nil),
		After:           snapshotOf(nil),
		Namespace:       "kos-system",
		GrantNamespaces: []string{"shop"},
	}
	event := AuditEvent{
		Verb:   "create",
		User:   installer,
		Object: v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "kube-system", Name: ControlPlaneName},
	}
	verdict := violationFor(t, installer, judgement, event)
	if verdict.Passed {
		t.Fatal("a rendered-name Role in kube-system passed the window")
	}
	if len(verdict.Violations) != 1 {
		t.Fatalf("violations = %+v, want one", verdict.Violations)
	}
	violation := verdict.Violations[0]
	if violation.Object.Namespace != "kube-system" || violation.Object.Name != ControlPlaneName {
		t.Fatalf("violation names %s, want kube-system/%s", violation.Object, ControlPlaneName)
	}
	if violation.Requester != installer {
		t.Fatalf("violation requester = %q, want %q", violation.Requester, installer)
	}

	// The same object inside a granted namespace is the installation's own
	// write, which the window admits.
	event.Object.Namespace = "shop"
	if verdict := violationFor(t, installer, judgement, event); !verdict.Passed {
		t.Fatalf("a rendered-name Role in a granted namespace failed: %+v", verdict.Violations)
	}
}

// TestJudgement__failsAnUnattributedWriteByTheRequestingIdentity pins the
// kubeconfig-driven case: the caller itself is a KOS subject, and an object it
// writes without the installation's attribution is a violation naming it
// (C-15, ADR-017).
func TestJudgement__failsAnUnattributedWriteByTheRequestingIdentity(t *testing.T) {
	const caller = "kubeconfig-user"
	object := ObjectKey{Kind: "ConfigMap", Namespace: "default", Name: "operator-notes"}
	judgement := Judgement{
		Before:    snapshotOf(nil),
		After:     snapshotOf(map[ObjectKey]ObjectState{object: objectState(nil, map[string]string{"data.note": "hello"})}),
		Namespace: "kos-system",
	}
	event := AuditEvent{Verb: "create", User: caller, Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "default", Name: "operator-notes"}}
	verdict := violationFor(t, caller, judgement, event)
	if verdict.Passed {
		t.Fatal("an unattributed write by the installation identity passed")
	}
	if len(verdict.Violations) != 1 || verdict.Violations[0].Requester != caller {
		t.Fatalf("violations = %+v, want one by %q", verdict.Violations, caller)
	}

	// The installation's own namespace is whitelisted for its KOS writers.
	event.Object.Namespace = "kos-system"
	event.Object.Name = "install-record"
	if verdict := violationFor(t, caller, judgement, event); !verdict.Passed {
		t.Fatalf("a write in the installation namespace failed: %+v", verdict.Violations)
	}
}

// TestJudgement__failsARenderedBindingThatNamesAnotherSubject pins the rendered
// cluster permission pair: a binding that carries the rendered name must bind
// exactly the service account the installer rendered for it.
func TestJudgement__failsARenderedBindingThatNamesAnotherSubject(t *testing.T) {
	const installer = "system:serviceaccount:kos-system:kos-installer"
	key := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: ControlPlaneName}
	rendered := func(subject string) map[string]string {
		return map[string]string{
			"roleRef.apiGroup":      "rbac.authorization.k8s.io",
			"roleRef.kind":          "ClusterRole",
			"roleRef.name":          ControlPlaneName,
			"subjects":              "array[1]",
			"subjects[0].kind":      "ServiceAccount",
			"subjects[0].name":      subject,
			"subjects[0].namespace": "kos-system",
		}
	}
	judgement := Judgement{
		Before:    snapshotOf(nil),
		After:     snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, rendered("cluster-admin"))}),
		Namespace: "kos-system",
	}
	event := AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: ControlPlaneName}}
	verdict := violationFor(t, installer, judgement, event)
	if verdict.Passed {
		t.Fatal("a rendered-name binding to another subject passed the window")
	}
	if len(verdict.Violations) != 1 || verdict.Violations[0].Object.Name != ControlPlaneName {
		t.Fatalf("violations = %+v, want the rendered binding named", verdict.Violations)
	}

	judgement.After = snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, rendered(ControlPlaneServiceAccount))})
	if verdict := violationFor(t, installer, judgement, event); !verdict.Passed {
		t.Fatalf("the rendered binding to %s failed: %+v", ControlPlaneServiceAccount, verdict.Violations)
	}
}

// TestJudgement__installerWritesToUnlabelledObjectsFailForCreateUpdateAndDelete
// pins the three write verbs C-15 judges: each one on an unlabelled object
// outside the whitelist fails and names its verb, object and requester.
func TestJudgement__installerWritesToUnlabelledObjectsFailForCreateUpdateAndDelete(t *testing.T) {
	const installer = "system:serviceaccount:kos-system:kos-installer"
	judgement := Judgement{
		Before: snapshotOf(map[ObjectKey]ObjectState{
			{Kind: "ConfigMap", Namespace: "kube-system", Name: "records"}: objectState(nil, map[string]string{"data.origin": "before"}),
		}),
		After: snapshotOf(map[ObjectKey]ObjectState{
			{Kind: "ConfigMap", Namespace: "kube-system", Name: "records"}: objectState(nil, map[string]string{"data.origin": "after"}),
		}),
		Namespace: "kos-system",
	}
	judgement.Events = nil
	for _, verb := range []string{"create", "update", "delete"} {
		judgement.Events = append(judgement.Events, AuditEvent{
			Verb:   verb,
			User:   installer,
			Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "kube-system", Name: "records"},
		})
	}
	judgement.Subjects = []string{installer}
	verdict := judgement.Verdict()
	if verdict.Passed {
		t.Fatal("installer writes to an unlabelled object passed")
	}
	if len(verdict.Violations) != 3 {
		t.Fatalf("violations = %+v, want create, update and delete", verdict.Violations)
	}
	seen := map[string]bool{}
	for _, violation := range verdict.Violations {
		seen[violation.Verb] = true
		if violation.Requester != installer {
			t.Fatalf("violation %+v does not name the requester", violation)
		}
		if len(violation.Fields) == 0 {
			t.Fatalf("violation %+v names no changed field", violation)
		}
	}
	for _, verb := range []string{"create", "update", "delete"} {
		if !seen[verb] {
			t.Fatalf("violations %+v do not name the %s verb", verdict.Violations, verb)
		}
	}
}

// TestJudgement__failsAnInstallerWriteToAnUnlabelledObject pins the basic
// violation shape: an installer write outside the whitelist is reported with
// the object, the verb and the requester.
func TestJudgement__failsAnInstallerWriteToAnUnlabelledObject(t *testing.T) {
	const installer = "system:serviceaccount:kos-system:kos-installer"
	judgement := Judgement{
		Before: snapshotOf(nil),
		After: snapshotOf(map[ObjectKey]ObjectState{
			{Kind: "ConfigMap", Namespace: "kube-system", Name: "audit-config"}: objectState(nil, map[string]string{"data.policy": "write"}),
		}),
		Namespace: "kos-system",
	}
	event := AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "kube-system", Name: "audit-config"}}
	verdict := violationFor(t, installer, judgement, event)
	if verdict.Passed || len(verdict.Violations) != 1 {
		t.Fatalf("verdict = %+v, want one violation", verdict)
	}
	violation := verdict.Violations[0]
	if violation.Object.Kind != "ConfigMap" || violation.Object.Namespace != "kube-system" || violation.Object.Name != "audit-config" {
		t.Fatalf("violation object = %+v, want the unlabelled ConfigMap", violation.Object)
	}
	if violation.Verb != "create" || violation.Requester != installer {
		t.Fatalf("violation = %+v, want create by %q", violation, installer)
	}
	if !containsString(violation.Fields, "data.policy") {
		t.Fatalf("violation fields = %v, want data.policy", violation.Fields)
	}
}

// grantFields renders the flattened rules of one dedicated write grant.
func grantFields(groups, resources, verbs string) map[string]string {
	return map[string]string{
		"rules":                 "array[1]",
		"rules[0].apiGroups":    "array[1]",
		"rules[0].apiGroups[0]": groups,
		"rules[0].resources":    "array[1]",
		"rules[0].resources[0]": resources,
		"rules[0].verbs":        verbs,
		"rules[0].verbs[0]":     "create",
		"rules[0].verbs[1]":     "update",
		"rules[0].verbs[2]":     "delete",
		"rules[0].verbs[3]":     "patch",
		"rules[0].verbs[4]":     "create",
		"rules[0].verbs[5]":     "update",
		"rules[0].verbs[6]":     "delete",
		"rules[0].verbs[7]":     "patch",
		"rules[0].verbs[8]":     "create",
		"rules[0].verbs[9]":     "update",
		"rules[0].verbs[10]":    "delete",
		"rules[0].verbs[11]":    "patch",
	}
}

// TestJudgement__admitsDedicatedWriteGrantsOnlyInTheRenderedShape pins ADR-048:
// a grant named with the prefix is admitted only when the controller attributed
// it, it carries the granted scope, a role names one extension group with the
// one-object write verbs, and a binding points at that role and the executor.
func TestJudgement__admitsDedicatedWriteGrantsOnlyInTheRenderedShape(t *testing.T) {
	const installer = "system:serviceaccount:kos-system:kos-installer"
	const group = "widgets.example.test"
	name := extension.WriteGrantPrefix + "widgets"
	granted := func(scope string) map[string]string {
		return map[string]string{
			markers.ManagedBy:              "kosd",
			extension.WriteGrantLabel:      "true",
			extension.WriteGrantScopeLabel: scope,
		}
	}
	roleFields := grantFields(group, "widgets", "array[4]")
	bindingFields := func(roleKind, subject string) map[string]string {
		return map[string]string{
			"roleRef.apiGroup":      "rbac.authorization.k8s.io",
			"roleRef.kind":          roleKind,
			"roleRef.name":          name,
			"subjects":              "array[1]",
			"subjects[0].kind":      "ServiceAccount",
			"subjects[0].name":      subject,
			"subjects[0].namespace": "kos-system",
		}
	}
	merge := func(parts ...map[string]string) map[string]string {
		merged := map[string]string{}
		for _, part := range parts {
			for key, value := range part {
				merged[key] = value
			}
		}
		return merged
	}

	clusterRole := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name}
	clusterBinding := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: name}
	role := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "shop", Name: name}
	roleBinding := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "RoleBinding", Namespace: "shop", Name: name}

	cases := []struct {
		name    string
		object  v1beta1.ObjectRef
		states  map[ObjectKey]ObjectState
		granted bool
	}{
		{
			name:    "cluster role in the rendered shape",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name},
			states:  map[ObjectKey]ObjectState{clusterRole: objectState(granted(extension.WriteGrantCluster), roleFields)},
			granted: true,
		},
		{
			name:    "cluster role without the attribution label",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name},
			states:  map[ObjectKey]ObjectState{clusterRole: objectState(nil, roleFields)},
			granted: false,
		},
		{
			name:    "cluster role with a wildcard verb",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name},
			states:  map[ObjectKey]ObjectState{clusterRole: objectState(granted(extension.WriteGrantCluster), merge(roleFields, map[string]string{"rules[0].verbs[0]": "*"}))},
			granted: false,
		},
		{
			name:    "cluster role naming the kernel group",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name},
			states:  map[ObjectKey]ObjectState{clusterRole: objectState(granted(extension.WriteGrantCluster), merge(roleFields, map[string]string{"rules[0].apiGroups[0]": api.Group}))},
			granted: false,
		},
		{
			name:    "cluster role with the namespaced scope label",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name},
			states:  map[ObjectKey]ObjectState{clusterRole: objectState(granted(extension.WriteGrantNamespaced), roleFields)},
			granted: false,
		},
		{
			name:    "cluster binding to the executor",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: name},
			states:  map[ObjectKey]ObjectState{clusterBinding: objectState(granted(extension.WriteGrantCluster), bindingFields("ClusterRole", WriteExecutorServiceAccount))},
			granted: true,
		},
		{
			name:    "cluster binding to another subject",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: name},
			states:  map[ObjectKey]ObjectState{clusterBinding: objectState(granted(extension.WriteGrantCluster), bindingFields("ClusterRole", "cluster-admin"))},
			granted: false,
		},
		{
			name:    "cluster binding to a role that is not the grant",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: name},
			states:  map[ObjectKey]ObjectState{clusterBinding: objectState(granted(extension.WriteGrantCluster), merge(bindingFields("ClusterRole", WriteExecutorServiceAccount), map[string]string{"roleRef.name": "cluster-admin"}))},
			granted: false,
		},
		{
			name:    "namespaced role in a granted namespace",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "shop", Name: name},
			states:  map[ObjectKey]ObjectState{role: objectState(granted(extension.WriteGrantNamespaced), roleFields)},
			granted: true,
		},
		{
			name:    "namespaced role in an ungranted namespace",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "kube-system", Name: name},
			states:  map[ObjectKey]ObjectState{role: objectState(granted(extension.WriteGrantNamespaced), roleFields)},
			granted: false,
		},
		{
			name:    "namespaced binding to the executor",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "RoleBinding", Namespace: "shop", Name: name},
			states:  map[ObjectKey]ObjectState{roleBinding: objectState(granted(extension.WriteGrantNamespaced), bindingFields("Role", WriteExecutorServiceAccount))},
			granted: true,
		},
		{
			name:    "grant absent from both snapshots",
			object:  v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "shop", Name: name},
			states:  map[ObjectKey]ObjectState{},
			granted: false,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			judgement := Judgement{
				Before:          snapshotOf(nil),
				After:           snapshotOf(testCase.states),
				Namespace:       "kos-system",
				GrantNamespaces: []string{"shop"},
			}
			event := AuditEvent{Verb: "create", User: installer, Object: testCase.object}
			verdict := violationFor(t, installer, judgement, event)
			if verdict.Passed != testCase.granted {
				t.Fatalf("passed = %t, want %t (violations: %+v)", verdict.Passed, testCase.granted, verdict.Violations)
			}
		})
	}
}

// TestJudgement__admitsTheRenderedClusterPermissionsOnlyForTheRenderedServiceAccount
// pins the four rendered cluster-scoped permission pairs: each binding must
// point at its role and bind the service account the renderer rendered for it,
// and a pair missing from both snapshots was created and removed by this run.
func TestJudgement__admitsTheRenderedClusterPermissionsOnlyForTheRenderedServiceAccount(t *testing.T) {
	const installer = "system:serviceaccount:kos-system:kos-installer"
	rendered := map[string]string{
		ControlPlaneName:            ControlPlaneServiceAccount,
		NodeAgentName:               NodeAgentServiceAccount,
		InstallerServiceAccount:     InstallerServiceAccount,
		WriteExecutorServiceAccount: WriteExecutorServiceAccount,
	}
	bindingFields := func(role, subject string) map[string]string {
		return map[string]string{
			"roleRef.apiGroup":      "rbac.authorization.k8s.io",
			"roleRef.kind":          "ClusterRole",
			"roleRef.name":          role,
			"subjects":              "array[1]",
			"subjects[0].kind":      "ServiceAccount",
			"subjects[0].name":      subject,
			"subjects[0].namespace": "kos-system",
		}
	}
	for role, subject := range rendered {
		t.Run("role "+role, func(t *testing.T) {
			key := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role}
			judgement := Judgement{
				Before:    snapshotOf(nil),
				After:     snapshotOf(map[ObjectKey]ObjectState{key: objectState(map[string]string{markers.ManagedBy: "kosd"}, nil)}),
				Namespace: "kos-system",
			}
			event := AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role}}
			if verdict := violationFor(t, installer, judgement, event); !verdict.Passed {
				t.Fatalf("the rendered ClusterRole %s failed: %+v", role, verdict.Violations)
			}

			judgement.After = snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, nil)})
			if verdict := violationFor(t, installer, judgement, event); verdict.Passed {
				t.Fatalf("an unattributed ClusterRole %s passed", role)
			}
		})
		t.Run("binding "+role, func(t *testing.T) {
			key := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: role}
			judgement := Judgement{
				Before:    snapshotOf(nil),
				After:     snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, bindingFields(role, subject))}),
				Namespace: "kos-system",
			}
			event := AuditEvent{Verb: "create", User: installer, Object: v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: role}}
			if verdict := violationFor(t, installer, judgement, event); !verdict.Passed {
				t.Fatalf("the rendered binding %s failed: %+v", role, verdict.Violations)
			}

			judgement.After = snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, bindingFields(role, "cluster-admin"))})
			if verdict := violationFor(t, installer, judgement, event); verdict.Passed {
				t.Fatalf("binding %s to another subject passed", role)
			}
		})
	}

	// A rendered pair that appears in neither snapshot was created and removed
	// by this run, so nothing is left to judge beyond the name.
	judgement := Judgement{Before: snapshotOf(nil), After: snapshotOf(nil), Namespace: "kos-system"}
	event := AuditEvent{Verb: "delete", User: installer, Object: v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: NodeAgentName}}
	if verdict := violationFor(t, installer, judgement, event); !verdict.Passed {
		t.Fatalf("a created-and-removed rendered binding failed: %+v", verdict.Violations)
	}
}

// TestJudgement__judgesNamespacedPermissionsByTheirGrantedNamespacesAndBindingTarget
// pins the rendered namespaced pair: the Role is the installation's own write in
// a granted namespace, the binding is judged by what it points at, and a write
// without a stored binding is admitted only for the verbs the installer issues.
func TestJudgement__judgesNamespacedPermissionsByTheirGrantedNamespacesAndBindingTarget(t *testing.T) {
	const installer = "system:serviceaccount:kos-system:kos-installer"
	judgement := Judgement{
		Before:          snapshotOf(nil),
		After:           snapshotOf(nil),
		Namespace:       "kos-system",
		GrantNamespaces: []string{"shop"},
	}
	event := func(kind, verb string) AuditEvent {
		return AuditEvent{Verb: verb, User: installer, Object: v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: kind, Namespace: "shop", Name: ControlPlaneName}}
	}
	if verdict := violationFor(t, installer, judgement, event("Role", "create")); !verdict.Passed {
		t.Fatalf("the rendered Role failed: %+v", verdict.Violations)
	}
	for _, verb := range []string{"create", "delete"} {
		if verdict := violationFor(t, installer, judgement, event("RoleBinding", verb)); !verdict.Passed {
			t.Fatalf("the rendered binding %s failed: %+v", verb, verdict.Violations)
		}
	}
	if verdict := violationFor(t, installer, judgement, event("RoleBinding", "update")); verdict.Passed {
		t.Fatal("an update of a binding that is in no snapshot passed")
	}

	key := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "RoleBinding", Namespace: "shop", Name: ControlPlaneName}
	judgement.After = snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{
		"roleRef.apiGroup": "rbac.authorization.k8s.io",
		"roleRef.kind":     "ClusterRole",
		"roleRef.name":     "cluster-admin",
	})})
	if verdict := violationFor(t, installer, judgement, event("RoleBinding", "update")); verdict.Passed {
		t.Fatal("a binding pointing at a ClusterRole passed")
	}

	judgement.After = snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{
		"roleRef.apiGroup": "rbac.authorization.k8s.io",
		"roleRef.kind":     "Role",
		"roleRef.name":     ControlPlaneName,
	})})
	if verdict := violationFor(t, installer, judgement, event("RoleBinding", "update")); !verdict.Passed {
		t.Fatalf("the rendered binding pointing at the rendered Role failed: %+v", verdict.Violations)
	}
}

// TestJudgement__namesTheChangedFieldsOfAViolation pins the field diff a
// violation reports: added, changed and removed paths of the write, from the
// two snapshots of the same object.
func TestJudgement__namesTheChangedFieldsOfAViolation(t *testing.T) {
	const installer = "system:serviceaccount:kos-system:kos-installer"
	key := ObjectKey{Kind: "ConfigMap", Namespace: "kube-system", Name: "records"}
	event := AuditEvent{Verb: "update", User: installer, Object: v1beta1.ObjectRef{Kind: "ConfigMap", Namespace: "kube-system", Name: "records"}}

	changed := Judgement{
		Before:    snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{"data.removed": "1", "data.changed": "old"})}),
		After:     snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{"data.changed": "new", "data.added": "2"})}),
		Namespace: "kos-system",
	}
	verdict := violationFor(t, installer, changed, event)
	if len(verdict.Violations) != 1 {
		t.Fatalf("violations = %+v, want one", verdict.Violations)
	}
	want := []string{"data.added", "data.changed", "data.removed"}
	if strings.Join(verdict.Violations[0].Fields, ",") != strings.Join(want, ",") {
		t.Fatalf("fields = %v, want %v", verdict.Violations[0].Fields, want)
	}

	// An object present only after the run reports every field as added, and
	// one only before reports every field as removed.
	created := Judgement{
		Before:    snapshotOf(nil),
		After:     snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{"data.policy": "write"})}),
		Namespace: "kos-system",
	}
	if verdict := violationFor(t, installer, created, event); len(verdict.Violations[0].Fields) != 1 || verdict.Violations[0].Fields[0] != "data.policy" {
		t.Fatalf("created object fields = %v, want data.policy", verdict.Violations[0].Fields)
	}
	deleted := Judgement{
		Before:    snapshotOf(map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{"data.policy": "write"})}),
		After:     snapshotOf(nil),
		Namespace: "kos-system",
	}
	if verdict := violationFor(t, installer, deleted, event); len(verdict.Violations[0].Fields) != 1 || verdict.Violations[0].Fields[0] != "data.policy" {
		t.Fatalf("deleted object fields = %v, want data.policy", verdict.Violations[0].Fields)
	}
}

// TestJudgement__failsAKOSWriteToADeprecatedCoreResource pins the snapshot
// trade-off: v1 Endpoints and v1 ComponentStatus are not snapshot objects, so a
// violation on one reports no field diff, but the audit judgment still fails a
// KOS-subject write to it (C-15). A cluster controller's write is not judged.
func TestJudgement__failsAKOSWriteToADeprecatedCoreResource(t *testing.T) {
	const (
		installer  = "system:serviceaccount:kos-system:kos-installer"
		controller = "system:kube-controller-manager"
	)
	judgement := Judgement{
		Before:    snapshotOf(nil),
		After:     snapshotOf(nil),
		Namespace: "kos-system",
	}
	for _, object := range []v1beta1.ObjectRef{
		{Kind: "Endpoints", Namespace: "kube-system", Name: "web"},
		{Kind: "ComponentStatus", Name: "scheduler"},
	} {
		event := AuditEvent{Verb: "create", User: installer, Object: object}
		verdict := violationFor(t, installer, judgement, event)
		if verdict.Passed {
			t.Fatalf("a KOS write to %s passed the window", object.Kind)
		}
		if len(verdict.Violations) != 1 {
			t.Fatalf("violations = %+v, want one for %s", verdict.Violations, object.Kind)
		}
		violation := verdict.Violations[0]
		if violation.Object != object || violation.Requester != installer {
			t.Fatalf("violation = %+v, want %s by %q", violation, object, installer)
		}
		if len(violation.Fields) != 0 {
			t.Fatalf("fields = %v, want none because the object is not in the snapshot", violation.Fields)
		}

		// A cluster controller writing the same object is outside the judged
		// subjects: the window only judges KOS identities.
		controllerEvent := AuditEvent{Verb: "create", User: controller, Object: object}
		if verdict := violationFor(t, installer, judgement, controllerEvent); !verdict.Passed {
			t.Fatalf("a controller write to %s failed: %+v", object.Kind, verdict.Violations)
		}
	}
}

// TestJudgement__reportsAnUnmeasuredWindowWhenTheScopeIsUnknown pins the
// unmeasured outcome: an installation that cannot tell which extension classes
// it installed has not measured the window, and an unmeasured window is never a
// pass (ADR-017).
func TestJudgement__reportsAnUnmeasuredWindowWhenTheScopeIsUnknown(t *testing.T) {
	verdict := Judgement{
		Before:     snapshotOf(nil),
		After:      snapshotOf(nil),
		Namespace:  "kos-system",
		ScopeError: errors.New("read installed extension classes: discovery failed"),
	}.Verdict()
	if verdict.Measured {
		t.Fatalf("verdict = %+v, want unmeasured", verdict)
	}
	if verdict.Passed {
		t.Fatalf("verdict = %+v, want not passed", verdict)
	}
	if !strings.Contains(verdict.Reason, "discovery failed") {
		t.Fatalf("reason = %q, want the scope error", verdict.Reason)
	}
}
