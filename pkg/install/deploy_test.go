package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

// TestControlPlaneDeploymentCarriesThePackageVolume pins the delivery channel
// an installation puts on the control plane: the host directory an operator
// drops an extension package in, mounted read-only, and the flag that points
// the process at it (KOSD-C-17, KOSD-AC-72). The external form runs the
// workload in another cluster, so it carries the same channel there.
func TestControlPlaneDeploymentCarriesThePackageVolume(t *testing.T) {
	plans := map[string]Plan{
		"existing-cluster": {Mode: ModeExisting, Owner: "owner"},
		"bootstrap":        {Mode: ModeBootstrap, Owner: "owner", Nodes: 1},
		"external-control-plane": {
			Mode: ModeExternal, Owner: "owner",
			Managed: ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")},
		},
	}
	for name, plan := range plans {
		deployment := deploymentDocument(t, renderedControlPlane(t, plan))
		container := controlPlaneContainer(t, deployment)
		if !hasArgument(container, "-packages", PackageDirectory) {
			t.Fatalf("%s: args = %v, want -packages %s", name, container["args"], PackageDirectory)
		}
		mounts, _ := container["volumeMounts"].([]any)
		if !hasPackageMount(mounts) {
			t.Fatalf("%s: volumeMounts = %v, want the package directory read-only", name, mounts)
		}
		volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
		if err != nil || !hasPackageVolume(volumes) {
			t.Fatalf("%s: volumes = %v (%v), want the host package directory", name, volumes, err)
		}
		if plan.Mode == ModeExternal && !hasCredentialMount(mounts) {
			t.Fatalf("%s: volumeMounts = %v, want the managed-cluster credential", name, mounts)
		}
	}
}

// TestControlPlaneDeploymentReadsTheManagedClusterFromTheKubeconfigFlag pins
// the external form's connection to the managed cluster: the process reads its
// kubeconfig from the -kubeconfig flag and falls back to the control-plane
// cluster's in-cluster configuration when the flag is empty (KOSD-C-54), so
// the rendered workload has to name the mounted credential file. A single
// KUBECONFIG environment variable left the control plane reconciling the
// cluster that merely schedules it and failing to list object definitions.
func TestControlPlaneDeploymentReadsTheManagedClusterFromTheKubeconfigFlag(t *testing.T) {
	credentialPath := "/etc/kos/managed/" + ManagedCredentialKey
	singleCluster := map[string]Plan{
		"existing-cluster": {Mode: ModeExisting, Owner: "owner"},
		"bootstrap":        {Mode: ModeBootstrap, Owner: "owner", Nodes: 1},
	}
	for name, plan := range singleCluster {
		deployment := deploymentDocument(t, renderedControlPlane(t, plan))
		container := controlPlaneContainer(t, deployment)
		if hasFlag(container, "-kubeconfig") {
			t.Fatalf("%s: args = %v, want no -kubeconfig: the cluster it reconciles is its own", name, container["args"])
		}
	}
	external := Plan{
		Mode: ModeExternal, Owner: "owner",
		Managed: ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")},
	}
	deployment := deploymentDocument(t, renderedControlPlane(t, external))
	container := controlPlaneContainer(t, deployment)
	if !hasArgument(container, "-kubeconfig", credentialPath) {
		t.Fatalf("external: args = %v, want -kubeconfig %s", container["args"], credentialPath)
	}
	mounts, _ := container["volumeMounts"].([]any)
	if !hasCredentialMount(mounts) {
		t.Fatalf("external: volumeMounts = %v, want the managed-cluster credential mounted read-only", mounts)
	}
	volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
	if err != nil {
		t.Fatalf("external: volumes = %v", err)
	}
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		if volume["name"] != "managed-credential" {
			continue
		}
		secret, _ := volume["secret"].(map[string]any)
		if secret["secretName"] != ManagedCredentialSecret {
			t.Fatalf("external: credential volume = %v, want secret %s", volume, ManagedCredentialSecret)
		}
		return
	}
	t.Fatalf("external: volumes = %v, want the managed-credential secret volume", volumes)
}

