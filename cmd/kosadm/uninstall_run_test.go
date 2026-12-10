package main

import (
	"strings"
	"testing"
)

// TestRunUninstall__printsAllSixLeftoverCategories pins the command output: a
// completed uninstall prints the finish time and every category, including the
// empty ones.
func TestRunUninstall__printsAllSixLeftoverCategories(t *testing.T) {
	fakes := newRunCommand(t)
	code, stdout, stderr := runCommand(t, fakes.command, "uninstall", "--data", "retain")
	if code != 0 {
		t.Fatalf("uninstall = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "Finished: ") || !strings.Contains(stdout, "Leftovers:") {
		t.Fatalf("stdout = %q, want the finished manifest", stdout)
	}
	for _, category := range []string{
		"released-claim", "persistent-volume", "instance",
		"cluster-permission", "adoption-snapshot", "extension-data",
	} {
		if !strings.Contains(stdout, "  "+category+": ") {
			t.Fatalf("stdout = %q, want the %s category", stdout, category)
		}
	}
}
