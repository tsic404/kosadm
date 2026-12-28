package install

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/tsic404/kosd/pkg/approval"
	"github.com/tsic404/kosd/pkg/controllerbackend"
)

//go:embed capability_index.json
var embeddedCapabilityIndex []byte

const (
	// CapabilitySharedClassDelete is the capability key in the embedded index.
	CapabilitySharedClassDelete = "shared-class-delete-approvals/v1"

	ApprovalStateLegacyUninitialized = "legacy-uninitialized"
	ApprovalStateReady               = "ready"
	ApprovalStateInvalid             = "invalid"

	ControllerSupported   = "supported"
	ControllerUnsupported = "unsupported"
	ControllerUnknown     = "unknown"

	// PlatformUpgradeImage* are the stable ADM-C-72 codes for the explicit
	// target image of a platform upgrade.
	PlatformUpgradeImageRequired       = "PlatformUpgradeImageRequired"
	PlatformUpgradeImageInvalid        = "PlatformUpgradeImageInvalid"
	PlatformUpgradeImageDigestRequired = "PlatformUpgradeImageDigestRequired"

	// CapabilityIndexUnavailable is the ADM-C-73 code for an embedded index
	// that is missing or does not parse completely.
	CapabilityIndexUnavailable = "CapabilityIndexUnavailable"
)

// SharedClassDeleteApprovalsStatus is the fixed installation approval object
// returned by status (ADM-C-71).
type SharedClassDeleteApprovalsStatus struct {
	State                 string                `json:"state"`
	ControllerImageDigest string                `json:"controllerImageDigest"`
	ControllerSupport     string                `json:"controllerSupport"`
	LastAcceptedRevision  *string               `json:"lastAcceptedRevision"`
	Entries               []approval.Entry      `json:"entries"`
	ApprovalDiagnostics   []approval.Diagnostic `json:"approvalDiagnostics"`
}

// InstallationStatus is the top-level installation object in status JSON.
type InstallationStatus struct {
	SharedClassDeleteApprovals SharedClassDeleteApprovalsStatus `json:"sharedClassDeleteApprovals"`
}

// StatusDocument is the top-level JSON document status --output json writes.
type StatusDocument struct {
	Installation InstallationStatus `json:"installation"`
}

// CapabilityIndex is the parsed embedded control-plane capability index.
type CapabilityIndex struct {
	valid     bool
	values    map[string]bool
	conflicts map[string]bool
	counts    map[string]int
}

// ParseCapabilityIndex parses one UTF-8 JSON capability index. A malformed
// index yields an index whose every lookup is unknown.
func ParseCapabilityIndex(data []byte) CapabilityIndex {
	index := CapabilityIndex{values: map[string]bool{}, conflicts: map[string]bool{}, counts: map[string]int{}}
	if !utf8.Valid(data) {
		return index
	}
	var raw []map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return index
	}
	for _, record := range raw {
		if record == nil {
			return CapabilityIndex{values: map[string]bool{}, conflicts: map[string]bool{}, counts: map[string]int{}}
		}
		digest, ok := record["digest"].(string)
		if !ok || !validDigestText(digest) {
			return CapabilityIndex{values: map[string]bool{}, conflicts: map[string]bool{}, counts: map[string]int{}}
		}
		value, ok := record[CapabilitySharedClassDelete].(bool)
		if !ok {
			return CapabilityIndex{values: map[string]bool{}, conflicts: map[string]bool{}, counts: map[string]int{}}
		}
		index.counts[digest]++
		if existing, seen := index.values[digest]; seen {
			if existing != value {
				index.conflicts[digest] = true
			}
		} else {
			index.values[digest] = value
		}
	}
	index.valid = true
	return index
}

// EmbeddedCapabilityIndex parses the read-only index embedded in kosadm.
func EmbeddedCapabilityIndex() CapabilityIndex {
	return ParseCapabilityIndex(embeddedCapabilityIndex)
}