// TestControlPlaneDeploymentCarriesTheWindowVerificationEntry pins the private
// window-token check on the single-cluster forms: the control plane mounts its
// serving certificate and trusting authority read-only and is pointed at the
// private port, while the audit log stays read-only and the init container
// prepares only the backup root (KOSD-C-131).
func TestControlPlaneDeploymentCarriesTheWindowVerificationEntry(t *testing.T) {
	plans := map[string]Plan{
		"existing-cluster": {Mode: ModeExisting, Owner: "owner"},
		"bootstrap":        {Mode: ModeBootstrap, Owner: "owner", Nodes: 1},
	}
	for name, plan := range plans {
		deployment := deploymentDocument(t, renderedControlPlane(t, plan))
		container := controlPlaneContainer(t, deployment)
		if !hasArgument(container, "-window-verification-address", ":9446") {
			t.Fatalf("%s: args = %v, want the private window-verification address", name, container["args"])
		}
		if !hasArgument(container, "-window-verification-cert-file", "/var/run/kos/window-verification/tls.crt") ||
			!hasArgument(container, "-window-verification-key-file", "/var/run/kos/window-verification/tls.key") ||
			!hasArgument(container, "-window-verification-client-ca-file", "/var/run/kos/window-verification-ca/ca.crt") {
			t.Fatalf("%s: args = %v, want the window-verification certificate paths", name, container["args"])
		}
		if !hasArgument(container, "-audit-log", AuditLogPath) {
			t.Fatalf("%s: args = %v, want -audit-log %s", name, container["args"], AuditLogPath)
		}
		mounts, _ := container["volumeMounts"].([]any)
		if !hasReadOnlyMount(mounts, "window-verification-server", "/var/run/kos/window-verification") ||
			!hasReadOnlyMount(mounts, "window-verification-client-ca", "/var/run/kos/window-verification-ca") {
			t.Fatalf("%s: volumeMounts = %v, want the window-verification material read-only", name, mounts)
		}
		if !hasReadOnlyMount(mounts, AuditVolume, AuditDirectory) {
			t.Fatalf("%s: volumeMounts = %v, want %s read-only at %s", name, mounts, AuditVolume, AuditDirectory)
		}
		volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
		if err != nil || !hasSecretVolume(volumes, "window-verification-server", WindowVerificationServerSecret) ||
			!hasSecretVolume(volumes, "window-verification-client-ca", WindowVerificationClientCASecret) {
			t.Fatalf("%s: volumes = %v (%v), want the window-verification secrets", name, volumes, err)
		}
		if err != nil || !hasHostPathVolume(volumes, AuditVolume, AuditDirectory) {
			t.Fatalf("%s: volumes = %v (%v), want the host audit directory", name, volumes, err)
		}
		context, _, err := unstructured.NestedMap(deployment.Object, "spec", "template", "spec", "securityContext")
		if err != nil || context["fsGroup"] != ControlPlaneGroup {
			t.Fatalf("%s: pod securityContext = %v (%v), want fsGroup %d", name, context, err, ControlPlaneGroup)
		}
		initContainers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "initContainers")
		if err != nil || len(initContainers) != 1 {
			t.Fatalf("%s: initContainers = %v (%v), want the host-directory preparation", name, initContainers, err)
		}
		preparation, _ := initContainers[0].(map[string]any)
		if preparation["name"] != "prepare-host-directories" || preparation["image"] != DefaultImage {
			t.Fatalf("%s: init container = %v, want prepare-host-directories with the control-plane image", name, preparation)
		}
		preparationContext, _ := preparation["securityContext"].(map[string]any)
		if preparationContext["runAsUser"] != int64(0) {
			t.Fatalf("%s: init securityContext = %v, want root: the host directory belongs to root", name, preparationContext)
		}
		preparationMounts, _ := preparation["volumeMounts"].([]any)
		if !hasWritableMount(preparationMounts, BackupVolume, DefaultBackupRoot) {
			t.Fatalf("%s: init volumeMounts = %v, want %s at %s", name, preparationMounts, BackupVolume, DefaultBackupRoot)
		}
		command, _ := preparation["command"].([]any)
		if len(command) != 3 || !strings.Contains(command[2].(string), "chown 65532:65532 "+DefaultBackupRoot) ||
			!strings.Contains(command[2].(string), "chmod 0755 "+DefaultBackupRoot) {
			t.Fatalf("%s: init command = %v, want the directory handed to the image user, world-traversable", name, command)
		}
	}
}

// TestControlPlaneBackupPreparationUsesTheDatabaseOwner pins the identity the
// backup root is handed to when the installation seeded a database: the
// workload runs as the file's owner, not the image's own user, so the
// preparation has to use that account (KOSD-C-41).
func TestControlPlaneBackupPreparationUsesTheDatabaseOwner(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: 1000, GID: 1001},
	}
	deployment := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner", Database: &database}))
	initContainers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "initContainers")
	if err != nil || len(initContainers) != 1 {
		t.Fatalf("initContainers = %v (%v), want the host-directory preparation", initContainers, err)
	}
	preparation, _ := initContainers[0].(map[string]any)
	command, _ := preparation["command"].([]any)
	if len(command) != 3 || !strings.Contains(command[2].(string), "chown 1000:1001 "+DefaultBackupRoot) {
		t.Fatalf("init command = %v, want the backup root handed to the database owner", command)
	}
}

// TestBackupPreparationMakesTheDirectoryReadable proves the rendered
// preparation does what the worker needs: it creates the backup root and hands
// it to the workload's account so the process can write its runs. The test runs
// the rendered command with the fixed directory replaced by a temporary one and
// the owner replaced by this test's account, because an unprivileged test
// cannot chown to the image user (KOSD-C-41).
func TestBackupPreparationMakesTheDirectoryReadable(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: int64(os.Getuid()), GID: int64(os.Getgid())},
	}
	deployment := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner", Database: &database}))
	initContainers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "initContainers")
	if err != nil || len(initContainers) != 1 {
		t.Fatalf("initContainers = %v (%v), want the host-directory preparation", initContainers, err)
	}
	preparation, _ := initContainers[0].(map[string]any)
	command, _ := preparation["command"].([]any)
	backup := filepath.Join(t.TempDir(), "backups")
	script := strings.ReplaceAll(command[2].(string), DefaultBackupRoot, backup)
	if output, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("run the host-directory preparation: %v\n%s", err, output)
	}
	backupInfo, err := os.Stat(backup)
	if err != nil {
		t.Fatalf("read the prepared backup directory: %v", err)
	}
	if mode := backupInfo.Mode().Perm(); mode != 0o755 {
		t.Fatalf("prepared backup directory mode = %04o, want 0755", mode)
	}
}

