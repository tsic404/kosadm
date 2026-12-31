package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"

	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"
)

const (
	InstallationUIDAnnotation = "kos.tsic.top/installation-uid"
	InstallationRecordName    = "kosadm-installation-record"
	InstallationRecordKey     = "record.json"
	CoreDNSNamespace          = "kube-system"
	CoreDNSConfigMap          = "coredns"
	CoreDNSField              = "Corefile"
	stateSchemaVersion        = 1
)

const (
	PhaseDIdentityPrepare            = "d_identity_prepare"
	PhaseDNamespaceCreated           = "d_namespace_created"
	PhaseDInstallationRecordCommited = "d_installation_record_committed"
	PhaseDIdentityCommitted          = "d_identity_committed"
)

// ClusterDiscovery is what installation read from the cluster DNS before it
// wrote a window or asset object (ADM-C-54).
type ClusterDiscovery struct {
	ConfigMap        ClusterDiscoveryObject `json:"configMap"`
	CoreFileKey      string                 `json:"coreFileKey"`
	ServiceDNSSuffix string                 `json:"serviceDnsSuffix"`
}

// ClusterDiscoveryObject records the raw object the discovery read.
type ClusterDiscoveryObject struct {
	Namespace       string `json:"namespace"`
	Name            string `json:"name"`
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
}

// DIdentity is the immutable fence of the installation namespace.
type DIdentity struct {
	Namespace              string `json:"namespace"`
	NamespaceUID           string `json:"namespaceUid"`
	InstallationAnnotation string `json:"installationUidAnnotation"`
	InstallationRecordUID  string `json:"installationRecordUid"`
	RecordContent          string `json:"recordContent"`
}

// InstallationRecord is the immutable ConfigMap payload in the installation namespace.
type InstallationRecord struct {
	SchemaVersion   int    `json:"schemaVersion"`
	InstallationUID string `json:"installationUid"`
	NamespaceName   string `json:"namespaceName"`
	NamespaceUID    string `json:"namespaceUid"`
}

// StatePlan is installations/<installation-uid>/plan.json.
type StatePlan struct {
	SchemaVersion    int              `json:"schemaVersion"`
	InstallationUID  string           `json:"installationUid"`
	OperationID      string           `json:"operationId"`
	Phase            string           `json:"phase"`
	InstallMode      string           `json:"installMode"`
	D                StateD           `json:"d"`
	ClusterDiscovery ClusterDiscovery `json:"clusterDiscovery"`
	StateRoot        string           `json:"stateRoot"`
	CommitSequence   int              `json:"commitSequence"`
	OperationDigest  string           `json:"operationDigest"`
}

// StateD is the installation namespace fence recorded in the plan.
type StateD struct {
	Preexisting               bool   `json:"preexisting"`
	Namespace                 string `json:"namespace"`
	NamespaceUID              string `json:"namespaceUid"`
	InstallationRecordUID     string `json:"installationRecordUid"`
	NamespaceEpochObservation string `json:"namespaceEpochObservation"`
}

// OperationRecord is installations/<installation-uid>/operations/<operation-id>.json.
type OperationRecord struct {
	SchemaVersion    int              `json:"schemaVersion"`
	OperationID      string           `json:"operationId"`
	InstallationUID  string           `json:"installationUid"`
	Phase            string           `json:"phase"`
	State            string           `json:"state"`
	InstallMode      string           `json:"installMode"`
	DPreexisting     bool             `json:"dPreexisting"`
	StateRoot        string           `json:"stateRoot"`
	PlanPath         string           `json:"planPath"`
	OperationPath    string           `json:"operationPath"`
	DName            string           `json:"dName"`
	ClusterDiscovery ClusterDiscovery `json:"clusterDiscovery"`
	DIdentity        DIdentity        `json:"dIdentity"`
	RBAC             OperationRBAC    `json:"rbac"`
	TLSDelivery      AssetTLSDelivery `json:"tlsDelivery"`
	CreatedObjects   []LedgerObject   `json:"createdObjects"`
	CommitSequence   int              `json:"commitSequence"`
	PrevDigest       string           `json:"prevDigest"`
	OperationDigest  string           `json:"operationDigest"`
}

