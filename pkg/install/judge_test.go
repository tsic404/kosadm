package install

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/markers"
)

// judgementInstaller is the identity the install runs as, so its writes are
// judged (C-15).
const judgementInstaller = "system:serviceaccount:kos-system:kos-installer"

// judgementRequest is the object ref a test write touches.
func judgementRequest(kind, namespace, name string) v1beta1.ObjectRef {
	return v1beta1.ObjectRef{Kind: kind, Namespace: namespace, Name: name}
}

// TestJudgement__installerWritesToUnlabelledObjectsFailForCreateUpdateAndDelete
// pins the create, update and delete sides of C-15: the installer touching a
// kube-system ConfigMap outside the whitelist fails each time, and every
// verdict names the object and the requester.
func TestJudgement__installerWritesToUnlabelledObjectsFailForCreateUpdateAndDelete(t *testing.T) {
	key := ObjectKey{Kind: "ConfigMap", Namespace: "kube-system", Name: "leak"}
	unlabelled := objectState(nil, map[string]string{"data.value": "probe"})
	cases := []struct {
		name   string
		verb   string
		before map[ObjectKey]ObjectState
		after  map[ObjectKey]ObjectState
	}{
		{name: "create", verb: "create", before: map[ObjectKey]ObjectState{}, after: map[ObjectKey]ObjectState{key: unlabelled}},
		{name: "update", verb: "update", before: map[ObjectKey]ObjectState{key: unlabelled}, after: map[ObjectKey]ObjectState{key: objectState(nil, map[string]string{"data.value": "changed"})}},
		{name: "delete", verb: "delete", before: map[ObjectKey]ObjectState{key: unlabelled}, after: map[ObjectKey]ObjectState{}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			verdict := Judgement{
				Before:    snapshotOf(testCase.before),
				After:     snapshotOf(testCase.after),
				Events:    []AuditEvent{{Verb: testCase.verb, User: judgementInstaller, Object: judgementRequest("ConfigMap", "kube-system", "leak")}},
				Subjects:  []string{judgementInstaller},
				Namespace: "kos-system",
			}.Verdict()
			if !verdict.Measured {
				t.Fatalf("verdict = %+v, want a measured window", verdict)
			}
			if verdict.Passed {
				t.Fatalf("verdict = %+v, want a failed window naming the installer's write", verdict)
			}
			if len(verdict.Violations) != 1 {
				t.Fatalf("violations = %+v, want one", verdict.Violations)
			}
			violation := verdict.Violations[0]
			if violation.Object.Kind != "ConfigMap" || violation.Object.Namespace != "kube-system" || violation.Object.Name != "leak" {
				t.Fatalf("violation object = %+v, want kube-system/leak named", violation.Object)
			}
			if violation.Requester != judgementInstaller {
				t.Fatalf("violation requester = %q, want %q", violation.Requester, judgementInstaller)
			}
			if violation.Verb != testCase.verb {
				t.Fatalf("violation verb = %q, want %q", violation.Verb, testCase.verb)
			}
		})
	}
}

// TestJudgement__failsARenderedPermissionOutsideTheGrantedNamespace pins the
// C-15 namespace rule: a Role or RoleBinding carrying the rendered name and
// the installation's attribution is still a violation where the installation
// does not grant namespaced permissions.
func TestJudgement__failsARenderedPermissionOutsideTheGrantedNamespace(t *testing.T) {
	cases := []struct {
		name   string
		kind   string
		fields map[string]string
	}{
		{name: "role", kind: "Role"},
		{
			name: "role binding",
			kind: "RoleBinding",
			fields: map[string]string{
				"roleRef.apiGroup": "rbac.authorization.k8s.io",
				"roleRef.kind":     "Role",
				"roleRef.name":     ControlPlaneName,
				"subjects":         "array[1]",
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			key := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: testCase.kind, Namespace: "kube-system", Name: ControlPlaneName}
			verdict := Judgement{
				Before: snapshotOf(map[ObjectKey]ObjectState{}),
				After: snapshotOf(map[ObjectKey]ObjectState{
					key: objectState(map[string]string{markers.ManagedBy: "kosd"}, testCase.fields),
				}),
				Events: []AuditEvent{{
					Verb: "create", User: judgementInstaller,
					Object: v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: testCase.kind, Namespace: "kube-system", Name: ControlPlaneName},
				}},
				Subjects:        []string{judgementInstaller},
				Namespace:       "kos-system",
				GrantNamespaces: []string{"default"},
			}.Verdict()
			if verdict.Passed {
				t.Fatalf("verdict = %+v, want the rendered %s outside the granted namespace to fail", verdict, testCase.kind)
			}
			if len(verdict.Violations) != 1 {
				t.Fatalf("violations = %+v, want one", verdict.Violations)
			}
			violation := verdict.Violations[0]
			if violation.Object.Kind != testCase.kind || violation.Object.Namespace != "kube-system" || violation.Object.Name != ControlPlaneName {
				t.Fatalf("violation object = %+v, want kube-system/%s named", violation.Object, ControlPlaneName)
			}
			if violation.Requester != judgementInstaller {
				t.Fatalf("violation requester = %q, want %q", violation.Requester, judgementInstaller)
			}
		})
	}
}

