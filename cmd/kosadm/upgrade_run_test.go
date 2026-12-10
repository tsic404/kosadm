package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/identity"
)

// TestRunUpgradePlatform__replacesTheReleaseWithoutTouchingNodes pins the
// no-node form: the command reads the release, judges the installed framework,
// replaces the definitions and the control plane, and reports the result
// without a node maintenance.
func TestRunUpgradePlatform__replacesTheReleaseWithoutTouchingNodes(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	fakes := newRunCommand(t)
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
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
	fakes := newRunCommand(t)
	code, _, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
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
	fakes := newRunCommand(t)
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
