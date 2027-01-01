package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/pkg/windowrouting"
)

// RecoverConfig identifies one interrupted operation to settle from the local
// state root. The operation id is the only addressing key; the state root is
// never guessed from the current directory (ADM-C-54).
type RecoverConfig struct {
	OperationID string
	StateRoot   string
	Dynamic     dynamic.Interface
}

// RecoverResult reports what the recovery found and did.
type RecoverResult struct {
	OperationID     string   `json:"operationId"`
	InstallationUID string   `json:"installationUid"`
	Phase           string   `json:"phase"`
	State           string   `json:"state"`
	Actions         []string `json:"actions"`
}

// Recover settles an operation whose installing process exited without a
// terminal state. It revokes a leftover operation-scoped origin grant first,
// then finishes or rolls back the asset route and initial-install objects, and
// records a residual state when the live cluster does not match the WAL.
func Recover(ctx context.Context, config RecoverConfig) (RecoverResult, error) {
	result := RecoverResult{OperationID: config.OperationID, Actions: []string{}}
	if _, err := uuid.Parse(config.OperationID); err != nil {
		return result, fmt.Errorf("operation id must be a UUID: %w", err)
	}
	root := config.StateRoot
	if root == "" {
		resolved, err := ResolveStateRoot()
		if err != nil {
			return result, err
		}
		root = resolved
	}
	if !filepath.IsAbs(root) {
		return result, errors.New("InstallIdentityResidual: state root must be absolute")
	}
	store, err := findOperationState(root, config.OperationID)
	if err != nil {
		return result, err
	}
	if store == nil {
		return result, fmt.Errorf("operation %s is not recorded under %s", config.OperationID, root)
	}
	if store.pending() {
		if config.Dynamic == nil {
			return result, errors.New("recovery requires a cluster client")
		}
		if err := settlePendingState(ctx, config.Dynamic, store, &result); err != nil {
			return result, err
		}
	}
	result.InstallationUID = store.InstallationUID
	result.Phase = store.Operation.Phase
	result.State = store.Operation.State
	if store.Operation.State == "committed" || store.Operation.State == "rolled_back" {
		return result, nil
	}
	if config.Dynamic == nil {
		return result, errors.New("recovery requires a cluster client")
	}
	namespace := store.Operation.DName
	if namespace == "" {
		namespace = store.Plan.D.Namespace
	}
	if err := recoverOperationRBAC(ctx, config.Dynamic, store, namespace, &result); err != nil {
		return finishResidual(store, result, err)
	}
	if store.Operation.TLSDelivery.Phase == AssetDeliveryPhaseRouteCommitPending {
		if err := recoverAssetRoute(ctx, config.Dynamic, store, namespace, &result); err != nil {
			return finishResidual(store, result, err)
		}
	}
	if store.Operation.InstallMode == "initial" && !store.Operation.DPreexisting {
		if err := rollbackInitialOperation(ctx, config.Dynamic, store, &result); err != nil {
			return finishResidual(store, result, err)
		}
		store.Operation.State = "rolled_back"
		if err := store.setOperationState("rolled_back"); err != nil {
			return result, err
		}
		result.State = store.Operation.State
		return result, nil
	}
	// A preexisting namespace is never deleted; anything still unattributed is
	// left for the operator as a residual instead of guessing.
	if err := store.setOperationState("residual"); err != nil {
		return result, err
	}
	result.State = store.Operation.State
	return result, fmt.Errorf("InstallIdentityResidual: operation %s needs operator review under %s", store.OperationID, root)
}

func finishResidual(store *StateStore, result RecoverResult, cause error) (RecoverResult, error) {
	store.Operation.State = "residual"
	if err := store.setOperationState("residual"); err != nil {
		return result, errors.Join(cause, err)
	}
	result.State = store.Operation.State
	return result, cause
}