// TestControlPlaneDeploymentMatchesTheKosdManifest pins this package's copy of
// the control-plane workload to the manifest the kernel ships: an installation
// and a kubectl apply of kosd's deploy manifest must put one workload shape in
// the cluster. A change on the kernel side fails here instead of leaving two
// shapes to drift apart (ADM-C-54, KOSD-C-17).
//
// Three differences are deliberate. The bare manifest keeps the database on
// the state claim, while a plan that seeds no database keeps the image's own
// database: installation renders no claim delivery, because a plan must stay
// deployable where no provisioner exists. The install path adds one init
// container the bare manifest cannot carry: the backup root is a hostPath, and
// fsGroup does not change a hostPath's owner, so the installation hands it to
// the workload's account before the process starts (KOSD-C-41). And the
// install path enables what the
// bare manifest leaves to the process defaults: the terminal executor and the
// backup image and root, because an installation must execute Pod sessions and
// give backup policies a target (ADR-043, KOSD-C-41). Everything else has to
// match.
func TestControlPlaneDeploymentMatchesTheKosdManifest(t *testing.T) {
	shipped := shippedKosdDeployment(t)
	rendered := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner"}))
	if _, found, err := unstructured.NestedFieldNoCopy(rendered.Object, "spec", "template", "spec", "initContainers"); err != nil || !found {
		t.Fatalf("the rendered workload carries no host-directory preparation (%v)", err)
	}
	unstructured.RemoveNestedField(rendered.Object, "spec", "template", "spec", "initContainers")
	if _, found, err := unstructured.NestedFieldNoCopy(shipped.Object, "spec", "template", "spec", "initContainers"); err != nil || found {
		t.Fatalf("kosd's deploy manifest carries initContainers = %v (%v), want the bare workload shape", found, err)
	}
	stripStateClaimDelivery(t, shipped)
	stripInstallationOnlyDeliveries(t, rendered)
	renderedJSON, err := json.Marshal(rendered.Object)
	if err != nil {
		t.Fatalf("encode the rendered workload: %v", err)
	}
	shippedJSON, err := json.Marshal(shipped.Object)
	if err != nil {
		t.Fatalf("encode the shipped workload: %v", err)
	}
	if !bytes.Equal(renderedJSON, shippedJSON) {
		t.Fatalf("the rendered workload differs from kosd's deploy manifest:\nrendered: %s\nshipped:  %s",
			renderedJSON, shippedJSON)
	}
}

// stripStateClaimDelivery removes the database delivery kosd's bare manifest
// keeps on a claim: its volume, its mount and the -database flag. A plan that
// seeds no database renders the same workload without that delivery.
func stripStateClaimDelivery(t *testing.T, deployment *unstructured.Unstructured) {
	t.Helper()
	volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
	if err != nil {
		t.Fatalf("read the shipped volumes: %v", err)
	}
	keptVolumes := make([]any, 0, len(volumes))
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		if volume["name"] == DataVolume {
			continue
		}
		keptVolumes = append(keptVolumes, raw)
	}
	if len(keptVolumes) == len(volumes) {
		t.Fatal("kosd's deploy manifest carries no state claim volume")
	}
	containers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || len(containers) != 1 {
		t.Fatalf("shipped containers = %v (%v), want one", containers, err)
	}
	container, _ := containers[0].(map[string]any)
	mounts, _ := container["volumeMounts"].([]any)
	keptMounts := make([]any, 0, len(mounts))
	for _, raw := range mounts {
		mount, _ := raw.(map[string]any)
		if mount["name"] == DataVolume {
			continue
		}
		keptMounts = append(keptMounts, raw)
	}
	args, _ := container["args"].([]any)
	keptArgs := make([]any, 0, len(args))
	for index := 0; index < len(args); index++ {
		if args[index] == "-database" {
			index++
			continue
		}
		keptArgs = append(keptArgs, args[index])
	}
	container["volumeMounts"] = keptMounts
	container["args"] = keptArgs
	containers[0] = container
	if err := unstructured.SetNestedSlice(deployment.Object, keptVolumes, "spec", "template", "spec", "volumes"); err != nil {
		t.Fatalf("set the shipped volumes: %v", err)
	}
	if err := unstructured.SetNestedSlice(deployment.Object, containers, "spec", "template", "spec", "containers"); err != nil {
		t.Fatalf("set the shipped containers: %v", err)
	}
}

// stripInstallationOnlyDeliveries removes the deliveries an installation adds
// on top of the bare manifest: the terminal executor, the backup component
// image, the backup root and the volume that carries it. They are the third
// deliberate difference: a kubectl apply of kosd's manifest leaves the process
// on its own defaults, while an installation executes Pod sessions and gives
// backup policies a host directory to read and write (ADR-043, KOSD-C-41).
func stripInstallationOnlyDeliveries(t *testing.T, deployment *unstructured.Unstructured) {
	t.Helper()
	volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
	if err != nil {
		t.Fatalf("read the rendered volumes: %v", err)
	}
	keptVolumes := make([]any, 0, len(volumes))
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		if volume["name"] == BackupVolume {
			continue
		}
		keptVolumes = append(keptVolumes, raw)
	}
	if len(keptVolumes) == len(volumes) {
		t.Fatal("the rendered workload carries no backup volume")
	}
	containers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || len(containers) != 1 {
		t.Fatalf("rendered containers = %v (%v), want one", containers, err)
	}
	container, _ := containers[0].(map[string]any)
	mounts, _ := container["volumeMounts"].([]any)
	keptMounts := make([]any, 0, len(mounts))
	for _, raw := range mounts {
		mount, _ := raw.(map[string]any)
		if mount["name"] == BackupVolume {
			continue
		}
		keptMounts = append(keptMounts, raw)
	}
	args, _ := container["args"].([]any)
	keptArgs := make([]any, 0, len(args))
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "-terminal-executor", "-backup-root", "-backup-image":
			index++
			continue
		}
		keptArgs = append(keptArgs, args[index])
	}
	container["volumeMounts"] = keptMounts
	container["args"] = keptArgs
	containers[0] = container
	if err := unstructured.SetNestedSlice(deployment.Object, keptVolumes, "spec", "template", "spec", "volumes"); err != nil {
		t.Fatalf("set the rendered volumes: %v", err)
	}
	if err := unstructured.SetNestedSlice(deployment.Object, containers, "spec", "template", "spec", "containers"); err != nil {
		t.Fatalf("set the rendered containers: %v", err)
	}
}

