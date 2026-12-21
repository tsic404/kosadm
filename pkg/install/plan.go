package install

import (
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/approval"
)

// Names the installation writes. The control-plane workload and its service
// share one name so an operator reads the same name in the namespace and in the
// rendered manifest (C-54).
const (
	// DefaultNamespace is the namespace an installation creates for itself. An
	// application's declared namespace is never created by installation (C-54).
	DefaultNamespace = api.SystemNamespace
	// InstallerServiceAccount is the identity the install and uninstall run as.
	InstallerServiceAccount = "kos-installer"
	// ControlPlaneServiceAccount is the identity the control plane runs as.
	ControlPlaneServiceAccount = "kos-control-plane"
	// NodeAgentName is the per-node agent's workload, service account and role.
	// One instance runs per node and writes only that node's device fact (C-54).
	NodeAgentName = "kos-node"
	// NodeAgentServiceAccount is the identity the node agent runs as.
	NodeAgentServiceAccount = "kos-node"
	// WriteExecutorName is the extension executor's workload and service.
	WriteExecutorName = "kos-extension-writer"
	// WriteExecutorServiceAccount is the executor's identity: the only one the
	// installation binds the dedicated extension write grants to (ADR-048).
	WriteExecutorServiceAccount = "kos-extension-writer"
	// WriteExecutorPort is where the executor accepts one write inside the
	// cluster.
	WriteExecutorPort = 9444
	// DefaultImage is the control-plane image an installation plan that names
	// none renders. It is pinned rather than floating, so an installation is
	// reproducible. A platform upgrade names its target image by digest.
	DefaultImage = "ghcr.io/tsic404/kos-control-plane:v0.1.0"
	// DefaultNodeAgentImage is the node-agent image a plan that names none
	// renders. It is pinned for the same reason as DefaultImage.
	DefaultNodeAgentImage = "ghcr.io/tsic404/kos-node:v0.1.0"
	// SingleNodeNotice is the availability an installation promises on one
	// node: no high availability and no automatic migration (C-54, F13).
	SingleNodeNotice = "单节点安装是退化形态：控制面为单副本，节点故障后工作负载不会自动迁移，不承诺高可用。"
	// ManagedCredentialSecret is the secret the external form writes into the
	// control-plane cluster: the credential to the managed cluster (C-14 keeps
	// credentials on the control-plane side).
	ManagedCredentialSecret = "kos-managed-cluster"
	// ManagedCredentialKey is the key inside that secret holding the kubeconfig.
	ManagedCredentialKey = "kubeconfig"
	// ManagedCredentialExpiryKey is the key holding when the token stops
	// authenticating, so a control plane degrades with a readable reason before
	// it loses the managed cluster (C-14).
	ManagedCredentialExpiryKey = "expiration"
	// DefaultAddress is where an external-form control plane answers on its own
	// host; the first-Owner claim is served from there (C-68).
	DefaultAddress = "http://127.0.0.1:8080"
	// PackageDirectory is where the control plane reads extension package files
	// (C-17). An operator delivers a package by dropping the artifact in this
	// directory; the component's spec.package.reference is its path below it.
	PackageDirectory = "/var/lib/kosd/packages"
	// PackageVolume is the workload volume that carries that directory.
	PackageVolume = "packages"
	// DatabaseVolume is the workload volume that carries the control-plane
	// database the installation seeds.
	DatabaseVolume = "database"
	// StateDirectory is where a claim-backed control plane keeps the database
	// the running workload serves (KOSD-C-56, KOSD-C-61). Installation renders
	// no claim delivery; the names below describe the shape an upgrade has to
	// recognize so it never rebuilds that database as a host file.
	StateDirectory = "/var/lib/kosd/data"
	// DatabasePath is the control-plane database inside StateDirectory.
	DatabasePath = StateDirectory + "/kos.db"
	// DataVolume is the workload volume that carries StateDirectory.
	DataVolume = "data"
	// DataClaimName is the claim backing DataVolume.
	DataClaimName = "kos-control-plane-data"
	// AuditDirectory is where the API server audit log is mounted read-only;
	// the control plane reads it to answer audit-backed reads.
	AuditDirectory = "/var/log/kubernetes/audit"
	// AuditVolume is the workload volume that carries AuditDirectory.
	AuditVolume = "audit"
	// AuditLogPath is the audit log file inside AuditDirectory.
	AuditLogPath = AuditDirectory + "/audit.log"
	// TokenTableDirectory is where the control plane publishes the
	// data-plane token table. It must be mounted writable: the process creates
	// the table on first start, and an unwritable path stops app sessions.
	TokenTableDirectory = "/var/lib/kos/app-tokens"
	// TokenTableVolume is the workload volume that carries that directory.
	TokenTableVolume = "app-tokens"

	// DefaultBackupRoot is the host directory an installation reserves for
	// backups: the backup worker reaches the volume data it copies under it
	// and a policy that names no target writes its runs there (KOSD-C-41,
	// KOSD-C-42).
	DefaultBackupRoot = "/var/lib/kosd/backup"
	// BackupVolume is the workload volume that carries that directory.
	BackupVolume = "backup"
	// TerminalExecutorKubernetes is the executor every installation renders:
	// ADR-043 puts Pod session execution on the control plane, and the kernel
	// leaves every session unavailable without it.
	TerminalExecutorKubernetes = "kubernetes"
	// ReferenceAdmissionAddress is where the control plane serves reference
	// admission beside the API.
	ReferenceAdmissionAddress = ":9443"
	// ReferenceAdmissionPort is the port the webhook service exposes.
	ReferenceAdmissionPort = 9443
	// ControlPlaneGroup is the group the control-plane image runs as. The
	// token directory is handed to the workload's account before it starts.
	ControlPlaneGroup int64 = 65532
)

