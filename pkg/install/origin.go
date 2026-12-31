package install

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"
)

const (
	OriginServiceAccount = "kos-origin"
	OriginRoleName       = "kos-origin"
	OriginCreatePrefix   = "kosd-origin-create-"
)

var (
	roleGVR           = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	roleBindingGVR    = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
	serviceAccountGVR = schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
)

func originIdentityDocuments(plan Plan, labels map[string]any) []Document {
	sa := map[string]any{"metadata": map[string]any{"name": OriginServiceAccount, "namespace": plan.Namespace, "labels": labels}}
	sa["apiVersion"], sa["kind"] = "v1", "ServiceAccount"
	role := map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
		"metadata": map[string]any{"name": OriginRoleName, "namespace": plan.Namespace, "labels": labels},
		rulesKey:   []any{namedRule([]string{""}, []string{"configmaps"}, []string{"get", "update", "patch"}, []string{AppOriginsConfigMap})},
	}
	binding := map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
		"metadata": map[string]any{"name": OriginRoleName, "namespace": plan.Namespace, "labels": labels},
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": OriginRoleName},
		"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": OriginServiceAccount, "namespace": plan.Namespace}},
	}
	return []Document{
		{GVR: serviceAccountGVR, Object: &unstructured.Unstructured{Object: sa}},
		{GVR: roleGVR, Object: &unstructured.Unstructured{Object: role}},
		{GVR: roleBindingGVR, Object: &unstructured.Unstructured{Object: binding}},
	}
}

const rulesKey = "rules"

func (i *Installer) ensureWindowConfigObjects(ctx context.Context) error {
	dynamicClient := i.config.Dynamic
	if _, err := dynamicClient.Resource(stateConfigMapGVR).Namespace(i.plan.Namespace).Get(ctx, AppOriginsConfigMap, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		if err := i.createOriginConfigMap(ctx); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("read %s: %w", AppOriginsConfigMap, err)
	}
	if _, err := dynamicClient.Resource(stateConfigMapGVR).Namespace(i.plan.Namespace).Get(ctx, WindowRoutingConfigMap, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": WindowRoutingConfigMap, "namespace": i.plan.Namespace, "labels": map[string]any{markers.ManagedBy: write.ManagedByValue}},
			"data":     map[string]any{},
		}}
		created, uid, err := i.ensureDynamic(ctx, i.managed(), stateConfigMapGVR, object)
		if err != nil {
			return err
		}
		if created {
			i.created = append(i.created, createdObject{gvr: stateConfigMapGVR, namespace: i.plan.Namespace, name: WindowRoutingConfigMap, uid: uid})
		}
	} else if err != nil {
		return fmt.Errorf("read %s: %w", WindowRoutingConfigMap, err)
	}
	return nil
}

func (i *Installer) createOriginConfigMap(ctx context.Context) error {
	operationID := ""
	if i.store != nil {
		operationID = i.store.OperationID
	} else {
		operationID = uuid.NewString()
	}
	roleName := OriginCreatePrefix + strings.ToLower(operationID)
	operator := OperatorSubjectFrom(i.caller)
	if i.store != nil {
		i.store.Operation.RBAC = OperationRBAC{Name: roleName, OperatorSubject: operator.String(), Phase: "prepare"}
		if err := i.store.persistOperation(); err != nil {
			return err
		}
	}
	role := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
		"metadata": map[string]any{"name": roleName, "namespace": i.plan.Namespace},
		rulesKey:   []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"configmaps"}, "verbs": []any{"create"}}},
	}}
	createdRole, err := i.createLedgerObject(ctx, i.config.Dynamic, roleGVR, role)
	if err != nil {
		return fmt.Errorf("create operation-scoped origin Role: %w", err)
	}
	roleUID := string(createdRole.GetUID())
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
		"metadata": map[string]any{"name": roleName, "namespace": i.plan.Namespace},
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": roleName},
		"subjects": []any{operator.AsSubject()},
	}}
	createdBinding, err := i.createLedgerObject(ctx, i.config.Dynamic, roleBindingGVR, binding)
	if err != nil {
		_ = i.deleteExactObject(ctx, roleGVR, i.plan.Namespace, roleName, roleUID)
		return fmt.Errorf("create operation-scoped origin RoleBinding: %w", err)
	}
	bindingUID := string(createdBinding.GetUID())
	if i.store != nil {
		i.store.Operation.RBAC.UID = bindingUID
		i.store.Operation.RBAC.Phase = "created"
		if err := i.store.persistOperation(); err != nil {
			return err
		}
	}
	createErr := error(nil)
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": AppOriginsConfigMap, "namespace": i.plan.Namespace, "labels": map[string]any{markers.ManagedBy: write.ManagedByValue}},
		"data":     map[string]any{AppOriginsClaimsKey: "{}"},
	}}
	created, uid, err := i.ensureDynamic(ctx, i.managed(), stateConfigMapGVR, object)
	if err != nil {
		createErr = err
	} else if created {
		i.created = append(i.created, createdObject{gvr: stateConfigMapGVR, namespace: i.plan.Namespace, name: AppOriginsConfigMap, uid: uid})
	}
	revokeErr := i.revokeOriginRBAC(ctx, roleName, roleUID, bindingUID)
	if createErr != nil || revokeErr != nil {
		return errors.Join(createErr, revokeErr)
	}
	return nil
}