// TestControlPlaneDeploymentCarriesTheTerminalExecutor pins every form's
// execution channel: the control plane names the kubernetes executor, and it
// does not assert a node isolation the workload cannot prove. ADR-043 puts Pod
// session execution on the control plane; a node session is refused by
// KOSD-C-93 instead of resting on a false assertion (KOSD-C-90).
func TestControlPlaneDeploymentCarriesTheTerminalExecutor(t *testing.T) {
	plans := map[string]Plan{
		"existing-cluster": {Mode: ModeExisting, Owner: "owner"},
		"bootstrap":        {Mode: ModeBootstrap, Owner: "owner", Nodes: 1},
		"external-control-plane": {
			Mode: ModeExternal, Owner: "owner",
			Managed: ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")},
		},
	}
	for name, plan := range plans {
		deployment := deploymentDocument(t, renderedControlPlane(t, plan))
		container := controlPlaneContainer(t, deployment)
		if !hasArgument(container, "-terminal-executor", TerminalExecutorKubernetes) {
			t.Fatalf("%s: args = %v, want -terminal-executor %s", name, container["args"], TerminalExecutorKubernetes)
		}
		if hasFlag(container, "-terminal-node-isolated") {
			t.Fatalf("%s: args = %v, want no node-isolation assertion the workload cannot prove", name, container["args"])
		}
	}
}

// TestControlPlaneDeploymentCarriesTheBackupDelivery pins every form's backup
// channel: the workload names the digest-pinned component image and the host
// backup root, mounts that root writable, and hands it to the account the
// process runs as, so a legal policy has somewhere to read and write
// (KOSD-C-41, KOSD-C-42).
func TestControlPlaneDeploymentCarriesTheBackupDelivery(t *testing.T) {
	image := "example.test/kos-backup@sha256:" + strings.Repeat("a", 64)
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: 1000, GID: 1001},
	}
	plans := map[string]Plan{
		"existing-cluster": {Mode: ModeExisting, Owner: "owner", Database: &database},
		"bootstrap":        {Mode: ModeBootstrap, Owner: "owner", Nodes: 1, Database: &database},
		"external-control-plane": {
			Mode: ModeExternal, Owner: "owner",
			Managed:  ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")},
			Database: &database,
		},
	}
	for name, plan := range plans {
		plan.BackupImage = image
		plan.BackupRoot = "/srv/kos-backups"
		normalized, err := plan.Normalize()
		if err != nil {
			t.Fatalf("%s: normalize: %v", name, err)
		}
		deployment := deploymentDocument(t, renderedControlPlane(t, normalized))
		container := controlPlaneContainer(t, deployment)
		if !hasArgument(container, "-backup-image", image) {
			t.Fatalf("%s: args = %v, want -backup-image %s", name, container["args"], image)
		}
		if !hasArgument(container, "-backup-root", normalized.BackupRoot) {
			t.Fatalf("%s: args = %v, want -backup-root %s", name, container["args"], normalized.BackupRoot)
		}
		mounts, _ := container["volumeMounts"].([]any)
		if !hasWritableMount(mounts, BackupVolume, normalized.BackupRoot) {
			t.Fatalf("%s: volumeMounts = %v, want %s writable at %s", name, mounts, BackupVolume, normalized.BackupRoot)
		}
		volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
		if err != nil || !hasHostPathVolume(volumes, BackupVolume, normalized.BackupRoot) {
			t.Fatalf("%s: volumes = %v (%v), want the host backup directory", name, volumes, err)
		}
		initContainers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "initContainers")
		if err != nil || len(initContainers) != 1 {
			t.Fatalf("%s: initContainers = %v (%v), want the host-directory preparation", name, initContainers, err)
		}
		preparation, _ := initContainers[0].(map[string]any)
		preparationMounts, _ := preparation["volumeMounts"].([]any)
		if !hasWritableMount(preparationMounts, BackupVolume, normalized.BackupRoot) {
			t.Fatalf("%s: init volumeMounts = %v, want %s at %s", name, preparationMounts, BackupVolume, normalized.BackupRoot)
		}
		command, _ := preparation["command"].([]any)
		if len(command) != 3 || !strings.Contains(command[2].(string), "chown 1000:1001 "+normalized.BackupRoot) {
			t.Fatalf("%s: init command = %v, want the backup root handed to the workload's account", name, command)
		}
	}
}

// TestControlPlaneDeploymentCarriesTheDefaultBackupRoot pins what every
// installation gets without naming a root: the worker is pointed at the host
// directory the kernel's default names, so a policy that leaves its target
// empty still has a place to write; no image is rendered until the operator
// supplies one (KOSD-C-41).
func TestControlPlaneDeploymentCarriesTheDefaultBackupRoot(t *testing.T) {
	plans := map[string]Plan{
		"existing-cluster": {Mode: ModeExisting, Owner: "owner"},
		"bootstrap":        {Mode: ModeBootstrap, Owner: "owner", Nodes: 1},
		"external-control-plane": {
			Mode: ModeExternal, Owner: "owner",
			Managed: ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")},
		},
	}
	for name, plan := range plans {
		deployment := deploymentDocument(t, renderedControlPlane(t, plan))
		container := controlPlaneContainer(t, deployment)
		if !hasArgument(container, "-backup-root", DefaultBackupRoot) {
			t.Fatalf("%s: args = %v, want -backup-root %s", name, container["args"], DefaultBackupRoot)
		}
		if hasFlag(container, "-backup-image") {
			t.Fatalf("%s: args = %v, want no backup image until the operator names one", name, container["args"])
		}
		volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
		if err != nil || !hasHostPathVolume(volumes, BackupVolume, DefaultBackupRoot) {
			t.Fatalf("%s: volumes = %v (%v), want the default host backup directory", name, volumes, err)
		}
	}
}