func findOperationState(root, operationID string) (*StateStore, error) {
	base := filepath.Join(root, "installations")
	entries, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state root: %w", err)
	}
	var found *StateStore
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		operationPath := filepath.Join(base, entry.Name(), "operations", operationID+".json")
		if _, err := os.Stat(operationPath); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("read operation WAL %s: %w", operationPath, err)
		}
		if found != nil {
			return nil, fmt.Errorf("InstallIdentityResidual: operation %s exists under more than one installation", operationID)
		}
		store := newStateStore(root, entry.Name(), operationID)
		if err := store.load(); err != nil {
			return nil, err
		}
		found = store
	}
	if found != nil && found.Operation.OperationID != operationID {
		return nil, fmt.Errorf("InstallIdentityResidual: operation WAL names operation %s, not %s", found.Operation.OperationID, operationID)
	}
	return found, nil
}

// settlePendingState verifies the cluster evidence of a one-sided operation WAL
// and then commits the pending sequence to the state plan (ADM-C-54). A planless
// WAL is legal only for the first d_identity_prepare commit. Evidence that does
// not match the recorded phase is reported as residual without rewriting the
// plan or touching cluster objects.
func settlePendingState(ctx context.Context, client dynamic.Interface, store *StateStore, result *RecoverResult) error {
	operation := &store.Operation
	if !store.hasOperation {
		return errors.New("InstallIdentityResidual: pending state has no operation WAL")
	}
	if !store.hasPlan {
		if operation.CommitSequence != 1 || operation.PrevDigest != "" || operation.Phase != PhaseDIdentityPrepare {
			return errors.New("InstallIdentityResidual: operation WAL without a state plan is not an initial d_identity_prepare commit")
		}
	} else if operation.CommitSequence != store.Plan.CommitSequence+1 || operation.PrevDigest != store.Plan.OperationDigest {
		return errors.New("InstallIdentityResidual: pending operation WAL does not follow the state plan")
	}
	targetPhase := operation.Phase
	mutated := false
	if operation.State == "rolled_back" && !operation.DPreexisting {
		if _, err := client.Resource(namespaceGVR).Get(ctx, operation.DName, metav1.GetOptions{}); err == nil {
			return errors.New("InstallIdentityResidual: rolled-back operation still has its installation namespace")
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("InstallIdentityResidual: read installation namespace %s: %w", operation.DName, err)
		}
	} else {
		switch operation.Phase {
		case PhaseDIdentityPrepare:
			namespace, err := client.Resource(namespaceGVR).Get(ctx, operation.DName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				break
			}
			if err != nil {
				return fmt.Errorf("InstallIdentityResidual: read installation namespace %s: %w", operation.DName, err)
			}
			if namespace.GetAnnotations()[InstallationUIDAnnotation] != store.InstallationUID {
				return errors.New("InstallIdentityResidual: installation namespace annotation does not match the operation installation UID")
			}
			namespaceUID := string(namespace.GetUID())
			if namespaceUID == "" {
				return errors.New("InstallIdentityResidual: installation namespace has no UID")
			}
			if operation.DIdentity.NamespaceUID == "" {
				return fmt.Errorf("InstallIdentityResidual: installation namespace %s exists but the operation WAL has no verified UID", operation.DName)
			}
			if operation.DIdentity.NamespaceUID != namespaceUID {
				return errors.New("InstallIdentityResidual: installation namespace UID does not match the operation WAL")
			}
			targetPhase = PhaseDNamespaceCreated
		case PhaseDNamespaceCreated:
			if err := validateNamespaceEvidence(ctx, client, store); err != nil {
				return err
			}
			if operation.DIdentity.InstallationRecordUID != "" || ledgerRecordUID(store) != "" {
				if err := validateRecordEvidence(ctx, client, store, &mutated); err != nil {
					return err
				}
				targetPhase = PhaseDIdentityCommitted
			}
		case PhaseDInstallationRecordCommited:
			if err := validateNamespaceEvidence(ctx, client, store); err != nil {
				return err
			}
			if err := validateRecordEvidence(ctx, client, store, &mutated); err != nil {
				return err
			}
			targetPhase = PhaseDIdentityCommitted
		case PhaseDIdentityCommitted:
			if err := validateNamespaceEvidence(ctx, client, store); err != nil {
				return err
			}
			if err := validateRecordEvidence(ctx, client, store, &mutated); err != nil {
				return err
			}
		default:
			return errors.New("InstallIdentityResidual: operation WAL carries an unknown identity phase")
		}
	}
	if mutated {
		if targetPhase != operation.Phase {
			operation.Phase = targetPhase
		}
		operation.OperationDigest = operation.digest()
		if err := writeJSONFile(store.operationPath(), operation); err != nil {
			return fmt.Errorf("write operation WAL: %w", err)
		}
	}
	if err := store.syncPlanFromOperation(targetPhase); err != nil {
		return err
	}
	result.Actions = append(result.Actions, "settled pending operation WAL into the state plan")
	return nil
}