// EmbeddedCapabilityIndexDocument returns the raw embedded index bytes when
// they parse as a complete ADM-C-71 capability index (ADM-C-73). The caller
// gets a copy so the embedded constant cannot be changed in place.
func EmbeddedCapabilityIndexDocument() ([]byte, error) {
	if len(embeddedCapabilityIndex) == 0 || !EmbeddedCapabilityIndex().Valid() {
		return nil, fmt.Errorf("the embedded capability index is missing or unparseable")
	}
	document := make([]byte, len(embeddedCapabilityIndex))
	copy(document, embeddedCapabilityIndex)
	return document, nil
}

// Valid reports whether the document parsed as a complete capability index.
func (i CapabilityIndex) Valid() bool {
	return i.valid
}

// RecordCount returns how many records name digest. Formal pair verification
// requires exactly one true record for the target digest (ADM-C-74).
func (i CapabilityIndex) RecordCount(digest string) int {
	return i.counts[digest]
}

// Support returns supported, unsupported or unknown for one digest.
func (i CapabilityIndex) Support(digest string) string {
	if !i.valid || digest == "" || i.conflicts[digest] {
		return ControllerUnknown
	}
	value, ok := i.values[digest]
	if !ok {
		return ControllerUnknown
	}
	if value {
		return ControllerSupported
	}
	return ControllerUnsupported
}

// DeploymentImageDigest extracts the fixed control-plane container's digest
// from the Deployment pod template (ADM-C-71).
func DeploymentImageDigest(deployment *appsv1.Deployment) string {
	if deployment == nil {
		return ""
	}
	matches := make([]string, 0, 1)
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == ControlPlaneName {
			matches = append(matches, container.Image)
		}
	}
	if len(matches) != 1 {
		return ""
	}
	return ImageReferenceDigest(matches[0])
}

// ImageReferenceDigest returns sha256:<hex> when ref is a valid Docker or
// OCI image reference pinned by digest (ADM-C-71). A malformed name, tag or
// registry followed by a valid digest suffix still yields no digest.
func ImageReferenceDigest(ref string) string {
	if kind, digest := ClassifyImageReference(ref); kind == ImageReferencePinned {
		return digest
	}
	return ""
}

// ImageReferenceKind is the ADM-C-72 classification of one image reference.
type ImageReferenceKind int

const (
	// ImageReferenceInvalid is a reference the distribution reference grammar
	// refuses, including an unpinned digest or multiple @ separators.
	ImageReferenceInvalid ImageReferenceKind = iota
	// ImageReferenceUnpinned is a syntactically valid repository or tag
	// reference that carries no digest.
	ImageReferenceUnpinned
	// ImageReferencePinned is a valid reference carrying @sha256:<64 lowercase
	// hexadecimal digits>; its digest is independent of any tag.
	ImageReferencePinned
)

// ClassifyImageReference validates ref as a container image reference and
// reports whether it is pinned by a sha256 digest (ADM-C-72). A valid tag may
// accompany the digest, but it never yields a digest on its own.
func ClassifyImageReference(ref string) (ImageReferenceKind, string) {
	if strings.Count(ref, "@") > 1 {
		return ImageReferenceInvalid, ""
	}
	name := ref
	digest := ""
	hasDigest := false
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		name = ref[:at]
		digest = ref[at+1:]
		hasDigest = true
	}
	if !validImageName(name) {
		return ImageReferenceInvalid, ""
	}
	if !hasDigest {
		return ImageReferenceUnpinned, ""
	}
	if !validDigestText(digest) {
		return ImageReferenceInvalid, ""
	}
	return ImageReferencePinned, digest
}