// TestPlanNormalizeBackupRootRefusesADirectoryTheWorkloadCannotMount pins the
// refusals that keep a policy from writing nowhere: the root is a hostPath the
// workload mounts, so it has to be absolute and outside the directories the
// read-only mounts hide (KOSD-C-41).
func TestPlanNormalizeBackupRootRefusesADirectoryTheWorkloadCannotMount(t *testing.T) {
	database := DatabaseDelivery{Path: "/var/lib/kosd/kos.db", Node: "node-a", Owner: DatabaseIdentity{UID: 1000, GID: 1001}}
	cases := map[string]struct {
		root     string
		database *DatabaseDelivery
	}{
		"relative":                     {root: "backups"},
		"inside the package directory": {root: PackageDirectory + "/backups"},
		"inside the audit directory":   {root: AuditDirectory + "/backups"},
		"the database directory":       {root: "/var/lib/kosd", database: &database},
		"an ancestor of the database":  {root: "/var/lib", database: &database},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := (Plan{Mode: ModeExisting, Owner: "owner", BackupRoot: testCase.root, Database: testCase.database}).Normalize(); err == nil {
				t.Fatalf("normalized the backup root %q", testCase.root)
			}
		})
	}
}

// TestPlanNormalizeBackupRootAcceptsAHostDirectory pins the default and the
// operator's custom root: every plan names a directory the worker can read and
// write, and a legal one survives normalization (KOSD-C-41).
func TestPlanNormalizeBackupRootAcceptsAHostDirectory(t *testing.T) {
	normalized, err := (Plan{Mode: ModeExisting, Owner: "owner"}).Normalize()
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if normalized.BackupRoot != DefaultBackupRoot {
		t.Fatalf("backup root = %q, want the default %q", normalized.BackupRoot, DefaultBackupRoot)
	}
	database := DatabaseDelivery{Path: "/var/lib/kosd/kos.db", Node: "node-a", Owner: DatabaseIdentity{UID: 1000, GID: 1001}}
	normalized, err = (Plan{Mode: ModeExisting, Owner: "owner", BackupRoot: "/srv/kos-backups", Database: &database}).Normalize()
	if err != nil {
		t.Fatalf("normalize a custom root: %v", err)
	}
	if normalized.BackupRoot != "/srv/kos-backups" {
		t.Fatalf("backup root = %q, want the operator's directory", normalized.BackupRoot)
	}
}

// TestPlanNormalizeBackupImageAcceptsOnlyADigest pins the reference the
// schedule job can reproduce: an image has to carry its own sha256 digest, and
// a mutable tag is refused before anything is written (KOSD-C-41).
func TestPlanNormalizeBackupImageAcceptsOnlyADigest(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, image := range []string{"", "example.test/kos-backup@sha256:" + digest} {
		if _, err := (Plan{Mode: ModeExisting, Owner: "owner", BackupImage: image}).Normalize(); err != nil {
			t.Fatalf("normalize image %q: %v", image, err)
		}
	}
	for _, image := range []string{
		"example.test/kos-backup:latest",
		"example.test/kos-backup@sha256:abc",
		"example.test/kos-backup@sha256:" + digest + "0",
		"example.test/kos-backup@sha256:" + strings.Repeat("z", 64),
	} {
		if _, err := (Plan{Mode: ModeExisting, Owner: "owner", BackupImage: image}).Normalize(); err == nil {
			t.Fatalf("normalized the unpinned image %q", image)
		}
	}
}

// TestRenderGrantsTerminalExec pins the grant the executor needs: the control
// plane opens a session into a Pod container through the exec subresource, and
// a session may name a Pod in the installation namespace or in a declared
// application namespace (ADR-043, KOSD-C-90).
func TestRenderGrantsTerminalExec(t *testing.T) {
	plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"apps"}}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, namespace := range append([]string{DefaultNamespace}, plan.Applications...) {
		role := namespaceRoleOf(t, documents, namespace)
		found := false
		for _, raw := range nestedSlice(t, role, "rules") {
			rule, _ := raw.(map[string]any)
			resources := stringsOf(rule["resources"])
			verbs := stringsOf(rule["verbs"])
			if len(resources) == 1 && resources[0] == "pods/exec" && len(verbs) == 1 && verbs[0] == "create" {
				found = true
			}
		}
		if !found {
			t.Fatalf("role in %s = %v, want pods/exec create", namespace, nestedSlice(t, role, "rules"))
		}
	}
}

// TestRenderGrantsEndpointSliceRead pins the discovery read the window-routing
// observer needs: resolving an application's backend endpoint slices lists
// EndpointSlices in every granted namespace.
func TestRenderGrantsEndpointSliceRead(t *testing.T) {
	plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"team"}}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, namespace := range append([]string{DefaultNamespace}, plan.Applications...) {
		role := namespaceRoleOf(t, documents, namespace)
		found := false
		for _, raw := range nestedSlice(t, role, "rules") {
			rule, _ := raw.(map[string]any)
			if containsAll(stringsOf(rule["apiGroups"]), "discovery.k8s.io") &&
				containsAll(stringsOf(rule["resources"]), "endpointslices") &&
				containsAll(stringsOf(rule["verbs"]), "get", "list", "watch") {
				found = true
			}
		}
		if !found {
			t.Fatalf("role in %s = %v, want discovery.k8s.io endpointslices get/list/watch", namespace, nestedSlice(t, role, "rules"))
		}
	}
}

// TestRenderGrantsApplicationReconcilerWrites pins the namespaced writes the
// app reconciler needs for objects an ApplicationDefinition template renders:
// it applies the dedicated ServiceAccount, workload, Service and the Role and
// RoleBinding that grant the backend its own least-privilege access (KOSD-C-04,
// KOSD-C-129, KOSD-C-131).
func TestRenderGrantsApplicationReconcilerWrites(t *testing.T) {
	plan := Plan{Mode: ModeExisting, Owner: "owner", Applications: []string{"team"}}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, namespace := range append([]string{DefaultNamespace}, plan.Applications...) {
		role := namespaceRoleOf(t, documents, namespace)
		grants := map[string]bool{}
		for _, raw := range nestedSlice(t, role, "rules") {
			rule, _ := raw.(map[string]any)
			verbs := stringsOf(rule["verbs"])
			if !containsAll(verbs, "get", "list", "watch", "create", "update", "patch", "delete") {
				continue
			}
			for _, resource := range stringsOf(rule["resources"]) {
				grants[resource] = true
			}
		}
		for _, resource := range []string{"serviceaccounts", "deployments", "services", "roles", "rolebindings"} {
			if !grants[resource] {
				t.Fatalf("role in %s = %v, want full write on %s", namespace, nestedSlice(t, role, "rules"), resource)
			}
		}
	}
}

