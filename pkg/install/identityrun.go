package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"
)

var (
	namespaceGVR      = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	stateConfigMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

func (i *Installer) stateRoot() (string, error) {
	if i.config.StateRoot != "" {
		if !filepath.IsAbs(i.config.StateRoot) {
			return "", errors.New("InstallIdentityResidual: state root must be absolute")
		}
		return i.config.StateRoot, nil
	}
	return ResolveStateRoot()
}

func findInstallationState(root, namespace string) (*StateStore, error) {
	entries, err := os.ReadDir(filepath.Join(root, "installations"))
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
		path := filepath.Join(root, "installations", entry.Name(), "plan.json")
		var plan StatePlan
		if err := readJSONFile(path, &plan); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("InstallIdentityResidual: read state plan %s: %w", path, err)
		}
		if plan.D.Namespace != namespace {
			continue
		}
		store := &StateStore{Root: root, InstallationUID: entry.Name(), OperationID: plan.OperationID}
		if err := store.load(); err != nil {
			return nil, err
		}
		// A rolled-back initial installation no longer owns D; a later clean
		// installation starts a new installation identity.
		if store.Operation.State == "rolled_back" {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("InstallIdentityResidual: multiple state plans address namespace %q", namespace)
		}
		found = store
	}
	return found, nil
}

func (i *Installer) prepareExistingIdentity(ctx context.Context, existing *StateStore) error {
	dynamicClient := i.config.Dynamic
	identityPlan := existing.Plan
	planned := identityPlan
	if planned.InstallationUID == "" || planned.D.Namespace != i.plan.Namespace {
		return errors.New("InstallIdentityResidual: state plan does not match the installation namespace")
	}
	namespace, err := dynamicClient.Resource(namespaceGVR).Get(ctx, planned.D.Namespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: read installation namespace %s: %w", planned.D.Namespace, err)
	}
	annotation := namespace.GetAnnotations()[InstallationUIDAnnotation]
	if annotation != planned.InstallationUID || string(namespace.GetUID()) != planned.D.NamespaceUID {
		return errors.New("InstallIdentityResidual: installation namespace identity does not match the state plan")
	}
	record, err := dynamicClient.Resource(stateConfigMapGVR).Namespace(planned.D.Namespace).Get(ctx, InstallationRecordName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: read installation record: %w", err)
	}
	parsed, err := parseInstallationRecord(unstructuredToConfigMap(record))
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: %w", err)
	}
	if string(record.GetUID()) != planned.D.InstallationRecordUID || parsed.InstallationUID != planned.InstallationUID || parsed.NamespaceUID != planned.D.NamespaceUID || parsed.NamespaceName != planned.D.Namespace {
		return errors.New("InstallIdentityResidual: installation record content does not match the state plan")
	}
	operationID := uuid.NewString()
	store := newStateStore(existing.Root, planned.InstallationUID, operationID)
	continuation := planned.InstallMode == "initial" && !planned.D.Preexisting && existing.Operation.State == "failed"
	store.Plan = planned
	store.Plan.OperationID = operationID
	if continuation {
		store.Plan.D.Preexisting = false
		store.Plan.InstallMode = "initial"
	} else {
		store.Plan.D.Preexisting = true
		store.Plan.InstallMode = "upgrade"
	}
	store.hasPlan = true
	store.Operation = OperationRecord{DPreexisting: store.Plan.D.Preexisting, DIdentity: DIdentity{
		Namespace: planned.D.Namespace, NamespaceUID: planned.D.NamespaceUID,
		InstallationAnnotation: planned.InstallationUID, InstallationRecordUID: planned.D.InstallationRecordUID,
		RecordContent: parsedRecordContent(record),
	}}
	if err := store.writePlanAndOperation(PhaseDIdentityPrepare); err != nil {
		return err
	}
	// The fence is already verified, so the new operation starts committed.
	store.Plan.Phase = PhaseDIdentityCommitted
	if err := store.writePlanAndOperation(PhaseDIdentityCommitted); err != nil {
		return err
	}
	i.store = store
	i.identityPlan = &store.Plan
	i.discovery = planned.ClusterDiscovery
	return nil
}

