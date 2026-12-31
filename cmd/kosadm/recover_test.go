package main

import (
	"strings"
	"testing"
)

func TestRunInstallRecoverRequiresOperationID(t *testing.T) {
	fakes := newCommandFakes(t, runDiscoveryResources(), renderedListKinds)
	code, _, stderr := runCommand(t, fakes.command, "install", "recover")
	if code != 2 || !strings.Contains(stderr, "--operation-id is required") {
		t.Fatalf("code = %d, stderr = %q", code, stderr)
	}
}

func TestRunInstallRecoverReportsUnrecordedOperation(t *testing.T) {
	fakes := newCommandFakes(t, runDiscoveryResources(), renderedListKinds)
	code, stdout, _ := runCommand(t, fakes.command, "install", "recover",
		"--operation-id", "22222222-2222-4222-8222-222222222222", "--state-root", t.TempDir())
	if code == 0 || !strings.Contains(stdout, "Operation: 22222222-2222-4222-8222-222222222222") {
		t.Fatalf("code = %d, stdout = %q", code, stdout)
	}
}