func ledgerRecordUID(store *StateStore) string {
	for index := len(store.Operation.CreatedObjects) - 1; index >= 0; index-- {
		entry := store.Operation.CreatedObjects[index]
		if entry.Kind == "ConfigMap" && entry.Namespace == store.Operation.DName && entry.Name == InstallationRecordName {
			return entry.UID
		}
	}
	return ""
}

func validateNamespaceEvidence(ctx context.Context, client dynamic.Interface, store *StateStore) error {
	operation := &store.Operation
	namespace, err := client.Resource(namespaceGVR).Get(ctx, operation.DName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: read installation namespace %s: %w", operation.DName, err)
	}
	if namespace.GetAnnotations()[InstallationUIDAnnotation] != store.InstallationUID {
		return errors.New("InstallIdentityResidual: installation namespace annotation does not match the operation installation UID")
	}
	liveUID := string(namespace.GetUID())
	if liveUID == "" {
		return errors.New("InstallIdentityResidual: installation namespace has no UID")
	}
	recorded := operation.DIdentity.NamespaceUID
	if recorded == "" {
		recorded = store.Plan.D.NamespaceUID
	}
	if recorded == "" || recorded != liveUID {
		return errors.New("InstallIdentityResidual: installation namespace UID does not match the recorded D identity")
	}
	return nil
}

func validateRecordEvidence(ctx context.Context, client dynamic.Interface, store *StateStore, mutated *bool) error {
	operation := &store.Operation
	record, err := client.Resource(stateConfigMapGVR).Namespace(operation.DName).Get(ctx, InstallationRecordName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: read installation record: %w", err)
	}
	parsed, err := parseInstallationRecord(unstructuredToConfigMap(record))
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: %w", err)
	}
	recordedUID := operation.DIdentity.InstallationRecordUID
	if recordedUID == "" {
		recordedUID = ledgerRecordUID(store)
	}
	if recordedUID == "" || string(record.GetUID()) != recordedUID {
		return errors.New("InstallIdentityResidual: installation record UID does not match the operation WAL")
	}
	if parsed.InstallationUID != store.InstallationUID || parsed.NamespaceName != operation.DName || parsed.NamespaceUID != operation.DIdentity.NamespaceUID {
		return errors.New("InstallIdentityResidual: installation record content does not match the operation identity")
	}
	content := parsedRecordContent(record)
	if operation.DIdentity.InstallationRecordUID != recordedUID || operation.DIdentity.RecordContent != content {
		operation.DIdentity.InstallationRecordUID = recordedUID
		operation.DIdentity.RecordContent = content
		if mutated != nil {
			*mutated = true
		}
	}
	return nil
}