// UpgradeTargetImageDigest returns the digest of the unique control-plane
// container in the Deployment the plan renders, which is the template the
// upgrade commits. The running Deployment's digest is read only for status
// (ADM-C-71, ADM-C-72).
func UpgradeTargetImageDigest(plan Plan) string {
	rendered := controlPlaneDeployment(plan, nil)
	deployment := &appsv1.Deployment{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(rendered.Object, deployment); err != nil {
		return ""
	}
	return DeploymentImageDigest(deployment)
}

// validImageName checks the full reference before the digest suffix. It follows
// the distribution reference grammar: an optional registry, lowercase path
// components, and an optional tag on the final component.
func validImageName(name string) bool {
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return false
	}
	remainder := name
	if slash := strings.IndexByte(name, '/'); slash >= 0 {
		first := name[:slash]
		if isRegistryComponent(first) {
			if !validRegistryComponent(first) {
				return false
			}
			remainder = name[slash+1:]
		}
	}
	if colon := strings.LastIndexByte(remainder, ':'); colon >= 0 {
		if strings.Contains(remainder[colon+1:], "/") || !validImageTag(remainder[colon+1:]) {
			return false
		}
		// Distribution's repository-name limit applies to the path after the
		// registry and excludes the tag, either of which may push a valid
		// reference past it.
		remainder = remainder[:colon]
	}
	if len(remainder) > 255 {
		return false
	}
	if remainder == "" {
		return false
	}
	for _, component := range strings.Split(remainder, "/") {
		if !validImagePathComponent(component) {
			return false
		}
	}
	return true
}

func isRegistryComponent(component string) bool {
	return component == "localhost" || strings.ContainsAny(component, ".:")
}

func validRegistryComponent(component string) bool {
	host := component
	if strings.HasPrefix(component, "[") {
		end := strings.IndexByte(component, ']')
		if end < 0 {
			return false
		}
		host = component[1:end]
		rest := component[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || !validPort(rest[1:]) {
				return false
			}
		}
		return validIPv6(host)
	}
	if strings.Count(component, ":") > 1 {
		return false
	}
	if colon := strings.LastIndexByte(component, ':'); colon >= 0 {
		if !validPort(component[colon+1:]) {
			return false
		}
		host = component[:colon]
	}
	return validHostname(host)
}

func validHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for index := 0; index < len(label); index++ {
			character := label[index]
			alnum := (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9')
			if alnum {
				continue
			}
			if character != '-' || index == 0 || index == len(label)-1 {
				return false
			}
		}
	}
	return true
}

func validIPv6(host string) bool {
	if host == "" || strings.ContainsAny(host, " \t\r\n") {
		return false
	}
	address, err := netip.ParseAddr(host)
	if err != nil || !address.Is6() || address.Zone() != "" {
		return false
	}
	return true
}

func validPort(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	value := 0
	for index := 0; index < len(port); index++ {
		if port[index] < '0' || port[index] > '9' {
			return false
		}
		value = value*10 + int(port[index]-'0')
	}
	return value >= 1 && value <= 65535
}