// namespaceRoleOf returns the control plane's Role in one namespace.
func namespaceRoleOf(t *testing.T, documents []Document, namespace string) *unstructured.Unstructured {
	t.Helper()
	for _, document := range documents {
		if document.GVR.Resource == "roles" && document.Object.GetName() == ControlPlaneName && document.Object.GetNamespace() == namespace {
			return document.Object
		}
	}
	t.Fatalf("rendered no %s Role in namespace %s", ControlPlaneName, namespace)
	return nil
}

// TestControlPlaneDeploymentServesTheSeededDatabase pins the database delivery:
// an installation that seeds the first Owner mounts that file's directory into
// the workload and points the process at the same path, so the credential the
// installation prints signs in against the accounts it wrote (C-54, C-63). The
// external form runs the workload in another cluster and carries the same
// delivery there.
func TestControlPlaneDeploymentServesTheSeededDatabase(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: 1000, GID: 1001},
	}
	plans := map[string]Plan{
		"existing-cluster": {Mode: ModeExisting, Owner: "owner", Database: &database},
		"bootstrap":        {Mode: ModeBootstrap, Owner: "owner", Nodes: 1, Database: &database},
		"external-control-plane": {
			Mode: ModeExternal, Owner: "owner",
			Managed:  ManagedEndpoint{Server: "https://managed.example:6443", Authority: []byte("authority")},
			Database: &database,
		},
	}
	for name, plan := range plans {
		deployment := deploymentDocument(t, renderedControlPlane(t, plan))
		container := controlPlaneContainer(t, deployment)
		if !hasArgument(container, "-database", database.Path) {
			t.Fatalf("%s: args = %v, want -database %s", name, container["args"], database.Path)
		}
		// The package channel stays: a database delivery must not push it out.
		if !hasArgument(container, "-packages", PackageDirectory) {
			t.Fatalf("%s: args = %v, want -packages %s", name, container["args"], PackageDirectory)
		}
		mounts, _ := container["volumeMounts"].([]any)
		directory := filepath.Dir(database.Path)
		if !hasWritableMount(mounts, DatabaseVolume, directory) {
			t.Fatalf("%s: volumeMounts = %v, want %s writable at %s", name, mounts, DatabaseVolume, directory)
		}
		if !hasPackageMount(mounts) {
			t.Fatalf("%s: volumeMounts = %v, want the package directory read-only", name, mounts)
		}
		if !databaseMountPrecedesPackages(mounts) {
			t.Fatalf("%s: volumeMounts = %v, want the database directory mounted before its nested package directory", name, mounts)
		}
		volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
		if err != nil || !hasDatabaseVolume(volumes, directory) {
			t.Fatalf("%s: volumes = %v (%v), want the host's %s directory", name, volumes, err, directory)
		}
		context, _ := container["securityContext"].(map[string]any)
		if context["runAsUser"] != int64(1000) || context["runAsGroup"] != int64(1001) {
			t.Fatalf("%s: securityContext = %v, want the database owner's uid/gid 1000/1001", name, context)
		}
		// The database is a hostPath: it reads one node's filesystem, so the
		// workload has to start on the node that holds the file. Without this
		// pin a two-node cluster can place the pod on the other node, where the
		// file is absent and the control plane serves an empty database.
		if pinned := requiredNode(t, deployment); pinned != database.Node {
			t.Fatalf("%s: required node affinity = %q, want %q, the node that holds the file", name, pinned, database.Node)
		}
		// The pin is the node's identity, not a label: a node whose hostname
		// label differs from its name must still serve the pod.
		if selector, _, err := unstructured.NestedStringMap(deployment.Object, "spec", "template", "spec", "nodeSelector"); err != nil || len(selector) != 0 {
			t.Fatalf("%s: nodeSelector = %v (%v), want none: the workload binds the node by name", name, selector, err)
		}
	}
}

// TestControlPlaneDeploymentBindsTheNodeByIdentity pins the identity binding:
// the workload is pinned by node name, not by a hostname label the node may not
// carry. A node whose name differs from its kubernetes.io/hostname label is
// still the node that holds the file, so it must be the node the pod runs on.
func TestControlPlaneDeploymentBindsTheNodeByIdentity(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: 1000, GID: 1000},
	}
	plan := Plan{Mode: ModeExisting, Owner: "owner", Database: &database}
	deployment := deploymentDocument(t, renderedControlPlane(t, plan))
	// The hostname label is deliberately absent from the assertions: binding
	// through it would match nothing on a node whose label differs.
	if pinned := requiredNode(t, deployment); pinned != "node-a" {
		t.Fatalf("required node affinity = %q, want node-a: the pin must follow the node's identity", pinned)
	}
	if selector, _, err := unstructured.NestedStringMap(deployment.Object, "spec", "template", "spec", "nodeSelector"); err != nil || len(selector) != 0 {
		t.Fatalf("nodeSelector = %v (%v), want none: a hostname label is not the node identity", selector, err)
	}
}