func recoverOperationRBAC(ctx context.Context, client dynamic.Interface, store *StateStore, namespace string, result *RecoverResult) error {
	rbac := store.Operation.RBAC
	if rbac.Name == "" {
		return nil
	}
	resource := client.Resource(roleBindingGVR).Namespace(namespace)
	binding, err := resource.Get(ctx, rbac.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("read operation RoleBinding %s: %w", rbac.Name, err)
	}
	role, roleErr := client.Resource(roleGVR).Namespace(namespace).Get(ctx, rbac.Name, metav1.GetOptions{})
	if roleErr != nil && !apierrors.IsNotFound(roleErr) {
		return fmt.Errorf("read operation Role %s: %w", rbac.Name, roleErr)
	}
	if err == nil {
		if err := verifyOperationRoleBinding(binding, store); err != nil {
			return err
		}
		uid := types.UID(binding.GetUID())
		if err := resource.Delete(ctx, rbac.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete operation RoleBinding %s: %w", rbac.Name, err)
		}
		if _, err := resource.Get(ctx, rbac.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return fmt.Errorf("operation RoleBinding %s was not removed", rbac.Name)
		}
		result.Actions = append(result.Actions, "deleted operation RoleBinding "+rbac.Name)
	}
	if roleErr == nil {
		if err := verifyOperationRole(role); err != nil {
			return err
		}
		uid := types.UID(role.GetUID())
		if err := client.Resource(roleGVR).Namespace(namespace).Delete(ctx, rbac.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete operation Role %s: %w", rbac.Name, err)
		}
		if _, err := client.Resource(roleGVR).Namespace(namespace).Get(ctx, rbac.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return fmt.Errorf("operation Role %s was not removed", rbac.Name)
		}
		result.Actions = append(result.Actions, "deleted operation Role "+rbac.Name)
	}
	store.Operation.RBAC.Phase = "revoked"
	if err := store.persistOperation(); err != nil {
		return err
	}
	return nil
}

func verifyOperationRoleBinding(binding *unstructured.Unstructured, store *StateStore) error {
	if binding.GetNamespace() != store.Operation.DName {
		return fmt.Errorf("InstallIdentityResidual: operation RoleBinding %s is in namespace %s", binding.GetName(), binding.GetNamespace())
	}
	if binding.GetName() != OriginCreatePrefix+strings.ToLower(store.OperationID) {
		return fmt.Errorf("InstallIdentityResidual: operation RoleBinding name %s does not carry operation %s", binding.GetName(), store.OperationID)
	}
	if recorded := store.Operation.RBAC.UID; recorded != "" && string(binding.GetUID()) != recorded {
		return fmt.Errorf("InstallIdentityResidual: operation RoleBinding UID %s does not match recorded UID %s", binding.GetUID(), recorded)
	}
	if store.Operation.RBAC.OperatorSubject != "" {
		subjects, _, _ := unstructured.NestedSlice(binding.Object, "subjects")
		matched := false
		for _, raw := range subjects {
			entry, _ := raw.(map[string]any)
			kind, _ := entry["kind"].(string)
			name, _ := entry["name"].(string)
			namespace, _ := entry["namespace"].(string)
			if (OperatorSubject{Kind: kind, Name: name, Namespace: namespace}).String() == store.Operation.RBAC.OperatorSubject {
				matched = true
			}
		}
		if !matched {
			return errors.New("InstallIdentityResidual: operation RoleBinding subject does not match the recorded operator")
		}
	}
	return nil
}

func verifyOperationRole(role *unstructured.Unstructured) error {
	rules, _, _ := unstructured.NestedSlice(role.Object, rulesKey)
	if len(rules) != 1 {
		return errors.New("InstallIdentityResidual: operation Role does not carry exactly one rule")
	}
	rule, _ := rules[0].(map[string]any)
	verbs, _ := rule["verbs"].([]any)
	resources, _ := rule["resources"].([]any)
	if len(verbs) != 1 || verbs[0] != "create" || len(resources) != 1 || resources[0] != "configmaps" {
		return errors.New("InstallIdentityResidual: operation Role rule is not the configmaps create grant")
	}
	return nil
}