func validImageTag(tag string) bool {
	if tag == "" || len(tag) > 128 {
		return false
	}
	for index := 0; index < len(tag); index++ {
		character := tag[index]
		alnum := (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9')
		if alnum || character == '_' {
			continue
		}
		if (character == '.' || character == '-') && index > 0 {
			continue
		}
		return false
	}
	return true
}

func validImagePathComponent(component string) bool {
	if component == "" {
		return false
	}
	index := 0
	for index < len(component) {
		if index == 0 || component[index-1] == '.' || component[index-1] == '_' || component[index-1] == '-' {
			character := component[index]
			if character < 'a' || character > 'z' {
				if character < '0' || character > '9' {
					return false
				}
			}
			index++
			continue
		}
		character := component[index]
		if (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') {
			index++
			continue
		}
		switch character {
		case '.':
			index++
		case '_':
			index++
			if index < len(component) && component[index] == '_' {
				index++
			}
		case '-':
			for index < len(component) && component[index] == '-' {
				index++
			}
		default:
			return false
		}
		if index >= len(component) || component[index] == '.' || component[index] == '_' || component[index] == '-' {
			return false
		}
	}
	return true
}

func validDigestText(digest string) bool {
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		return false
	}
	for _, r := range digest[len("sha256:"):] {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

type approvalObservation struct {
	ControllerPresent     bool
	ControllerImageDigest string
	ControllerSupport     string
	RegistrationPresent   bool
	RegistrationData      map[string]string
	Ledger                *approval.Ledger
	LedgerPresent         bool
	LedgerCorrupt         bool
	Status                SharedClassDeleteApprovalsStatus
}

func readApprovalObservation(ctx context.Context, kube kubernetes.Interface, client dynamic.Interface, namespace string, index CapabilityIndex, upgrade bool) (approvalObservation, error) {
	observation := approvalObservation{}
	if namespace == "" {
		namespace = DefaultNamespace
	}
	deployment, err := kube.AppsV1().Deployments(namespace).Get(ctx, ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return observation, fmt.Errorf("read deployment %s: %w", ControlPlaneName, err)
		}
	} else {
		observation.ControllerPresent = true
		observation.ControllerImageDigest = DeploymentImageDigest(deployment)
		observation.ControllerSupport = index.Support(observation.ControllerImageDigest)
	}
	object, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace(namespace).Get(ctx, controllerbackend.ControllerRuntimeConfigMap, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			if upgrade || observation.ControllerPresent {
				return observation, fmt.Errorf("read run registration %s: %w", controllerbackend.ControllerRuntimeConfigMap, err)
			}
		} else {
			return observation, fmt.Errorf("read run registration %s: %w", controllerbackend.ControllerRuntimeConfigMap, err)
		}
	} else {
		observation.RegistrationPresent = true
		data, found, err := unstructured.NestedStringMap(object.Object, "data")
		if err != nil {
			return observation, fmt.Errorf("decode run registration %s: %w", controllerbackend.ControllerRuntimeConfigMap, err)
		}
		if found {
			observation.RegistrationData = data
		} else {
			observation.RegistrationData = map[string]string{}
		}
	}
	ledger, present, ledgerErr := approval.ParseLedger(observation.RegistrationData)
	observation.Ledger = ledger
	observation.LedgerPresent = present && ledgerErr == nil
	observation.LedgerCorrupt = ledgerErr != nil
	if ledgerErr != nil {
		observation.LedgerPresent = present
	}
	status, err := evaluateApprovalStatus(observation)
	if err != nil {
		return observation, err
	}
	observation.Status = status
	return observation, nil
}

func evaluateApprovalStatus(observation approvalObservation) (SharedClassDeleteApprovalsStatus, error) {
	status := SharedClassDeleteApprovalsStatus{
		ControllerImageDigest: observation.ControllerImageDigest,
		ControllerSupport:     observation.ControllerSupport,
		Entries:               []approval.Entry{},
		ApprovalDiagnostics:   []approval.Diagnostic{},
	}
	if status.ControllerSupport == "" {
		status.ControllerSupport = ControllerUnknown
	}
	if !observation.ControllerPresent {
		status.ControllerImageDigest = ""
		status.ControllerSupport = ControllerUnknown
	}
	invalid := func() SharedClassDeleteApprovalsStatus {
		status.State = ApprovalStateInvalid
		status.LastAcceptedRevision = nil
		status.Entries = []approval.Entry{}
		status.ApprovalDiagnostics = []approval.Diagnostic{}
		return status
	}
	if observation.LedgerCorrupt {
		return invalid(), nil
	}
	if !observation.ControllerPresent {
		switch {
		case !observation.LedgerPresent:
			status.State = ApprovalStateLegacyUninitialized
			zero := "0"
			status.LastAcceptedRevision = &zero
			return status, nil
		default:
			return readyApprovalStatus(status, observation)
		}
	}
	if observation.ControllerImageDigest == "" || observation.ControllerSupport == ControllerUnknown {
		return invalid(), nil
	}
	if observation.ControllerSupport == ControllerUnsupported && !observation.LedgerPresent {
		status.State = ApprovalStateLegacyUninitialized
		zero := "0"
		status.LastAcceptedRevision = &zero
		return status, nil
	}
	if !observation.LedgerPresent {
		return invalid(), nil
	}
	return readyApprovalStatus(status, observation)
}