// Mode is an installation form (C-54).
type Mode string

const (
	// ModeExisting installs into a cluster that already runs.
	ModeExisting Mode = "existing-cluster"
	// ModeBootstrap brings the run kernel up on bare hosts first.
	ModeBootstrap Mode = "bootstrap"
	// ModeExternal runs the control plane outside the cluster it reconciles:
	// the managed cluster keeps the object definitions and the identity the
	// control plane acts as, and the control-plane cluster keeps the workload.
	ModeExternal Mode = "external-control-plane"
)

// ManagedEndpoint is the managed cluster as a control plane elsewhere reaches
// it (C-54 external form).
type ManagedEndpoint struct {
	// Server is the managed cluster's API server address.
	Server string
	// Authority is the PEM bundle a client verifies that server with.
	Authority []byte
}

// DatabaseIdentity is the local account that owns an installation's
// control-plane database. The workload runs as it, because a mounted database
// file is writable only by the identity that owns it.
type DatabaseIdentity struct {
	// UID is the numeric owner of the database file.
	UID int64
	// GID is the numeric group of the database file.
	GID int64
}

// DatabaseDelivery is where an installation's control-plane database lives and
// which local account owns it. The install process writes the first Owner into
// the file; the rendered workload mounts that file and serves it, so the
// credential the installation prints signs in against the accounts it wrote
// (C-54, C-63).
type DatabaseDelivery struct {
	// Path is the absolute path of the database file, with every symbolic link
	// resolved. The workload mounts the file's directory at the path it was
	// written, so both processes reach one file.
	Path string
	// Node is the node whose filesystem holds Path. A hostPath volume reads only
	// the node the workload runs on, so the workload is pinned to this node;
	// without the pin a two-node cluster can place it where the file is not.
	Node string
	// Owner is the account that owns the file.
	Owner DatabaseIdentity
	// Claim names the PersistentVolumeClaim that serves Path. A non-empty
	// claim means the database lives in cluster storage, not on one node's
	// filesystem, so Node is empty and no host directory carries the file.
	Claim string
}

// Plan is one installation. It is data: rendering and the install run both
// read it and neither mutates it.
type Plan struct {
	// Mode is the installation form.
	Mode Mode
	// Namespace is where the installation keeps its own objects; empty selects
	// DefaultNamespace.
	Namespace string
	// Owner is the login name of the first Owner the install creates (C-54,
	// C-63).
	Owner string
	// Nodes is the declared node count of a bootstrap install; the existing
	// form declares none.
	Nodes int
	// Applications are the namespaces the applications to install declare.
	// Installation verifies each exists and never creates one (C-54).
	Applications []string
	// ExtensionGroups are the API groups the installed components' object
	// classes declare. The control plane gets get/list/watch on them so the
	// kernel can deliver extension objects (KOSD-C-79); the installation is
	// the only writer of that cluster-scoped grant (KOSD-C-04).
	ExtensionGroups []string
	// Image is the control-plane image; empty selects DefaultImage.
	Image string
	// NodeAgentImage is the node-agent image; empty selects
	// DefaultNodeAgentImage.
	NodeAgentImage string
	// BackupImage is the digest-pinned image the backup component's schedule
	// job runs (KOSD-C-41). Empty leaves the kernel's default of none, which
	// blocks every policy; a reference without its digest is refused.
	BackupImage string
	// BackupRoot is the host directory the backup worker reaches volume data
	// under and writes its runs to; empty selects DefaultBackupRoot.
	BackupRoot string
	// Managed is how the control plane reaches the managed cluster; the
	// external form requires it and the other forms leave it empty.
	Managed ManagedEndpoint
	// Address is where the control plane answers on its own host; empty selects
	// DefaultAddress. The external form prints it with the claim instruction
	// (C-68).
	Address string
	// Database is the control-plane database the installation seeded: the file
	// the install process opened and the control plane serves (C-54, C-63).
	// Rendering mounts its directory into the workload and points the process
	// at it, so the credential the installation prints signs in against the
	// database it wrote. Nil renders no delivery, which leaves the workload on
	// the image's own database.
	Database *DatabaseDelivery
	// ApprovalArgument is the canonical -shared-class-delete-approvals value
	// rendered onto authorize-reads; empty omits the parameter (ADM-C-71).
	ApprovalArgument string
	// ApprovalLedgerInit, when non-nil, initializes the pre-created run
	// registration with this ledger during a clean install.
	ApprovalLedgerInit *approval.Ledger
	// ApprovalLedgerMigration asks an upgrade to write the revision 0 empty
	// ledger into the existing run registration of an old release.
	ApprovalLedgerMigration bool
}