func recoverAssetRoute(ctx context.Context, client dynamic.Interface, store *StateStore, namespace string, result *RecoverResult) error {
	delivery := &store.Operation.TLSDelivery
	resource := client.Resource(stateConfigMapGVR).Namespace(namespace)
	route, err := resource.Get(ctx, WindowRoutingConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if delivery.PreviousRoute.State == "absent" || delivery.PreviousRoute.State == "" {
			delivery.Phase = AssetDeliveryPhaseReadbackFailed
			if err := store.setOperationState("failed"); err != nil {
				return err
			}
			result.Actions = append(result.Actions, "left route absent after interrupted asset delivery")
			return nil
		}
		return errors.New("InstallIdentityResidual: previous routing document is missing during recovery")
	}
	if err != nil {
		return fmt.Errorf("read routing document: %w", err)
	}
	if routeMatchesCandidate(route, delivery) {
		delivery.Phase = AssetDeliveryPhaseRouteCommitted
		if err := store.persistOperation(); err != nil {
			return err
		}
		result.Actions = append(result.Actions, "recorded committed asset route")
		return nil
	}
	if routeMatchesPrevious(route, delivery.PreviousRoute) {
		delivery.Phase = AssetDeliveryPhaseReadbackFailed
		if err := store.setOperationState("failed"); err != nil {
			return err
		}
		result.Actions = append(result.Actions, "kept previous asset route")
		return nil
	}
	if err := restorePreviousRoute(ctx, client, store, namespace, route); err != nil {
		return err
	}
	delivery.Phase = AssetDeliveryPhaseReadbackFailed
	if err := store.setOperationState("failed"); err != nil {
		return err
	}
	result.Actions = append(result.Actions, "restored previous asset route")
	return nil
}

func routeMatchesCandidate(route *unstructured.Unstructured, delivery *AssetTLSDelivery) bool {
	data, _, _ := unstructured.NestedStringMap(route.Object, "data")
	annotations := route.GetAnnotations()
	upstream := "https://" + AssetServiceName + "." + route.GetNamespace() + ".svc.cluster.local:8443"
	if data[windowrouting.AssetUpstreamKey] != upstream {
		return false
	}
	if delivery.CertVersion != "" && annotations[AssetUpstreamVersionAnnotation] != hashBytes([]byte(upstream+"|"+delivery.CertVersion)) {
		return false
	}
	if delivery.CAVersion != "" && annotations[AssetCAVersionAnnotation] != delivery.CAVersion {
		return false
	}
	return annotations[AssetIngressConfigVersionAnnotation] != ""
}

func routeMatchesPrevious(route *unstructured.Unstructured, previous RouteSnapshot) bool {
	if previous.State != "present" {
		return false
	}
	if previous.UID != "" && string(route.GetUID()) != previous.UID {
		return false
	}
	if previous.ResourceVersion != "" && route.GetResourceVersion() != previous.ResourceVersion {
		return false
	}
	data, _, _ := unstructured.NestedStringMap(route.Object, "data")
	for key, want := range previous.Data {
		if data[key] != want {
			return false
		}
	}
	annotations := route.GetAnnotations()
	for key, want := range previous.Annotations {
		if annotations[key] != want {
			return false
		}
	}
	return true
}