func readyApprovalStatus(status SharedClassDeleteApprovalsStatus, observation approvalObservation) (SharedClassDeleteApprovalsStatus, error) {
	diagnostics := []approval.Diagnostic{}
	if raw, ok := observation.RegistrationData[approval.DiagnosticsKey]; ok && raw != "" {
		if err := json.Unmarshal([]byte(raw), &diagnostics); err != nil {
			status.State = ApprovalStateInvalid
			status.LastAcceptedRevision = nil
			status.Entries = []approval.Entry{}
			status.ApprovalDiagnostics = []approval.Diagnostic{}
			return status, nil
		}
	}
	if diagnostics == nil {
		diagnostics = []approval.Diagnostic{}
	}
	status.State = ApprovalStateReady
	revision := observation.Ledger.LastAcceptedRevision
	status.LastAcceptedRevision = &revision
	status.Entries = approval.CanonicalEntries(observation.Ledger.Entries)
	if status.Entries == nil {
		status.Entries = []approval.Entry{}
	}
	status.ApprovalDiagnostics = diagnostics
	return status, nil
}

// ReadInstallationStatus computes the installation approval object from live
// read-only clients.
func ReadInstallationStatus(ctx context.Context, kube kubernetes.Interface, client dynamic.Interface, namespace string, index CapabilityIndex) (SharedClassDeleteApprovalsStatus, error) {
	observation, err := readApprovalObservation(ctx, kube, client, namespace, index, false)
	if err != nil {
		return SharedClassDeleteApprovalsStatus{}, err
	}
	return observation.Status, nil
}

