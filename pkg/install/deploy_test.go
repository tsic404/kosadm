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

// TestControlPlaneDeploymentCarriesTheTokenTable pins the token-table delivery:
// the control plane must publish the data-plane token table into a writable
// directory it is pointed at, or every app session fails at its first publish.
// The pod's group owns the mounts so the unprivileged process can create the
// table (KOSD-C-14, KOSD-C-85).
func TestControlPlaneDeploymentCarriesTheTokenTable(t *testing.T) {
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
		if !hasArgument(container, "-token-table-dir", TokenTableDirectory) {
			t.Fatalf("%s: args = %v, want -token-table-dir %s", name, container["args"], TokenTableDirectory)
		}
		if !hasArgument(container, "-audit-log", AuditLogPath) {
			t.Fatalf("%s: args = %v, want -audit-log %s", name, container["args"], AuditLogPath)
		}
		mounts, _ := container["volumeMounts"].([]any)
		if !hasWritableMount(mounts, TokenTableVolume, TokenTableDirectory) {
			t.Fatalf("%s: volumeMounts = %v, want %s writable at %s", name, mounts, TokenTableVolume, TokenTableDirectory)
		}
		if !hasReadOnlyMount(mounts, AuditVolume, AuditDirectory) {
			t.Fatalf("%s: volumeMounts = %v, want %s read-only at %s", name, mounts, AuditVolume, AuditDirectory)
		}
		volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
		if err != nil || !hasHostPathVolume(volumes, TokenTableVolume, TokenTableDirectory) {
			t.Fatalf("%s: volumes = %v (%v), want the host token-table directory", name, volumes, err)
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
			t.Fatalf("%s: initContainers = %v (%v), want the token-table preparation", name, initContainers, err)
		}
		preparation, _ := initContainers[0].(map[string]any)
		if preparation["name"] != "prepare-app-tokens" || preparation["image"] != DefaultImage {
			t.Fatalf("%s: init container = %v, want prepare-app-tokens with the control-plane image", name, preparation)
		}
		preparationContext, _ := preparation["securityContext"].(map[string]any)
		if preparationContext["runAsUser"] != int64(0) {
			t.Fatalf("%s: init securityContext = %v, want root: the host directory belongs to root", name, preparationContext)
		}
		preparationMounts, _ := preparation["volumeMounts"].([]any)
		if !hasWritableMount(preparationMounts, TokenTableVolume, TokenTableDirectory) {
			t.Fatalf("%s: init volumeMounts = %v, want %s at %s", name, preparationMounts, TokenTableVolume, TokenTableDirectory)
		}
		command, _ := preparation["command"].([]any)
		if len(command) != 3 || !strings.Contains(command[2].(string), "chown 65532:65532 "+TokenTableDirectory) ||
			!strings.Contains(command[2].(string), "chmod 0755 "+TokenTableDirectory) {
			t.Fatalf("%s: init command = %v, want the directory handed to the image user, world-traversable", name, command)
		}
	}
}

// TestControlPlaneTokenPreparationUsesTheDatabaseOwner pins the identity the
// token directory is handed to when the installation seeded a database: the
// workload runs as the file's owner, not the image's own user, so the
// preparation has to use that account (KOSD-C-14, KOSD-C-85).
func TestControlPlaneTokenPreparationUsesTheDatabaseOwner(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: 1000, GID: 1001},
	}
	deployment := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner", Database: &database}))
	initContainers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "initContainers")
	if err != nil || len(initContainers) != 1 {
		t.Fatalf("initContainers = %v (%v), want the token-table preparation", initContainers, err)
	}
	preparation, _ := initContainers[0].(map[string]any)
	command, _ := preparation["command"].([]any)
	if len(command) != 3 || !strings.Contains(command[2].(string), "chown 1000:1001 "+TokenTableDirectory) {
		t.Fatalf("init command = %v, want the token directory handed to the database owner", command)
	}
}

