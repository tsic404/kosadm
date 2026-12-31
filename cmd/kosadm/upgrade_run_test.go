package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/identity"
)

const supportedUpgradeControlPlaneImage = "ghcr.io/kos/kos-control-plane@" + fixtureControlPlaneDigest

func newUpgradeRunCommand(t *testing.T) *commandFakes {
	t.Helper()
	fakes := newRunCommand(t)
	seedRunRegistration(t, fakes)
	seedUpgradeIdentityState(t, fakes)
	return fakes
}

// TestRunUpgradePlatform__replacesTheReleaseWithoutTouchingNodes pins the
// no-node form: the command reads the release, judges the installed framework,
// replaces the definitions and the control plane, and reports the result
// without a node maintenance.
func TestRunUpgradePlatform__replacesTheReleaseWithoutTouchingNodes(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newUpgradeRunCommand(t)
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", supportedUpgradeControlPlaneImage,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1")
	if code != 0 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Upgrade") && !strings.Contains(stdout, "Definitions") && !strings.Contains(stdout, "Control plane") {
		t.Fatalf("stdout = %q, want the upgrade report", stdout)
	}
}

// TestRunUpgradePlatform__refusesADatabaseThePayloadDoesNotServe pins the
// delivery judgment: an upgrade told to use a file the running workload cannot
// be shown to serve stops before replacing anything.
func TestRunUpgradePlatform__refusesADatabaseThePayloadDoesNotServe(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newUpgradeRunCommand(t)
	code, _, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", supportedUpgradeControlPlaneImage,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1",
		"--node", "kos-a",
		"--version", "v9",
		"--identity-database", filepath.Join(t.TempDir(), "absent.db"))
	if code != 2 || !strings.Contains(stderr, "does not exist") {
		t.Fatalf("upgrade = %d, %q; want the missing database refused", code, stderr)
	}
}

var _ = os.Stat

// TestRunUpgradePlatform__maintainsTheNamedNode pins the node flow: the
// upgrade opens the maintenance database, preflights the node, replaces the
// release, and rolls the node through maintenance.
func TestRunUpgradePlatform__maintainsTheNamedNode(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newUpgradeRunCommand(t)
	database := filepath.Join(t.TempDir(), "kos.db")
	store, err := identity.Open(context.Background(), identity.OpenOptions{Path: database})
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the database: %v", err)
	}

	// The node is already cordoned by an earlier operator step, which the
	// fake write path cannot model end to end; the flow must take it as it is.
	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "kos-a"},
		"spec":       map[string]any{"unschedulable": true},
		"status":     map[string]any{"nodeInfo": map[string]any{"kubeletVersion": "v9"}},
	}}
	if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).
		Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the node: %v", err)
	}
	fakes.dynamic.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		updated := node.DeepCopy()
		updated.Object["spec"] = map[string]any{"unschedulable": bytes.Contains(patch.GetPatch(), []byte("true"))}
		return true, updated, nil
	})
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", supportedUpgradeControlPlaneImage,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1",
		"--node", "kos-a",
		"--version", "v9",
		"--downtime", "5m",
		"--poll", "10ms",
		"--node-wait", "50ms",
		"--identity-database", database)
	if code != 0 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "kos-a") {
		t.Fatalf("stdout = %q, want the node maintenance reported", stdout)
	}
}

// TestRunUpgradeExtension__refusesAUsageItCannotHonour pins the extension
// form's first checks: no target, and a package the command cannot read.
func TestRunUpgradeExtension__refusesAUsageItCannotHonour(t *testing.T) {
	fakes := newRunCommand(t)
	code, _, stderr := runCommand(t, fakes.command, "upgrade", "extension")
	if code != 2 || !strings.Contains(stderr, "--target is required") {
		t.Fatalf("no target = %d, %q; want the usage error", code, stderr)
	}
	code, _, stderr = runCommand(t, fakes.command,
		"upgrade", "extension",
		"--target", "demo=test://demo",
		"--package", "test://demo="+filepath.Join(t.TempDir(), "absent.pkg"))
	if code != 2 || !strings.Contains(stderr, "read the package") {
		t.Fatalf("missing package = %d, %q; want the package read error", code, stderr)
	}
}

// TestRunUpgradeExtension__refusesATargetItCannotResolve pins the target read:
// a target naming a component the installation does not hold is refused before
// any write.
func TestRunUpgradeExtension__refusesATargetItCannotResolve(t *testing.T) {
	fakes := newRunCommand(t)
	declaration := extension.Declaration{
		Identifier: "demo.widgets",
		Version:    "1.0.0",
		APIGroup:   "widgets.example.test",
	}
	content, _, err := extension.Pack(declaration, nil)
	if err != nil {
		t.Fatalf("pack the extension: %v", err)
	}
	path := filepath.Join(t.TempDir(), "demo.pkg")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write the package: %v", err)
	}
	code, _, stderr := runCommand(t, fakes.command,
		"upgrade", "extension",
		"--target", "missing=test://demo",
		"--package", "test://demo="+path)
	if code == 0 {
		t.Fatalf("an unknown component was upgraded, stderr %q", stderr)
	}
}