// OperationRBAC records the operation-scoped origin grant (KOSD-C-115).
type OperationRBAC struct {
	Name            string `json:"name"`
	UID             string `json:"uid"`
	OperatorSubject string `json:"operatorSubject"`
	Phase           string `json:"phase"`
}

// LedgerObject is one pre-registered create intent in the operation WAL.
type LedgerObject struct {
	APIVersion         string `json:"apiVersion"`
	Kind               string `json:"kind"`
	Namespace          string `json:"namespace"`
	Name               string `json:"name"`
	UID                string `json:"uid"`
	CreatedByOperation string `json:"createdByOperation"`
	CreatedAt          string `json:"createdAt"`
	CreateIntent       string `json:"createIntent"`
	Verified           bool   `json:"uidVerified"`
}

// ResolveStateRoot returns the durable state directory ADM-C-54 requires.
func ResolveStateRoot() (string, error) {
	if value := os.Getenv("XDG_STATE_HOME"); value != "" && filepath.IsAbs(value) {
		return filepath.Join(value, "kosadm"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("cannot resolve the kosadm state root: HOME is unset")
	}
	return filepath.Join(home, ".local", "state", "kosadm"), nil
}

// StateStore owns the plan and operation WAL under the absolute state root.
type StateStore struct {
	Root            string
	InstallationUID string
	OperationID     string
	Plan            StatePlan
	Operation       OperationRecord
	hasPlan         bool
	hasOperation    bool
}

func newStateStore(root, installationUID, operationID string) *StateStore {
	return &StateStore{Root: root, InstallationUID: installationUID, OperationID: operationID}
}

func (s *StateStore) planPath() string {
	return filepath.Join(s.Root, "installations", s.InstallationUID, "plan.json")
}

func (s *StateStore) operationPath() string {
	return filepath.Join(s.Root, "installations", s.InstallationUID, "operations", s.OperationID+".json")
}

func readJSONFile(path string, target any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

func writeJSONFile(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, err := temp.Write(raw); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (o OperationRecord) digest() string {
	copy := o
	copy.OperationDigest = ""
	raw, _ := json.Marshal(copy)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// load reads and verifies the plan and operation pair for recovery or resume.
func (s *StateStore) load() error {
	if err := readJSONFile(s.planPath(), &s.Plan); err != nil {
		if os.IsNotExist(err) {
			// ADM-C-54 writes the first d_identity_prepare operation WAL before
			// the plan, so a planless WAL is a legal interruption while the
			// plan does not exist yet. Anything else without a plan is residual.
			if opErr := readJSONFile(s.operationPath(), &s.Operation); opErr != nil {
				if os.IsNotExist(opErr) {
					return nil
				}
				return fmt.Errorf("read operation WAL: %w", opErr)
			}
			s.hasOperation = true
			return s.validatePlanlessOperation()
		}
		return fmt.Errorf("read state plan: %w", err)
	}
	s.hasPlan = true
	if s.Plan.SchemaVersion != stateSchemaVersion || s.Plan.InstallationUID != s.InstallationUID || s.Plan.StateRoot != s.Root {
		return errors.New("InstallIdentityResidual: state plan identity does not match the state root")
	}
	if s.Plan.OperationID == "" {
		return errors.New("InstallIdentityResidual: state plan has no operation id")
	}
	opPath := filepath.Join(s.Root, "installations", s.InstallationUID, "operations", s.Plan.OperationID+".json")
	if err := readJSONFile(opPath, &s.Operation); err != nil {
		if os.IsNotExist(err) {
			return errors.New("InstallIdentityResidual: state plan references a missing operation")
		}
		return fmt.Errorf("read operation WAL: %w", err)
	}
	s.hasOperation = true
	if s.Operation.SchemaVersion != stateSchemaVersion || s.Operation.OperationID != s.Plan.OperationID || s.Operation.InstallationUID != s.InstallationUID || s.Operation.PlanPath != s.planPath() || s.Operation.OperationPath != opPath {
		return errors.New("InstallIdentityResidual: operation WAL does not match the state plan")
	}
	if s.Operation.OperationDigest == "" || s.Operation.digest() != s.Operation.OperationDigest {
		return errors.New("InstallIdentityResidual: operation WAL digest does not match its contents")
	}
	if s.Operation.Phase != s.Plan.Phase && phaseRank(s.Operation.Phase) < phaseRank(s.Plan.Phase) {
		return errors.New("InstallIdentityResidual: operation WAL phase is older than the state plan")
	}
	if s.Operation.InstallMode != s.Plan.InstallMode || s.Operation.DPreexisting != s.Plan.D.Preexisting {
		return errors.New("InstallIdentityResidual: operation WAL does not match the plan install mode")
	}
	delta := s.Operation.CommitSequence - s.Plan.CommitSequence
	if delta < 0 || delta > 1 {
		return errors.New("InstallIdentityResidual: plan and operation commit sequence diverge")
	}
	if delta == 0 {
		if s.Plan.OperationDigest != s.Operation.OperationDigest {
			return errors.New("InstallIdentityResidual: state plan digest does not match the operation WAL")
		}
		if s.Operation.Phase != s.Plan.Phase {
			return errors.New("InstallIdentityResidual: state plan and operation WAL phases differ at one commit sequence")
		}
	} else if s.Plan.OperationDigest != s.Operation.PrevDigest {
		return errors.New("InstallIdentityResidual: operation WAL is ahead but its previous digest does not match the plan")
	}
	return nil
}

func phaseRank(phase string) int {
	switch phase {
	case PhaseDIdentityPrepare:
		return 1
	case PhaseDNamespaceCreated:
		return 2
	case PhaseDInstallationRecordCommited:
		return 3
	case PhaseDIdentityCommitted:
		return 4
	default:
		return 0
	}
}

func (s *StateStore) validatePlanlessOperation() error {
	operation := &s.Operation
	if operation.SchemaVersion != stateSchemaVersion || operation.OperationID != s.OperationID || operation.InstallationUID != s.InstallationUID || operation.StateRoot != s.Root || operation.PlanPath != s.planPath() || operation.OperationPath != s.operationPath() {
		return errors.New("InstallIdentityResidual: operation WAL does not match its state root, installation and paths")
	}
	if operation.OperationDigest == "" || operation.digest() != operation.OperationDigest {
		return errors.New("InstallIdentityResidual: operation WAL digest does not match its contents")
	}
	if operation.CommitSequence != 1 || operation.PrevDigest != "" {
		return errors.New("InstallIdentityResidual: operation WAL without a state plan is not the first commit")
	}
	if operation.Phase != PhaseDIdentityPrepare || operation.DName == "" || operation.InstallMode == "" {
		return errors.New("InstallIdentityResidual: operation WAL without a state plan is not an initial d_identity_prepare record")
	}
	if operation.State != "" && operation.State != "running" && operation.State != "interrupted" && operation.State != "failed" {
		return errors.New("InstallIdentityResidual: operation WAL without a state plan carries an invalid state")
	}
	return nil
}

// pending reports whether the operation WAL holds a commit the plan does not
// carry yet (ADM-C-54 one-sided WAL).
func (s *StateStore) pending() bool {
	if s.hasOperation && !s.hasPlan {
		return true
	}
	return s.hasPlan && s.hasOperation && s.Operation.CommitSequence > s.Plan.CommitSequence
}

// syncPlanFromOperation commits a legal one-sided operation WAL into the plan
// after the caller verified the phase's cluster evidence (ADM-C-54).
func (s *StateStore) syncPlanFromOperation(phase string) error {
	if !s.hasOperation {
		return errors.New("InstallIdentityResidual: cannot rebuild a state plan without an operation WAL")
	}
	if phase == "" {
		phase = s.Operation.Phase
	}
	s.Plan.SchemaVersion = stateSchemaVersion
	s.Plan.InstallationUID = s.InstallationUID
	s.Plan.OperationID = s.Operation.OperationID
	s.Plan.Phase = phase
	s.Plan.InstallMode = s.Operation.InstallMode
	s.Plan.D.Preexisting = s.Operation.DPreexisting
	s.Plan.D.Namespace = s.Operation.DName
	if s.Operation.DIdentity.NamespaceUID != "" {
		s.Plan.D.NamespaceUID = s.Operation.DIdentity.NamespaceUID
	}
	if s.Operation.DIdentity.InstallationRecordUID != "" {
		s.Plan.D.InstallationRecordUID = s.Operation.DIdentity.InstallationRecordUID
	}
	s.Plan.ClusterDiscovery = s.Operation.ClusterDiscovery
	s.Plan.StateRoot = s.Root
	s.Plan.CommitSequence = s.Operation.CommitSequence
	s.Plan.OperationDigest = s.Operation.OperationDigest
	if err := writeJSONFile(s.planPath(), &s.Plan); err != nil {
		return fmt.Errorf("write state plan: %w", err)
	}
	s.hasPlan = true
	return nil
}

// writeOperationThenPlan writes one commit to the operation WAL first and then
// to the plan, each by temp file + fsync + rename. Both files share the same
// commitSequence and operationDigest (ADM-C-54).
func (s *StateStore) writeOperationThenPlan() error {
	if s.hasPlan && s.hasOperation && s.Operation.CommitSequence > s.Plan.CommitSequence {
		return errors.New("InstallIdentityResidual: operation WAL is ahead of the state plan; settle the pending commit before continuing")
	}
	next := s.Plan.CommitSequence
	if s.hasOperation && s.Operation.CommitSequence > next {
		next = s.Operation.CommitSequence
	}
	next++
	s.Operation.SchemaVersion = stateSchemaVersion
	s.Operation.OperationID = s.OperationID
	s.Operation.InstallationUID = s.InstallationUID
	s.Operation.StateRoot = s.Root
	s.Operation.PlanPath = s.planPath()
	s.Operation.OperationPath = s.operationPath()
	if s.Operation.State == "" {
		s.Operation.State = "running"
	}
	s.Operation.CommitSequence = next
	s.Operation.PrevDigest = s.Plan.OperationDigest
	s.Operation.OperationDigest = s.Operation.digest()
	if err := writeJSONFile(s.operationPath(), s.Operation); err != nil {
		return fmt.Errorf("write operation WAL: %w", err)
	}
	s.hasOperation = true
	s.Plan.SchemaVersion = stateSchemaVersion
	s.Plan.InstallationUID = s.InstallationUID
	s.Plan.OperationID = s.OperationID
	s.Plan.Phase = s.Operation.Phase
	s.Plan.StateRoot = s.Root
	s.Plan.CommitSequence = next
	s.Plan.OperationDigest = s.Operation.OperationDigest
	if err := writeJSONFile(s.planPath(), s.Plan); err != nil {
		return fmt.Errorf("write state plan: %w", err)
	}
	s.hasPlan = true
	return nil
}

// writePlanAndOperation commits the operation WAL first and then the plan, each
// by temp file + fsync + rename (ADM-C-54).
func (s *StateStore) writePlanAndOperation(phase string) error {
	s.Operation.SchemaVersion = stateSchemaVersion
	s.Operation.OperationID = s.OperationID
	s.Operation.InstallationUID = s.InstallationUID
	s.Operation.Phase = phase
	s.Operation.State = "running"
	s.Operation.InstallMode = s.Plan.InstallMode
	s.Operation.DPreexisting = s.Plan.D.Preexisting
	s.Operation.StateRoot = s.Root
	s.Operation.PlanPath = s.planPath()
	s.Operation.OperationPath = s.operationPath()
	s.Operation.DName = s.Plan.D.Namespace
	s.Operation.ClusterDiscovery = s.Plan.ClusterDiscovery
	s.Operation.DIdentity.Namespace = s.Plan.D.Namespace
	s.Operation.DIdentity.NamespaceUID = s.Plan.D.NamespaceUID
	s.Operation.DIdentity.InstallationAnnotation = s.Plan.InstallationUID
	s.Operation.DIdentity.InstallationRecordUID = s.Plan.D.InstallationRecordUID
	return s.writeOperationThenPlan()
}

func (s *StateStore) setOperationState(state string) error {
	s.Operation.State = state
	return s.writeOperationThenPlan()
}

func (s *StateStore) persistOperation() error {
	return s.writeOperationThenPlan()
}

// preregisterCreate writes a create intent before the API call (ADM-C-54).
func (s *StateStore) preregisterCreate(obj LedgerObject) error {
	obj.CreatedByOperation = s.OperationID
	obj.CreateIntent = obj.Kind + "/" + obj.Namespace + "/" + obj.Name
	if obj.CreatedAt == "" {
		obj.CreatedAt = nowRFC3339()
	}
	s.Operation.CreatedObjects = append(s.Operation.CreatedObjects, obj)
	return s.writeOperationThenPlan()
}

// recordCreateUID records the UID read back by the exact registered name.
func (s *StateStore) recordCreateUID(kind, namespace, name, uid string) error {
	for index := len(s.Operation.CreatedObjects) - 1; index >= 0; index-- {
		entry := &s.Operation.CreatedObjects[index]
		if entry.Kind == kind && entry.Namespace == namespace && entry.Name == name {
			entry.UID = uid
			entry.Verified = uid != ""
			return s.writeOperationThenPlan()
		}
	}
	return nil
}

// dropCreate removes a pre-registered intent whose API create reported that
// the object already exists, so a repeated install does not leave a false
// unverified ledger row.
func (s *StateStore) dropCreate(kind, namespace, name string) error {
	entries := s.Operation.CreatedObjects[:0]
	for _, entry := range s.Operation.CreatedObjects {
		if entry.Kind == kind && entry.Namespace == namespace && entry.Name == name && !entry.Verified {
			continue
		}
		entries = append(entries, entry)
	}
	s.Operation.CreatedObjects = entries
	return s.writeOperationThenPlan()
}

// parseCoreDNS discovers the unique kubernetes <suffix> from the Corefile.
func parseCoreDNS(corefile string) (string, error) {
	seen := map[string]int{}
	for _, raw := range strings.Split(corefile, "\n") {
		line := raw
		if hash := strings.Index(line, "#"); hash >= 0 {
			line = line[:hash]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "kubernetes" {
			continue
		}
		suffix := strings.TrimSuffix(fields[1], ".")
		seen[suffix]++
	}
	if len(seen) == 0 {
		return "", errors.New("kube-system/coredns Corefile declares no kubernetes server block")
	}
	if len(seen) > 1 {
		return "", errors.New("kube-system/coredns Corefile declares more than one kubernetes service-dns suffix")
	}
	for suffix, count := range seen {
		if count > 1 {
			return "", errors.New("kube-system/coredns Corefile declares the kubernetes service-dns suffix more than once")
		}
		if suffix != "cluster.local" {
			return "", fmt.Errorf("cluster DNS suffix %q is not supported; installation requires cluster.local", suffix)
		}
		return suffix, nil
	}
	return "", errors.New("kube-system/coredns Corefile has no unique kubernetes service-dns suffix")
}

func discoverClusterDNS(ctx context.Context, kube kubernetes.Interface) (ClusterDiscovery, error) {
	config, err := kube.CoreV1().ConfigMaps(CoreDNSNamespace).Get(ctx, CoreDNSConfigMap, metav1.GetOptions{})
	if err != nil {
		return ClusterDiscovery{}, fmt.Errorf("read %s/%s for cluster DNS discovery: %w", CoreDNSNamespace, CoreDNSConfigMap, err)
	}
	corefile, found := config.Data[CoreDNSField]
	if !found || strings.TrimSpace(corefile) == "" {
		return ClusterDiscovery{}, fmt.Errorf("%s/%s has no %s field", CoreDNSNamespace, CoreDNSConfigMap, CoreDNSField)
	}
	suffix, err := parseCoreDNS(corefile)
	if err != nil {
		return ClusterDiscovery{}, err
	}
	return ClusterDiscovery{
		ConfigMap:        ClusterDiscoveryObject{Namespace: CoreDNSNamespace, Name: CoreDNSConfigMap, UID: string(config.UID), ResourceVersion: config.ResourceVersion},
		CoreFileKey:      CoreDNSField,
		ServiceDNSSuffix: suffix,
	}, nil
}

// operatorPreflight checks the local operator's permissions without writing.
func operatorPreflight(ctx context.Context, kube kubernetes.Interface, namespace string) error {
	checks := []struct {
		verb, resource, subresource, name string
	}{
		{"get", "configmaps", "", "coredns"},
		{"create", "namespaces", "", ""}, {"get", "namespaces", "", ""}, {"delete", "namespaces", "", ""},
		{"get", "configmaps", "", ""}, {"create", "configmaps", "", ""}, {"update", "configmaps", "", ""}, {"patch", "configmaps", "", ""},
		{"get", "secrets", "", ""}, {"create", "secrets", "", ""}, {"update", "secrets", "", ""},
		{"get", "serviceaccounts", "", ""}, {"create", "serviceaccounts", "", ""}, {"delete", "serviceaccounts", "", ""},
		{"get", "roles", "", ""}, {"create", "roles", "", ""}, {"delete", "roles", "", ""},
		{"get", "rolebindings", "", ""}, {"create", "rolebindings", "", ""}, {"delete", "rolebindings", "", ""},
		{"get", "events", "", ""},
	}
	for _, check := range checks {
		review := &authv1.SelfSubjectAccessReview{
			Spec: authv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authv1.ResourceAttributes{
				Namespace: namespace, Verb: check.verb, Resource: check.resource, Subresource: check.subresource, Name: check.name,
			}},
		}
		if check.resource == "configmaps" && check.name == "coredns" {
			review.Spec.ResourceAttributes.Namespace = CoreDNSNamespace
		}
		decision, err := kube.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("operator RBAC preflight %s %s/%s: %w", check.verb, check.resource, namespace, err)
		}
		if !decision.Status.Allowed {
			return fmt.Errorf("operator lacks permission %s %s/%s; installation writes nothing", check.verb, check.resource, namespace)
		}
	}
	return nil
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

// InstallationUID reads the immutable annotation on the installation namespace.
func readInstallationFence(ctx context.Context, kube kubernetes.Interface, namespace string) (DIdentity, error) {
	object, err := kube.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if err != nil {
		return DIdentity{}, err
	}
	identity := DIdentity{Namespace: namespace, NamespaceUID: string(object.UID), InstallationAnnotation: object.Annotations[InstallationUIDAnnotation]}
	return identity, nil
}

func installationRecordObject(namespace, uid string, record InstallationRecord) *unstructured.Unstructured {
	raw, _ := json.Marshal(record)
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"immutable": true,
		"metadata": map[string]any{
			"name": InstallationRecordName, "namespace": namespace,
			"labels": map[string]any{markers.ManagedBy: write.ManagedByValue},
		},
		"data": map[string]any{InstallationRecordKey: string(raw)},
	}}
}

func parseInstallationRecord(config *corev1.ConfigMap) (InstallationRecord, error) {
	if config == nil {
		return InstallationRecord{}, errors.New("installation record is absent")
	}
	raw, found := config.Data[InstallationRecordKey]
	if !found || len(config.Data) != 1 {
		return InstallationRecord{}, errors.New("installation record has an unexpected data shape")
	}
	var record InstallationRecord
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return InstallationRecord{}, fmt.Errorf("decode installation record: %w", err)
	}
	if record.SchemaVersion != 1 || record.InstallationUID == "" || record.NamespaceName == "" || record.NamespaceUID == "" {
		return InstallationRecord{}, errors.New("installation record is incomplete")
	}
	return record, nil
}