// PreflightSharedClassDeleteApprovals performs the ADM-C-71 read-only preflight
// and returns the plan carrying the canonical startup argument and any initial
// ledger work.
func PreflightSharedClassDeleteApprovals(ctx context.Context, kube kubernetes.Interface, client dynamic.Interface, plan Plan, explicit bool, filePath string, upgrade bool, index CapabilityIndex) (Plan, SharedClassDeleteApprovalsStatus, error) {
	namespace := plan.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}
	if plan.Mode == ModeExternal {
		return preflightExternalApprovals(plan, namespace, explicit, filePath)
	}
	observation, err := readApprovalObservation(ctx, kube, client, namespace, index, upgrade)
	if err != nil {
		return plan, SharedClassDeleteApprovalsStatus{}, err
	}
	// ADM-C-71 scopes the invalid-state refusal to upgrade: an upgrade may not
	// proceed from an invalid ledger, while an install writes its own run
	// registration and an empty ledger.
	if upgrade && observation.Status.State == ApprovalStateInvalid {
		return plan, observation.Status, approval.CodeError(approval.CodeInvalid, "installation approval state is invalid; refusing installation before any write")
	}
	if upgrade && len(plan.Applications) == 0 {
		applications, err := installedApplications(ctx, kube, namespace)
		if err != nil {
			return plan, observation.Status, err
		}
		plan.Applications = applications
	}
	var entries []approval.Entry
	if explicit {
		data, err := os.ReadFile(filePath)
		if err != nil {
			return plan, observation.Status, approval.CodeError(approval.CodeUnreadable, err.Error())
		}
		entries, err = approval.ParseFile(data)
		if err != nil {
			return plan, observation.Status, approval.CodeError(approval.CodeInvalid, err.Error())
		}
	}
	hasLedger := observation.LedgerPresent && !observation.LedgerCorrupt && observation.Ledger != nil
	baseRevision := "0"
	if hasLedger {
		baseRevision = observation.Ledger.LastAcceptedRevision
	}
	argument := ""
	if explicit {
		revision, err := approval.NextRevision(baseRevision)
		if err != nil {
			return plan, observation.Status, approval.CodeError(approval.CodeInvalid, err.Error())
		}
		argument, err = approval.CanonicalInput(approval.Input{Revision: revision, Entries: entries})
		if err != nil {
			return plan, observation.Status, approval.CodeError(approval.CodeInvalid, err.Error())
		}
		if len(argument) > approval.MaxJSONBytes {
			return plan, observation.Status, approval.CodeError(approval.CodeInvalid, "canonical approval argument exceeds 65536 bytes")
		}
	} else if hasLedger && baseRevision != "0" {
		entries = approval.CanonicalEntries(observation.Ledger.Entries)
		argument, err = approval.CanonicalInput(approval.Input{Revision: baseRevision, Entries: entries})
		if err != nil {
			return plan, observation.Status, approval.CodeError(approval.CodeInvalid, err.Error())
		}
		if len(argument) > approval.MaxJSONBytes {
			return plan, observation.Status, approval.CodeError(approval.CodeInvalid, "canonical approval argument exceeds 65536 bytes")
		}
	}
	if len(entries) > 0 {
		if err := approval.ValidateNamespaceScope(entries, namespace, plan.Applications); err != nil {
			return plan, observation.Status, err
		}
	}
	if upgrade {
		switch index.Support(UpgradeTargetImageDigest(plan)) {
		case ControllerSupported:
		case ControllerUnknown:
			return plan, observation.Status, approval.CodeError(approval.CodeUnsupported, "cannot confirm the target control-plane image supports shared-class delete approvals")
		default:
			// A target the index marks unsupported cannot accept the parameter
			// even when this upgrade would omit it, so it never becomes a
			// legacy rollback path (ADM-C-71, ADM-C-72).
			return plan, observation.Status, approval.CodeError(approval.CodeUnsupported, "the target control-plane image does not declare support for shared-class delete approvals")
		}
	}
	plan.ApprovalArgument = argument
	plan.ApprovalLedgerInit = nil
	plan.ApprovalLedgerMigration = false
	switch {
	case !observation.RegistrationPresent:
		if !upgrade {
			plan.ApprovalLedgerInit = approval.InitialLedger()
		}
	case !hasLedger:
		plan.ApprovalLedgerMigration = true
	}
	return plan, observation.Status, nil
}

// preflightExternalApprovals keeps the external-control-plane form's existing
// behavior: it has no authorize-reads controller or run registration, so a
// non-empty list is refused after the same file, canonical-size and namespace
// checks while an omitted or empty list proceeds (ADM-C-71).
func preflightExternalApprovals(plan Plan, namespace string, explicit bool, filePath string) (Plan, SharedClassDeleteApprovalsStatus, error) {
	legacy := SharedClassDeleteApprovalsStatus{
		State: ApprovalStateLegacyUninitialized, ControllerSupport: ControllerUnknown,
		LastAcceptedRevision: stringPointer("0"),
		Entries:              []approval.Entry{}, ApprovalDiagnostics: []approval.Diagnostic{},
	}
	if !explicit {
		return plan, legacy, nil
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return plan, legacy, approval.CodeError(approval.CodeUnreadable, err.Error())
	}
	entries, err := approval.ParseFile(data)
	if err != nil {
		return plan, legacy, approval.CodeError(approval.CodeInvalid, err.Error())
	}
	argument, err := approval.CanonicalInput(approval.Input{Revision: "1", Entries: entries})
	if err != nil {
		return plan, legacy, approval.CodeError(approval.CodeInvalid, err.Error())
	}
	if len(argument) > approval.MaxJSONBytes {
		return plan, legacy, approval.CodeError(approval.CodeInvalid, "canonical approval argument exceeds 65536 bytes")
	}
	if len(entries) > 0 {
		if err := approval.ValidateNamespaceScope(entries, namespace, plan.Applications); err != nil {
			return plan, legacy, err
		}
		return plan, legacy, approval.CodeError(approval.CodeUnsupported, "the external-control-plane form does not support non-empty shared-class delete approvals")
	}
	return plan, legacy, nil
}