// TestControlPlaneDeploymentPinGoesThroughTheScheduler pins how the workload is
// held on that node: a required node affinity, not a nodeName field. nodeName
// binds a pod without the scheduler, so a drain would evict it and the
// replacement would be placed straight back onto the node the operator is
// taking out (KOSD-C-65). A regression to nodeName fails here.
func TestControlPlaneDeploymentPinGoesThroughTheScheduler(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: 1000, GID: 1000},
	}
	deployment := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner", Database: &database}))
	if bound, _, err := unstructured.NestedString(deployment.Object, "spec", "template", "spec", "nodeName"); err != nil || bound != "" {
		t.Fatalf("nodeName = %q (%v), want none: a nodeName bypasses the scheduler and defeats the drain", bound, err)
	}
	terms, found, err := unstructured.NestedSlice(deployment.Object,
		"spec", "template", "spec", "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	if err != nil || !found || len(terms) == 0 {
		t.Fatalf("node affinity terms = %v (%v), want a required node affinity", terms, err)
	}
	if pinned := requiredNode(t, deployment); pinned != "node-a" {
		t.Fatalf("required node affinity = %q, want node-a", pinned)
	}
}

// TestControlPlaneDeploymentKeepsThePinAcrossAnUpgrade pins the upgrade side of
// the pin: an upgrade rewrites the workload, and the rewritten pod has to start
// on the same node as the one it replaced. If the pin were dropped here, a
// two-node cluster could reschedule the new pod onto the other node, where the
// database is absent, and the accounts would be gone even though the
// installation pinned the first pod correctly.
func TestControlPlaneDeploymentKeepsThePinAcrossAnUpgrade(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: 1000, GID: 1000},
	}
	// The install and the upgrade render the same plan shape; an upgrade that
	// dropped the delivery would lose both the file and the pin.
	plan := Plan{Mode: ModeExisting, Owner: "owner", Database: &database}
	deployment := deploymentDocument(t, renderedControlPlane(t, plan))
	if pinned := requiredNode(t, deployment); pinned != "node-a" {
		t.Fatalf("required node affinity = %q, want node-a: the rewritten pod has to stay on the node that holds the file", pinned)
	}
	container := controlPlaneContainer(t, deployment)
	if !hasArgument(container, "-database", database.Path) {
		t.Fatalf("args = %v, want -database %s", container["args"], database.Path)
	}
}

// TestControlPlaneDeploymentLeavesUnpinnedWithoutANode pins the compatible
// fallback: an installation that does not name a node renders no pin, so the
// command keeps working where the operator does not have to choose one.
func TestControlPlaneDeploymentLeavesUnpinnedWithoutANode(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Owner: DatabaseIdentity{UID: 1000, GID: 1000},
	}
	deployment := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner", Database: &database}))
	if pinned := requiredNode(t, deployment); pinned != "" {
		t.Fatalf("required node affinity = %q, want none: a delivery without a node must not pin the workload", pinned)
	}
}

// TestControlPlaneDeploymentLeavesTheImageDatabaseAlone pins the plan that
// seeds no database: it renders no delivery at all, so the workload keeps the
// image's own database and no claim has to be provisioned before the pod can
// start. The install path always seeds a database; this shape must stay
// renderable without assuming a provisioner.
func TestControlPlaneDeploymentLeavesTheImageDatabaseAlone(t *testing.T) {
	documents := renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner"})
	deployment := deploymentDocument(t, documents)
	container := controlPlaneContainer(t, deployment)
	if hasArgument(container, "-database", "") {
		t.Fatalf("args = %v, want no -database delivery", container["args"])
	}
	if _, ok := container["securityContext"]; ok {
		t.Fatalf("securityContext = %v, want the image's own identity", container["securityContext"])
	}
	mounts, _ := container["volumeMounts"].([]any)
	for _, raw := range mounts {
		mount, _ := raw.(map[string]any)
		if mount["name"] == DataVolume || mount["name"] == DatabaseVolume {
			t.Fatalf("volumeMounts = %v, want no database delivery", mounts)
		}
	}
	volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
	if err != nil {
		t.Fatalf("read the volumes: %v", err)
	}
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		if volume["name"] == DataVolume || volume["name"] == DatabaseVolume {
			t.Fatalf("volumes = %v, want no database delivery", volumes)
		}
	}
	if pinned := requiredNode(t, deployment); pinned != "" {
		t.Fatalf("required node affinity = %q, want none: the workload serves the image's own database", pinned)
	}
	for _, document := range documents {
		if document.GVR.Resource == "persistentvolumeclaims" {
			t.Fatalf("rendered claim %s for a plan that seeds no database", document.Object.GetName())
		}
	}
}

// requiredNode returns the node a rendered workload's required node affinity
// selects by name, or the empty string when the workload carries no such pin.
func requiredNode(t *testing.T, deployment *unstructured.Unstructured) string {
	t.Helper()
	terms, found, err := unstructured.NestedSlice(deployment.Object,
		"spec", "template", "spec", "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	if err != nil || !found {
		return ""
	}
	for _, raw := range terms {
		term, _ := raw.(map[string]any)
		fields, _ := term["matchFields"].([]any)
		for _, rawField := range fields {
			field, _ := rawField.(map[string]any)
			values, _ := field["values"].([]any)
			if field["key"] == "metadata.name" && field["operator"] == "In" && len(values) == 1 {
				node, _ := values[0].(string)
				return node
			}
		}
	}
	return ""
}

// hasArgument reports whether the container carries flag with exactly value.
func hasArgument(container map[string]any, flag, value string) bool {
	args, _ := container["args"].([]any)
	for index := 0; index+1 < len(args); index++ {
		if args[index] == flag && args[index+1] == value {
			return true
		}
	}
	return false
}

// hasFlag reports whether the container's arguments name flag at all.
func hasFlag(container map[string]any, flag string) bool {
	args, _ := container["args"].([]any)
	for _, raw := range args {
		if text, _ := raw.(string); text == flag {
			return true
		}
	}
	return false
}

// hasWritableMount reports whether one mount carries name writable at path.
func hasWritableMount(mounts []any, name, path string) bool {
	for _, raw := range mounts {
		mount, _ := raw.(map[string]any)
		if mount["name"] == name && mount["mountPath"] == path && mount["readOnly"] != true {
			return true
		}
	}
	return false
}