// TestTokenPreparationMakesTheDirectoryReadable proves the rendered preparation
// does what both sides need: the workload's account owns the directory and can
// publish the table, while the data plane mounts the same directory under
// another account and has to traverse it and read the world-readable file. The
// test runs the rendered command with the fixed directory replaced by a
// temporary one and the owner replaced by this test's account, because an
// unprivileged test cannot chown to the image user (KOSD-C-14, KOSD-C-85).
func TestTokenPreparationMakesTheDirectoryReadable(t *testing.T) {
	database := DatabaseDelivery{
		Path:  "/var/lib/kosd/kos.db",
		Node:  "node-a",
		Owner: DatabaseIdentity{UID: int64(os.Getuid()), GID: int64(os.Getgid())},
	}
	deployment := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner", Database: &database}))
	initContainers, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "initContainers")
	if err != nil || len(initContainers) != 1 {
		t.Fatalf("initContainers = %v (%v), want the token-table preparation", initContainers, err)
	}
	preparation, _ := initContainers[0].(map[string]any)
	command, _ := preparation["command"].([]any)
	directory := filepath.Join(t.TempDir(), "app-tokens")
	script := strings.ReplaceAll(command[2].(string), TokenTableDirectory, directory)
	if output, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("run the token-table preparation: %v\n%s", err, output)
	}
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatalf("read the prepared directory: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o755 {
		t.Fatalf("prepared directory mode = %04o, want 0755: the data plane's account is neither owner nor group member", mode)
	}
	if mode := info.Mode().Perm(); mode&0o005 != 0o005 {
		t.Fatalf("prepared directory mode = %04o, want other read and traverse for the data plane", mode)
	}
	path := filepath.Join(directory, "tokens.json")
	table, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("create the token table in the prepared directory: %v", err)
	}
	if _, err := table.WriteString(`{"tokens":[]}`); err != nil {
		t.Fatalf("write the token table: %v", err)
	}
	if err := table.Close(); err != nil {
		t.Fatalf("close the token table: %v", err)
	}
	published, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the token table: %v", err)
	}
	if string(published) != `{"tokens":[]}` {
		t.Fatalf("token table = %q, want the published content", published)
	}
}

// TestControlPlaneDeploymentMatchesTheKosdManifest pins this package's copy of
// the control-plane workload to the manifest the kernel ships: an installation
// and a kubectl apply of kosd's deploy manifest must put one workload shape in
// the cluster. A change on the kernel side fails here instead of leaving two
// shapes to drift apart (ADM-C-54, KOSD-C-17).
//
// Two differences are deliberate. The bare manifest keeps the database on the
// state claim, while a plan that seeds no database keeps the image's own
// database: installation renders no claim delivery, because a plan must stay
// deployable where no provisioner exists. And the install path adds one init
// container the bare manifest cannot carry: the token directory is a hostPath,
// and fsGroup does not change a hostPath's owner, so the installation hands it
// to the workload's account before the process starts (KOSD-C-14, KOSD-C-85).
// Everything else has to match.
func TestControlPlaneDeploymentMatchesTheKosdManifest(t *testing.T) {
	shipped := shippedKosdDeployment(t)
	rendered := deploymentDocument(t, renderedControlPlane(t, Plan{Mode: ModeExisting, Owner: "owner"}))
	if _, found, err := unstructured.NestedFieldNoCopy(rendered.Object, "spec", "template", "spec", "initContainers"); err != nil || !found {
		t.Fatalf("the rendered workload carries no token-table preparation (%v)", err)
	}
	unstructured.RemoveNestedField(rendered.Object, "spec", "template", "spec", "initContainers")
	if _, found, err := unstructured.NestedFieldNoCopy(shipped.Object, "spec", "template", "spec", "initContainers"); err != nil || found {
		t.Fatalf("kosd's deploy manifest carries initContainers = %v (%v), want the bare workload shape", found, err)
	}
	stripStateClaimDelivery(t, shipped)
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