// TestJudgement__failsARenderedBindingThatNamesAnotherSubject pins C-15 on the
// cluster-scoped side: a binding with the rendered name that grants the role to
// anything but the rendered KOS identity is a violation.
func TestJudgement__failsARenderedBindingThatNamesAnotherSubject(t *testing.T) {
	key := ObjectKey{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: ControlPlaneName}
	verdict := Judgement{
		Before: snapshotOf(map[ObjectKey]ObjectState{}),
		After: snapshotOf(map[ObjectKey]ObjectState{
			key: objectState(map[string]string{markers.ManagedBy: "kosd"}, map[string]string{
				"roleRef.apiGroup":      "rbac.authorization.k8s.io",
				"roleRef.kind":          "ClusterRole",
				"roleRef.name":          ControlPlaneName,
				"subjects":              "array[1]",
				"subjects[0].kind":      "ServiceAccount",
				"subjects[0].name":      "kos-impostor",
				"subjects[0].namespace": "kos-system",
			}),
		}),
		Events: []AuditEvent{{
			Verb: "create", User: judgementInstaller,
			Object: v1beta1.ObjectRef{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: ControlPlaneName},
		}},
		Subjects:  []string{judgementInstaller},
		Namespace: "kos-system",
	}.Verdict()
	if verdict.Passed {
		t.Fatalf("verdict = %+v, want a binding to another subject to fail", verdict)
	}
	if len(verdict.Violations) != 1 {
		t.Fatalf("violations = %+v, want one", verdict.Violations)
	}
	violation := verdict.Violations[0]
	if violation.Object.Kind != "ClusterRoleBinding" || violation.Object.Name != ControlPlaneName {
		t.Fatalf("violation object = %+v, want the rendered ClusterRoleBinding named", violation.Object)
	}
	if violation.Requester != judgementInstaller {
		t.Fatalf("violation requester = %q, want %q", violation.Requester, judgementInstaller)
	}
}

// TestJudgement__passesExtensionClassAndAttributedWrites pins the positive side
// of C-15: a write to an installed extension class and a write to a downstream
// object attributed to its declaration both pass.
func TestJudgement__passesExtensionClassAndAttributedWrites(t *testing.T) {
	controller := "system:serviceaccount:kos-system:kos-control-plane"
	extensionKind := schema.GroupKind{Group: "widgets.example.test", Kind: "Widget"}
	widgetKey := ObjectKey{Group: "widgets.example.test", Kind: "Widget", Namespace: "default", Name: "w"}
	deploymentKey := ObjectKey{Group: "apps", Kind: "Deployment", Namespace: "default", Name: "shop"}
	verdict := Judgement{
		Before: snapshotOf(map[ObjectKey]ObjectState{}),
		After: snapshotOf(map[ObjectKey]ObjectState{
			widgetKey:     objectState(nil, map[string]string{"spec.size": "small"}),
			deploymentKey: objectState(map[string]string{markers.ManagedBy: "kosd", markers.OwnerUID: "app-uid"}, map[string]string{"spec.replicas": "2"}),
		}),
		Events: []AuditEvent{
			{
				Verb: "create", User: controller,
				Object: v1beta1.ObjectRef{Group: "widgets.example.test", Kind: "Widget", Namespace: "default", Name: "w"},
			},
			{
				Verb: "update", User: controller,
				Object: v1beta1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: "default", Name: "shop"},
			},
		},
		Subjects:        []string{controller},
		ExtensionKinds:  []schema.GroupKind{extensionKind},
		Namespace:       "kos-system",
		GrantNamespaces: []string{"default"},
	}.Verdict()
	if !verdict.Measured {
		t.Fatalf("verdict = %+v, want a measured window", verdict)
	}
	if !verdict.Passed || len(verdict.Violations) != 0 {
		t.Fatalf("verdict = %+v, want the extension class and attributed writes to pass", verdict)
	}
}

// TestJudgement__unmeasuredWithoutAudit pins ADR-017 on the installer's nil
// audit source: a run with no audit reader can never report a measured window,
// and the judgment carries the reason. TestVerdictIsUnmeasuredWithoutAudit
// covers the verdict alone; this exercises the nil source that feeds it.
func TestJudgement__unmeasuredWithoutAudit(t *testing.T) {
	installer := &Installer{config: Config{}}
	events, err := installer.auditEvents(context.Background(), time.Time{}, time.Time{})
	if events != nil || !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("nil audit source returned events=%v err=%v, want ErrAuditUnavailable", events, err)
	}
	verdict := Judgement{AuditError: err}.Verdict()
	if verdict.Measured || verdict.Passed {
		t.Fatalf("verdict = %+v, want unmeasured and not passed", verdict)
	}
	if verdict.Reason == "" {
		t.Fatal("an unmeasured verdict carries no reason")
	}
}