func (i *Installer) revokeOriginRBAC(ctx context.Context, name, roleUID, bindingUID string) error {
	problems := make([]error, 0, 2)
	if err := i.deleteExactObject(ctx, roleBindingGVR, i.plan.Namespace, name, bindingUID); err != nil {
		problems = append(problems, err)
	}
	if err := i.deleteExactObject(ctx, roleGVR, i.plan.Namespace, name, roleUID); err != nil {
		problems = append(problems, err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("revoke operation-scoped origin RBAC %s: %w", name, errors.Join(problems...))
	}
	if i.store != nil {
		i.store.Operation.RBAC.Phase = "revoked"
		if err := i.store.persistOperation(); err != nil {
			return err
		}
	}
	return nil
}

// deleteExactObject verifies the stored UID before deleting and reads absence back.
func (i *Installer) deleteExactObject(ctx context.Context, gvr schema.GroupVersionResource, namespace, name, uid string) error {
	resource := i.config.Dynamic.Resource(gvr)
	var writable dynamic.ResourceInterface = resource
	if namespace != "" {
		writable = resource.Namespace(namespace)
	}
	live, err := writable.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s %s: %w", gvr.Resource, name, err)
	}
	if uid != "" && string(live.GetUID()) != uid {
		return fmt.Errorf("InstallIdentityResidual: %s %s UID %s does not match recorded UID %s", gvr.Resource, name, live.GetUID(), uid)
	}
	uidValue := types.UID(live.GetUID())
	if err := writable.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uidValue}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s %s: %w", gvr.Resource, name, err)
	}
	if _, err := writable.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		if err == nil {
			return fmt.Errorf("%s %s still present after delete", gvr.Resource, name)
		}
		return fmt.Errorf("read %s %s after delete: %w", gvr.Resource, name, err)
	}
	return nil
}

// OperatorSubject is the local install operator identity a RoleBinding names.
type OperatorSubject struct {
	Kind      string
	Name      string
	Namespace string
}

func (s OperatorSubject) AsSubject() map[string]any {
	if s.Kind == "ServiceAccount" {
		return map[string]any{"kind": "ServiceAccount", "name": s.Name, "namespace": s.Namespace}
	}
	return map[string]any{"kind": "User", "name": s.Name}
}

func OperatorSubjectFrom(caller string) OperatorSubject {
	parts := strings.Split(caller, ":")
	if len(parts) == 4 && parts[0] == "system" && parts[1] == "serviceaccount" {
		return OperatorSubject{Kind: "ServiceAccount", Namespace: parts[2], Name: parts[3]}
	}
	return OperatorSubject{Kind: "User", Name: caller}
}

func (s OperatorSubject) String() string {
	if s.Kind == "ServiceAccount" {
		return "system:serviceaccount:" + s.Namespace + ":" + s.Name
	}
	return s.Name
}