func restorePreviousRoute(ctx context.Context, client dynamic.Interface, store *StateStore, namespace string, route *unstructured.Unstructured) error {
	previous := store.Operation.TLSDelivery.PreviousRoute
	resource := client.Resource(stateConfigMapGVR).Namespace(namespace)
	if previous.State == "absent" {
		if routeHasOwnedFields(route) {
			uid := types.UID(route.GetUID())
			if isCreatedRoute(store, string(route.GetUID())) {
				if err := resource.Delete(ctx, WindowRoutingConfigMap, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
					return fmt.Errorf("delete candidate routing document: %w", err)
				}
				if _, err := resource.Get(ctx, WindowRoutingConfigMap, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
					return errors.New("InstallIdentityResidual: candidate routing document survived deletion")
				}
				return nil
			}
			updated := route.DeepCopy()
			data, _, _ := unstructured.NestedStringMap(updated.Object, "data")
			for _, key := range []string{windowrouting.AssetUpstreamKey, windowrouting.AssetUpstreamCAKey, windowrouting.IngressClassNameKey, windowrouting.IngressProfilesKey} {
				delete(data, key)
			}
			if len(data) == 0 {
				updated.Object["data"] = map[string]any{}
			} else {
				updated.Object["data"] = stringMapToAny(data)
			}
			annotations := updated.GetAnnotations()
			for _, key := range []string{AssetUpstreamVersionAnnotation, AssetCAVersionAnnotation, AssetIngressConfigVersionAnnotation} {
				delete(annotations, key)
			}
			updated.SetAnnotations(annotations)
			if err := casUpdateRoute(ctx, resource, updated, route.GetResourceVersion()); err != nil {
				return err
			}
			return nil
		}
		return nil
	}
	if previous.State != "present" {
		return errors.New("InstallIdentityResidual: previous route state is neither absent nor present")
	}
	if previous.UID != "" && string(route.GetUID()) != previous.UID {
		return errors.New("InstallIdentityResidual: routing document UID changed during interrupted delivery")
	}
	if previous.NonOwnedDigest != "" && nonOwnedRouteDigest(route) != previous.NonOwnedDigest {
		return errors.New("InstallIdentityResidual: routing document non-owned keys changed during interrupted delivery")
	}
	updated := route.DeepCopy()
	data, _, _ := unstructured.NestedStringMap(updated.Object, "data")
	for _, key := range []string{windowrouting.AssetUpstreamKey, windowrouting.AssetUpstreamCAKey, windowrouting.IngressClassNameKey, windowrouting.IngressProfilesKey} {
		delete(data, key)
	}
	for key, value := range previous.Data {
		data[key] = value
	}
	updated.Object["data"] = stringMapToAny(data)
	annotations := updated.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	for _, key := range []string{AssetUpstreamVersionAnnotation, AssetCAVersionAnnotation, AssetIngressConfigVersionAnnotation} {
		delete(annotations, key)
	}
	for key, value := range previous.Annotations {
		annotations[key] = value
	}
	updated.SetAnnotations(annotations)
	if err := casUpdateRoute(ctx, resource, updated, route.GetResourceVersion()); err != nil {
		return err
	}
	return nil
}

func nonOwnedRouteDigest(route *unstructured.Unstructured) string {
	data, _, _ := unstructured.NestedStringMap(route.Object, "data")
	nonOwned := map[string]string{}
	for key, value := range data {
		if key != windowrouting.AssetUpstreamKey && key != windowrouting.AssetUpstreamCAKey && key != windowrouting.IngressClassNameKey && key != windowrouting.IngressProfilesKey {
			nonOwned[key] = value
		}
	}
	raw, _ := json.Marshal(nonOwned)
	return hashBytes(raw)
}

func casUpdateRoute(ctx context.Context, resource dynamic.ResourceInterface, updated *unstructured.Unstructured, resourceVersion string) error {
	updated.SetResourceVersion(resourceVersion)
	if _, err := resource.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("restore previous routing document: %w", err)
	}
	return nil
}

func routeHasOwnedFields(route *unstructured.Unstructured) bool {
	data, _, _ := unstructured.NestedStringMap(route.Object, "data")
	for _, key := range []string{windowrouting.AssetUpstreamKey, windowrouting.AssetUpstreamCAKey, windowrouting.IngressClassNameKey, windowrouting.IngressProfilesKey} {
		if _, ok := data[key]; ok {
			return true
		}
	}
	annotations := route.GetAnnotations()
	for _, key := range []string{AssetUpstreamVersionAnnotation, AssetCAVersionAnnotation, AssetIngressConfigVersionAnnotation} {
		if _, ok := annotations[key]; ok {
			return true
		}
	}
	return false
}

func isCreatedRoute(store *StateStore, uid string) bool {
	for _, entry := range store.Operation.CreatedObjects {
		if entry.Kind == "ConfigMap" && entry.Name == WindowRoutingConfigMap && entry.UID == uid {
			return true
		}
	}
	return false
}