func parsedRecordContent(record *unstructured.Unstructured) string {
	data, _, _ := unstructured.NestedStringMap(record.Object, "data")
	return data[InstallationRecordKey]
}

func unstructuredToConfigMap(object *unstructured.Unstructured) *corev1.ConfigMap {
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: object.GetName(), Namespace: object.GetNamespace(), UID: object.GetUID(), ResourceVersion: object.GetResourceVersion(),
	}}
	data, _, _ := unstructured.NestedStringMap(object.Object, "data")
	config.Data = data
	return config
}

func (i *Installer) initializeInitialIdentity(ctx context.Context) error {
	root, err := i.stateRoot()
	if err != nil {
		return err
	}
	installationUID := uuid.NewString()
	operationID := uuid.NewString()
	store := newStateStore(root, installationUID, operationID)
	store.Plan = StatePlan{
		SchemaVersion: stateSchemaVersion, InstallationUID: installationUID, OperationID: operationID,
		Phase: PhaseDIdentityPrepare, InstallMode: "initial",
		D:                StateD{Preexisting: false, Namespace: i.plan.Namespace},
		ClusterDiscovery: i.discovery, StateRoot: root,
	}
	if err := store.writePlanAndOperation(PhaseDIdentityPrepare); err != nil {
		return err
	}
	i.store = store
	i.identityPlan = &store.Plan
	dynamicClient := i.config.Dynamic
	namespace, err := dynamicClient.Resource(namespaceGVR).Get(ctx, i.plan.Namespace, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{
				"name":        i.plan.Namespace,
				"labels":      map[string]any{markers.ManagedBy: write.ManagedByValue},
				"annotations": map[string]any{InstallationUIDAnnotation: installationUID},
			},
		}}
		created, createErr := i.createLedgerObject(ctx, i.config.Dynamic, namespaceGVR, object)
		if createErr != nil {
			return createErr
		}
		uid := string(created.GetUID())
		if uid == "" {
			return errors.New("InstallIdentityResidual: installation namespace create returned no UID")
		}
		store.Plan.D.NamespaceUID = uid
		i.created = append(i.created, createdObject{gvr: namespaceGVR, name: i.plan.Namespace, uid: uid, isNamespace: true})
		store.Operation.DIdentity = DIdentity{Namespace: i.plan.Namespace, NamespaceUID: uid, InstallationAnnotation: installationUID}
		if err := store.writePlanAndOperation(PhaseDNamespaceCreated); err != nil {
			return err
		}
	case err != nil:
		return fmt.Errorf("read installation namespace %s: %w", i.plan.Namespace, err)
	default:
		if namespace.GetAnnotations()[InstallationUIDAnnotation] != installationUID {
			return fmt.Errorf("InstallIdentityResidual: namespace %s exists without this installation's UID annotation", i.plan.Namespace)
		}
		store.Plan.D.NamespaceUID = string(namespace.GetUID())
		if err := store.writePlanAndOperation(PhaseDNamespaceCreated); err != nil {
			return err
		}
	}
	recordObject := installationRecordObject(i.plan.Namespace, store.Plan.D.NamespaceUID, InstallationRecord{
		SchemaVersion: stateSchemaVersion, InstallationUID: installationUID,
		NamespaceName: i.plan.Namespace, NamespaceUID: store.Plan.D.NamespaceUID,
	})
	record, err := dynamicClient.Resource(stateConfigMapGVR).Namespace(i.plan.Namespace).Get(ctx, InstallationRecordName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		created, createErr := i.createLedgerObject(ctx, i.config.Dynamic, stateConfigMapGVR, recordObject)
		if createErr != nil {
			return createErr
		}
		uid := string(created.GetUID())
		if uid == "" {
			return errors.New("InstallIdentityResidual: installation record create returned no UID")
		}
		i.created = append(i.created, createdObject{gvr: stateConfigMapGVR, namespace: i.plan.Namespace, name: InstallationRecordName, uid: uid})
		store.Plan.D.InstallationRecordUID = uid
		store.Operation.DIdentity.InstallationRecordUID = uid
		store.Operation.DIdentity.RecordContent = parsedRecordContent(created)
	case err != nil:
		return fmt.Errorf("read installation record: %w", err)
	default:
		parsed, parseErr := parseInstallationRecord(unstructuredToConfigMap(record))
		if parseErr != nil {
			return fmt.Errorf("InstallIdentityResidual: %w", parseErr)
		}
		if parsed.InstallationUID != installationUID || parsed.NamespaceUID != store.Plan.D.NamespaceUID {
			return errors.New("InstallIdentityResidual: existing installation record does not match the namespace identity")
		}
		store.Plan.D.InstallationRecordUID = string(record.GetUID())
		store.Operation.DIdentity.RecordContent = parsedRecordContent(record)
	}
	if err := store.writePlanAndOperation(PhaseDIdentityCommitted); err != nil {
		return err
	}
	return nil
}