// Normalize fills the defaults and refuses a plan the install cannot honour.
func (p Plan) Normalize() (Plan, error) {
	switch p.Mode {
	case ModeExisting, ModeBootstrap, ModeExternal:
	default:
		return Plan{}, fmt.Errorf("install mode %q is not an installation form", p.Mode)
	}
	if p.Namespace == "" {
		p.Namespace = DefaultNamespace
	}
	if problems := validation.IsDNS1123Label(p.Namespace); len(problems) > 0 {
		return Plan{}, fmt.Errorf("namespace %q is not a DNS label: %s", p.Namespace, problems[0])
	}
	if strings.TrimSpace(p.Owner) == "" {
		return Plan{}, fmt.Errorf("installation names no first Owner")
	}
	if p.Mode == ModeBootstrap && p.Nodes < 1 {
		return Plan{}, fmt.Errorf("bootstrap install declares %d nodes; it must declare at least one", p.Nodes)
	}
	if p.Mode == ModeExisting && p.Nodes != 0 {
		return Plan{}, fmt.Errorf("the existing-cluster form declares no nodes, got %d", p.Nodes)
	}
	if p.Mode == ModeExternal {
		if p.Nodes != 0 {
			return Plan{}, fmt.Errorf("the external-control-plane form declares no nodes, got %d", p.Nodes)
		}
		if strings.TrimSpace(p.Managed.Server) == "" {
			return Plan{}, fmt.Errorf("the external-control-plane form needs the managed cluster's address")
		}
		// The credential the control plane gets must verify the managed
		// cluster; without a certificate authority it cannot, and the
		// installation would report success over a connection that fails at
		// the first request (C-54).
		if len(p.Managed.Authority) == 0 {
			return Plan{}, fmt.Errorf("the external-control-plane form needs the managed cluster's certificate authority")
		}
		if p.Address == "" {
			p.Address = DefaultAddress
		}
	}
	if p.Image == "" {
		p.Image = DefaultImage
	}
	if p.NodeAgentImage == "" {
		p.NodeAgentImage = DefaultNodeAgentImage
	}
	if p.BackupRoot == "" {
		p.BackupRoot = DefaultBackupRoot
	}
	if err := validateBackupRoot(p); err != nil {
		return Plan{}, err
	}
	if p.BackupImage != "" {
		if err := validateBackupImage(p.BackupImage); err != nil {
			return Plan{}, err
		}
	}
	if p.Database != nil {
		if p.Database.Path == "" {
			return Plan{}, fmt.Errorf("the database delivery names no file")
		}
		if !filepath.IsAbs(p.Database.Path) {
			return Plan{}, fmt.Errorf("control-plane database %q must be an absolute path: the workload mounts it by the same path it was written", p.Database.Path)
		}
		if filepath.Dir(p.Database.Path) == p.Database.Path {
			return Plan{}, fmt.Errorf("control-plane database %q names no file", p.Database.Path)
		}
		if p.Database.Path == PackageDirectory || strings.HasPrefix(p.Database.Path, PackageDirectory+"/") {
			return Plan{}, fmt.Errorf("control-plane database %q is inside %s: the workload mounts that directory read-only for packages, so the database would not be writable", p.Database.Path, PackageDirectory)
		}
		// A hostPath is the node's own directory. When the operator names the
		// node, the workload is pinned to it by name; the delivery may also name
		// none, which keeps the command usable on a single node where the pin
		// is unnecessary.
		if p.Database.Node != "" && len(validation.IsDNS1123Subdomain(p.Database.Node)) > 0 {
			problems := validation.IsDNS1123Subdomain(p.Database.Node)
			return Plan{}, fmt.Errorf("control-plane node %q is not a node name: %s", p.Database.Node, problems[0])
		}
	}
	seen := map[string]bool{}
	applications := make([]string, 0, len(p.Applications))
	for _, namespace := range p.Applications {
		if problems := validation.IsDNS1123Label(namespace); len(problems) > 0 {
			return Plan{}, fmt.Errorf("declared namespace %q is not a DNS label: %s", namespace, problems[0])
		}
		if namespace == p.Namespace {
			return Plan{}, fmt.Errorf("the installation namespace is not an application namespace")
		}
		if seen[namespace] {
			continue
		}
		seen[namespace] = true
		applications = append(applications, namespace)
	}
	sort.Strings(applications)
	p.Applications = applications
	groups := make([]string, 0, len(p.ExtensionGroups))
	seenGroups := map[string]bool{}
	for _, group := range p.ExtensionGroups {
		if group == "" || group == api.Group {
			continue
		}
		if problems := validation.IsDNS1123Subdomain(group); len(problems) > 0 {
			return Plan{}, fmt.Errorf("extension API group %q is not a DNS subdomain: %s", group, problems[0])
		}
		if seenGroups[group] {
			continue
		}
		seenGroups[group] = true
		groups = append(groups, group)
	}
	sort.Strings(groups)
	p.ExtensionGroups = groups
	return p, nil
}