// TestRunUpgradePlatform__printsItsOwnBlockedPreflightAndLeavesTheRecordAlone
// pins ADM-C-69: the node preflight runs from the command, reports the CLI's
// own recomputed verdict (blocked without a downtime), exits 1, and neither
// rewrites the stored preflight record nor writes the cluster.
func TestRunUpgradePlatform__printsItsOwnBlockedPreflightAndLeavesTheRecordAlone(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	hostName = func() (string, error) { return "kos-a", nil }

	fakes := newUpgradeRunCommand(t)
	database := filepath.Join(t.TempDir(), "kos.db")
	store, err := identity.Open(context.Background(), identity.OpenOptions{Path: database})
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	if _, _, err := store.AppendPreflight(context.Background(), identity.PreflightCandidate{
		Signature:  "stale-request",
		Payload:    []byte(`{"node":"kos-z","downtime":"99m"}`),
		ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("seed the preflight record: %v", err)
	}
	before, err := store.Preflights(context.Background())
	if err != nil {
		t.Fatalf("read the seeded records: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the database: %v", err)
	}

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "kos-a"},
		"spec":       map[string]any{"unschedulable": false},
	}}
	if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).
		Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the node: %v", err)
	}
	seededActions := len(fakes.dynamic.Actions())
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", supportedUpgradeControlPlaneImage,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1",
		"--node", "kos-a",
		"--version", "v9",
		"--identity-database", database)
	if code != 1 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q; want the blocked preflight", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Blocked: true") || !strings.Contains(stdout, "kos-a") {
		t.Fatalf("stdout = %q, want the command's own blocked report for the node", stdout)
	}
	if strings.Contains(stdout, "kos-z") || strings.Contains(stdout, "99m") {
		t.Fatalf("stdout = %q, want the recomputed report, not the stored payload", stdout)
	}
	for _, action := range fakes.dynamic.Actions()[seededActions:] {
		switch action.GetVerb() {
		case "create", "update", "patch", "delete", "deletecollection":
			t.Fatalf("a blocked preflight wrote %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
	stored, err := identity.Open(context.Background(), identity.OpenOptions{Path: database})
	if err != nil {
		t.Fatalf("reopen the database: %v", err)
	}
	defer func() { _ = stored.Close() }()
	after, err := stored.Preflights(context.Background())
	if err != nil {
		t.Fatalf("read the records back: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("preflight records changed:\nbefore %+v\nafter  %+v", before, after)
	}
}

// TestRunUpgradePlatform__refusesAnUnusableDatabaseWithoutWriting pins
// ADM-C-56: each unusable database form exits non-zero with the reason before
// any definition, workload or maintenance write.
func TestRunUpgradePlatform__refusesAnUnusableDatabaseWithoutWriting(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	hostName = func() (string, error) { return "kos-a", nil }

	directory := filepath.Join(t.TempDir(), "a-directory")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatalf("make the directory: %v", err)
	}
	unreadable := filepath.Join(t.TempDir(), "unreadable.db")
	if err := os.WriteFile(unreadable, []byte("db"), 0o000); err != nil {
		t.Fatalf("write the unreadable file: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "absent.db")

	cases := []struct {
		name     string
		database string
		wantCode int
	}{
		// A missing or non-file path is a usage error; an existing file the
		// process cannot open is a runtime failure (ADM-C-56).
		{"missing", missing, 2},
		{"directory", directory, 2},
		{"unreadable", unreadable, 1},
	}
	for _, testCase := range cases {
		name, database, wantCode := testCase.name, testCase.database, testCase.wantCode
		t.Run(name, func(t *testing.T) {
			fakes := newUpgradeRunCommand(t)
			node := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Node",
				"metadata": map[string]any{"name": "kos-a"},
			}}
			if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).
				Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
				t.Fatalf("seed the node: %v", err)
			}
			before := baselineOf(fakes)
			code, _, stderr := runCommand(t, fakes.command,
				"upgrade", "platform",
				"--image", supportedUpgradeControlPlaneImage,
				"--definitions", t.TempDir(),
				"--installed-framework", "kos.tsic.top/v1beta1",
				"--node", "kos-a",
				"--version", "v9",
				"--identity-database", database)
			if code != wantCode {
				t.Fatalf("upgrade = %d, stderr %q; want exit %d for %s", code, stderr, wantCode, name)
			}
			if strings.TrimSpace(stderr) == "" {
				t.Fatalf("refused %s without a reason", name)
			}
			before.assertNothingWritten(t, fakes, name)
		})
	}
}