// hasDatabaseVolume reports whether one volume is the host database directory.
func hasDatabaseVolume(volumes []any, directory string) bool {
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		hostPath, _ := volume["hostPath"].(map[string]any)
		if volume["name"] == DatabaseVolume && hostPath["path"] == directory && hostPath["type"] == "Directory" {
			return true
		}
	}
	return false
}

// databaseMountPrecedesPackages reports whether the database directory is
// mounted before the package directory nested inside it.
func databaseMountPrecedesPackages(mounts []any) bool {
	database, packages := -1, -1
	for index, raw := range mounts {
		mount, _ := raw.(map[string]any)
		switch mount["name"] {
		case DatabaseVolume:
			database = index
		case PackageVolume:
			packages = index
		}
	}
	return database >= 0 && packages > database
}

// renderedControlPlane returns the documents one plan puts on the control-plane
// side: RenderControlPlane for the external form, Render for every other form.
func renderedControlPlane(t *testing.T, plan Plan) []Document {
	t.Helper()
	if plan.Mode == ModeExternal {
		documents, err := RenderControlPlane(plan)
		if err != nil {
			t.Fatalf("render the control plane of the external form: %v", err)
		}
		return documents
	}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render the %s form: %v", plan.Mode, err)
	}
	return documents
}

// deploymentDocument returns the control-plane Deployment from one render.
func deploymentDocument(t *testing.T, documents []Document) *unstructured.Unstructured {
	t.Helper()
	for _, document := range documents {
		if document.GVR.Resource == "deployments" && document.Object.GetName() == ControlPlaneName {
			return document.Object
		}
	}
	t.Fatalf("rendered no %s Deployment", ControlPlaneName)
	return nil
}

// controlPlaneContainer returns the one container of the workload.
func controlPlaneContainer(t *testing.T, deployment *unstructured.Unstructured) map[string]any {
	t.Helper()
	containers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || len(containers) != 1 {
		t.Fatalf("containers = %v (%v), want one", containers, err)
	}
	container, ok := containers[0].(map[string]any)
	if !ok || container["name"] != ControlPlaneName {
		t.Fatalf("container = %v, want %s", containers[0], ControlPlaneName)
	}
	return container
}

// hasPackageMount reports whether one mount carries the package directory
// read-only.
func hasPackageMount(mounts []any) bool {
	for _, raw := range mounts {
		mount, _ := raw.(map[string]any)
		if mount["name"] == PackageVolume && mount["mountPath"] == PackageDirectory && mount["readOnly"] == true {
			return true
		}
	}
	return false
}

// hasPackageVolume reports whether one volume is the host package directory.
func hasPackageVolume(volumes []any) bool {
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		hostPath, _ := volume["hostPath"].(map[string]any)
		if volume["name"] == PackageVolume && hostPath["path"] == PackageDirectory && hostPath["type"] == "DirectoryOrCreate" {
			return true
		}
	}
	return false
}

// hasHostPathVolume reports whether one volume is a hostPath for the named
// directory.
func hasHostPathVolume(volumes []any, name, directory string) bool {
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		hostPath, _ := volume["hostPath"].(map[string]any)
		if volume["name"] == name && hostPath["path"] == directory && hostPath["type"] == "DirectoryOrCreate" {
			return true
		}
	}
	return false
}

// hasSecretVolume reports whether one volume projects the named Secret.
func hasSecretVolume(volumes []any, name, secretName string) bool {
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		secret, _ := volume["secret"].(map[string]any)
		if volume["name"] == name && secret["secretName"] == secretName {
			return true
		}
	}
	return false
}

// hasClaimVolume reports whether one volume is backed by the named claim.
func hasClaimVolume(volumes []any, name, claimName string) bool {
	for _, raw := range volumes {
		volume, _ := raw.(map[string]any)
		claim, _ := volume["persistentVolumeClaim"].(map[string]any)
		if volume["name"] == name && claim["claimName"] == claimName {
			return true
		}
	}
	return false
}

// hasReadOnlyMount reports whether one mount carries name read-only at path.
func hasReadOnlyMount(mounts []any, name, path string) bool {
	for _, raw := range mounts {
		mount, _ := raw.(map[string]any)
		if mount["name"] == name && mount["mountPath"] == path && mount["readOnly"] == true {
			return true
		}
	}
	return false
}

// hasCredentialMount reports whether one mount carries the managed-cluster
// credential the external form reads.
func hasCredentialMount(mounts []any) bool {
	for _, raw := range mounts {
		mount, _ := raw.(map[string]any)
		if mount["name"] == "managed-credential" && mount["mountPath"] == "/etc/kos/managed" && mount["readOnly"] == true {
			return true
		}
	}
	return false
}

// shippedKosdDeployment reads the control-plane Deployment kosd ships for
// operators who apply the manifests themselves. It lives in the kosd module the
// release pins, so a new pin brings the changed manifest here.
func shippedKosdDeployment(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	output, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/tsic404/kosd").Output()
	if err != nil {
		t.Fatalf("locate the kosd module: %v", err)
	}
	directory := strings.TrimSpace(string(output))
	content, err := os.ReadFile(filepath.Join(directory, "config", "deploy", "kos-control-plane.yaml"))
	if err != nil {
		t.Fatalf("read kosd's deploy manifest: %v", err)
	}
	decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096)
	for {
		var object map[string]any
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode kosd's deploy manifest: %v", err)
		}
		manifest := &unstructured.Unstructured{Object: object}
		if manifest.GetKind() == "Deployment" && manifest.GetName() == ControlPlaneName {
			return manifest
		}
	}
	t.Fatalf("kosd's deploy manifest carries no %s Deployment", ControlPlaneName)
	return nil
}