// validateBackupRoot refuses a backup root the workload cannot mount. The
// directory is a hostPath the workload mounts writable, so it has to stay
// reachable beside the read-only directories it may nest under and beside the
// database the workload serves (KOSD-C-41, KOSD-C-42).
func validateBackupRoot(plan Plan) error {
	if !filepath.IsAbs(plan.BackupRoot) {
		return fmt.Errorf("backup root %q must be an absolute path: the workload mounts it by the same path it is written", plan.BackupRoot)
	}
	for _, directory := range []string{PackageDirectory, AuditDirectory, TokenTableDirectory} {
		if plan.BackupRoot == directory || strings.HasPrefix(plan.BackupRoot, directory+"/") {
			return fmt.Errorf("backup root %q is inside the mounted directory %s: the read-only mount hides it", plan.BackupRoot, directory)
		}
	}
	if plan.Database != nil {
		directory := filepath.Dir(plan.Database.Path)
		switch {
		case plan.BackupRoot == directory:
			return fmt.Errorf("backup root %q is the control-plane database directory %s: the workload mounts both", plan.BackupRoot, directory)
		case strings.HasPrefix(directory, plan.BackupRoot+"/"):
			return fmt.Errorf("backup root %q contains the control-plane database directory %s: the backup mount would hide it", plan.BackupRoot, directory)
		}
	}
	return nil
}

// validateBackupImage refuses a backup component reference the schedule job
// cannot reproduce: the image has to carry its own sha256 digest, because a
// mutable tag makes the scheduled run non-reproducible (KOSD-C-41).
func validateBackupImage(image string) error {
	index := strings.Index(image, "@sha256:")
	if index <= 0 {
		return fmt.Errorf("backup component image %q must be pinned by sha256 digest, not a mutable tag", image)
	}
	sum := image[index+len("@sha256:"):]
	if len(sum) != 64 {
		return fmt.Errorf("backup component image %q carries a sha256 digest of %d characters, want 64", image, len(sum))
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return fmt.Errorf("backup component image %q carries a sha256 digest that is not hexadecimal", image)
	}
	return nil
}

// Commitment is what an installation promises about availability (C-54, F13).
// It is one value for every node count: KOS never runs a second control-plane
// replica and never migrates a workload to another node.
type Commitment struct {
	// Replicas is the control-plane replica count.
	Replicas int
	// AutomaticMigration reports whether a failed node triggers KOS migration.
	AutomaticMigration bool
	// Notice is the text an installation shows about the promise.
	Notice string
}

// Commitment reports the availability promise of this plan. The replica count
// and the absence of migration are the same for every form; only the notice
// differs, because a bootstrap install knows its node count and an existing
// cluster does not.
func (p Plan) Commitment() Commitment {
	commitment := Commitment{Replicas: 1, AutomaticMigration: false}
	switch {
	case p.Mode == ModeBootstrap && p.Nodes == 1:
		commitment.Notice = SingleNodeNotice
	case p.Mode == ModeBootstrap:
		commitment.Notice = fmt.Sprintf(
			"安装声明 %d 个节点；控制面为单副本，节点故障后 KOS 不迁移工作负载，不承诺高可用。", p.Nodes)
	default:
		commitment.Notice = "控制面为单副本；KOS 不随节点故障迁移工作负载，不承诺高可用。"
	}
	return commitment
}

// SubjectUsers returns the API server identities the installation's components
// run as, inside namespace: the installer, the control plane and the node
// agent. The install invariant judges writes by these principals (C-15).
func SubjectUsers(namespace string) []string {
	if namespace == "" {
		namespace = DefaultNamespace
	}
	prefix := "system:serviceaccount:" + namespace + ":"
	return []string{
		prefix + InstallerServiceAccount,
		prefix + ControlPlaneServiceAccount,
		prefix + NodeAgentServiceAccount,
	}
}