func stringMapToAny(values map[string]string) map[string]any {
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func rollbackInitialOperation(ctx context.Context, client dynamic.Interface, store *StateStore, result *RecoverResult) error {
	entries := store.Operation.CreatedObjects
	for index := len(entries) - 1; index >= 0; index-- {
		entry := entries[index]
		if entry.Kind == "Namespace" {
			continue
		}
		if entry.UID == "" {
			gvr, err := gvrForLedger(entry)
			if err != nil {
				return err
			}
			resource := client.Resource(gvr)
			var writable dynamic.ResourceInterface = resource
			if entry.Namespace != "" {
				writable = resource.Namespace(entry.Namespace)
			}
			if _, err := writable.Get(ctx, entry.Name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
				continue
			} else if err != nil {
				return fmt.Errorf("read pre-registered %s %s: %w", entry.Kind, entry.Name, err)
			}
			return fmt.Errorf("InstallIdentityResidual: %s/%s/%s has no verified UID and the live object's ownership cannot be proven", entry.Kind, entry.Namespace, entry.Name)
		}
		gvr, err := gvrForLedger(entry)
		if err != nil {
			return err
		}
		if err := deleteLedgerObject(ctx, client, gvr, entry.Namespace, entry.Name, entry.UID); err != nil {
			return err
		}
		result.Actions = append(result.Actions, "deleted "+entry.Kind+" "+entry.Name)
	}
	for index := len(entries) - 1; index >= 0; index-- {
		entry := entries[index]
		if entry.Kind != "Namespace" {
			continue
		}
		if entry.UID == "" {
			live, err := client.Resource(namespaceGVR).Get(ctx, entry.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read installation namespace %s during rollback: %w", entry.Name, err)
			}
			return fmt.Errorf("InstallIdentityResidual: installation namespace %s has no verified UID (live UID %s); refusing to adopt it from an annotation", entry.Name, live.GetUID())
		}
		if err := deleteLedgerObject(ctx, client, namespaceGVR, "", entry.Name, entry.UID); err != nil {
			return err
		}
		result.Actions = append(result.Actions, "deleted Namespace "+entry.Name)
	}
	return nil
}

func gvrForLedger(entry LedgerObject) (schema.GroupVersionResource, error) {
	version := entry.APIVersion
	group := ""
	if parts := strings.SplitN(version, "/", 2); len(parts) == 2 {
		group, version = parts[0], parts[1]
	}
	switch entry.Kind {
	case "Namespace":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "namespaces"}, nil
	case "CustomResourceDefinition":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "customresourcedefinitions"}, nil
	case "ConfigMap":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "configmaps"}, nil
	case "Secret":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "secrets"}, nil
	case "Service":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "services"}, nil
	case "ServiceAccount":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "serviceaccounts"}, nil
	case "Deployment":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "deployments"}, nil
	case "DaemonSet":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "daemonsets"}, nil
	case "StatefulSet":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "statefulsets"}, nil
	case "Job":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "jobs"}, nil
	case "Role":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "roles"}, nil
	case "RoleBinding":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "rolebindings"}, nil
	case "ClusterRole":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "clusterroles"}, nil
	case "ClusterRoleBinding":
		return schema.GroupVersionResource{Group: group, Version: version, Resource: "clusterrolebindings"}, nil
	default:
		return schema.GroupVersionResource{}, fmt.Errorf("InstallIdentityResidual: unsupported rollback kind %s", entry.Kind)
	}
}

func deleteLedgerObject(ctx context.Context, client dynamic.Interface, gvr schema.GroupVersionResource, namespace, name, uid string) error {
	resource := client.Resource(gvr)
	var writable dynamic.ResourceInterface = resource
	if namespace != "" {
		writable = resource.Namespace(namespace)
	}
	live, err := writable.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s %s during rollback: %w", gvr.Resource, name, err)
	}
	if string(live.GetUID()) != uid {
		return fmt.Errorf("InstallIdentityResidual: %s %s UID %s does not match recorded UID %s", gvr.Resource, name, live.GetUID(), uid)
	}
	uidValue := types.UID(uid)
	if err := writable.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uidValue}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s %s during rollback: %w", gvr.Resource, name, err)
	}
	if _, err := writable.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		if err == nil {
			return fmt.Errorf("InstallIdentityResidual: %s %s still present after rollback delete", gvr.Resource, name)
		}
		return fmt.Errorf("verify %s %s rollback: %w", gvr.Resource, name, err)
	}
	return nil
}

var _ = time.Second
