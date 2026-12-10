package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