func (i *Installer) checkExistingFence(ctx context.Context, existing *StateStore) error {
	plan := existing.Plan
	namespace, err := i.config.Dynamic.Resource(namespaceGVR).Get(ctx, plan.D.Namespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: read installation namespace %s: %w", plan.D.Namespace, err)
	}
	if namespace.GetAnnotations()[InstallationUIDAnnotation] != plan.InstallationUID || string(namespace.GetUID()) != plan.D.NamespaceUID {
		return errors.New("InstallIdentityResidual: installation namespace identity does not match the state plan")
	}
	record, err := i.config.Dynamic.Resource(stateConfigMapGVR).Namespace(plan.D.Namespace).Get(ctx, InstallationRecordName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: read installation record: %w", err)
	}
	parsed, err := parseInstallationRecord(unstructuredToConfigMap(record))
	if err != nil {
		return fmt.Errorf("InstallIdentityResidual: %w", err)
	}
	if string(record.GetUID()) != plan.D.InstallationRecordUID || parsed.InstallationUID != plan.InstallationUID || parsed.NamespaceUID != plan.D.NamespaceUID || parsed.NamespaceName != plan.D.Namespace {
		return errors.New("InstallIdentityResidual: installation record content does not match the state plan")
	}
	return nil
}

func (i *Installer) finishOperationState(runErr, rollbackErr error) error {
	if i.store == nil {
		return nil
	}
	state := "failed"
	switch {
	case runErr == nil:
		state = "committed"
	case i.store.hasUnverifiedObjects():
		state = "residual"
	case rollbackErr == nil && i.store.Plan.InstallMode == "initial" && !i.store.Plan.D.Preexisting && !i.retainedLedgerAfterFailure():
		state = "rolled_back"
	case rollbackErr != nil:
		state = "residual"
	}
	if err := i.store.setOperationState(state); err != nil {
		return fmt.Errorf("persist operation state %s: %w", state, err)
	}
	return nil
}

func (s *StateStore) hasUnverifiedObjects() bool {
	for _, entry := range s.Operation.CreatedObjects {
		if entry.UID == "" || !entry.Verified {
			return true
		}
	}
	return false
}

func (i *Installer) retainedLedgerAfterFailure() bool {
	return i.plan.Mode != ModeExternal && approvalLedgerRetainedOnStop(i.stopped)
}

func (i *Installer) createLedgerObject(ctx context.Context, client dynamic.Interface, gvr schema.GroupVersionResource, object *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if i.store != nil {
		if err := i.store.preregisterCreate(LedgerObject{
			APIVersion: object.GetAPIVersion(), Kind: object.GetKind(), Namespace: object.GetNamespace(), Name: object.GetName(),
		}); err != nil {
			return nil, err
		}
	}
	created, err := i.createDynamic(ctx, client, gvr, object)
	if err != nil {
		return nil, err
	}
	uid := string(created.GetUID())
	if uid == "" {
		return nil, fmt.Errorf("InstallIdentityResidual: %s %s/%s create returned no UID", object.GetKind(), object.GetNamespace(), object.GetName())
	}
	if i.store != nil {
		if err := i.store.recordCreateUID(object.GetKind(), object.GetNamespace(), object.GetName(), uid); err != nil {
			return nil, err
		}
	}
	return created, nil
}