func stringPointer(value string) *string { return &value }

// installedApplications reads the application namespaces an installation
// declared from its authorize-reads workload, so an upgrade does not lose the
// installation scope ADM-C-71 validates approvals against.
func installedApplications(ctx context.Context, kube kubernetes.Interface, namespace string) ([]string, error) {
	deployment, err := kube.AppsV1().Deployments(namespace).Get(ctx, InstallerServiceAccount, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the installation controller %s: %w", InstallerServiceAccount, err)
	}
	seen := map[string]bool{}
	var applications []string
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name != InstallerServiceAccount {
			continue
		}
		for index := 0; index < len(container.Args); index++ {
			argument := container.Args[index]
			value := ""
			switch {
			case argument == "--application" || argument == "-application":
				if index+1 >= len(container.Args) {
					continue
				}
				index++
				value = container.Args[index]
			case strings.HasPrefix(argument, "--application="):
				value = strings.TrimPrefix(argument, "--application=")
			case strings.HasPrefix(argument, "-application="):
				value = strings.TrimPrefix(argument, "-application=")
			default:
				continue
			}
			if value == "" || value == namespace || seen[value] {
				continue
			}
			seen[value] = true
			applications = append(applications, value)
		}
	}
	sort.Strings(applications)
	return applications, nil
}

// InitializeApprovalLedger writes the revision 0 empty ledger into an existing
// run registration for an old release migration.
func InitializeApprovalLedger(ctx context.Context, client dynamic.Interface, namespace string) error {
	resource := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(namespace)
	object, err := resource.Get(ctx, controllerbackend.ControllerRuntimeConfigMap, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read run registration for approval ledger migration: %w", err)
	}
	data, _, err := unstructured.NestedStringMap(object.Object, "data")
	if err != nil {
		return fmt.Errorf("decode run registration for approval ledger migration: %w", err)
	}
	if data == nil {
		data = map[string]string{}
	}
	if _, present, ledgerErr := approval.ParseLedger(data); present {
		if ledgerErr != nil {
			return fmt.Errorf("refuse to overwrite an invalid approval ledger: %w", ledgerErr)
		}
		return nil
	}
	ledgerData, err := approval.LedgerData(*approval.InitialLedger())
	if err != nil {
		return err
	}
	for key, value := range ledgerData {
		data[key] = value
	}
	if _, ok := data[approval.DiagnosticsKey]; !ok {
		data[approval.DiagnosticsKey] = "[]"
	}
	if err := unstructured.SetNestedStringMap(object.Object, data, "data"); err != nil {
		return fmt.Errorf("encode run registration approval ledger: %w", err)
	}
	if _, err := resource.Update(ctx, object, metav1.UpdateOptions{}); err != nil {
		// An uncertain write must be read back instead of blindly retried.
		readBack, readErr := resource.Get(ctx, controllerbackend.ControllerRuntimeConfigMap, metav1.GetOptions{})
		if readErr == nil {
			readData, _, decodeErr := unstructured.NestedStringMap(readBack.Object, "data")
			if decodeErr == nil {
				if ledger, present, parseErr := approval.ParseLedger(readData); present && parseErr == nil && ledger.LastAcceptedRevision == "0" {
					return nil
				}
			}
		}
		return fmt.Errorf("initialize approval ledger: %w", err)
	}
	return nil
}

// StatusDocument returns the JSON document status --output json writes.
func (s Status) StatusDocument() StatusDocument {
	return StatusDocument{Installation: InstallationStatus{
		SharedClassDeleteApprovals: s.SharedClassDeleteApprovals,
	}}
}

// ApprovalArgumentFromPlan returns the canonical argument rendered for the
// controller workload; empty means the parameter is omitted.
func ApprovalArgumentFromPlan(plan Plan) string {
	return plan.ApprovalArgument
}
