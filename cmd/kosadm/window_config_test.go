package main

import (
	"testing"

	"github.com/tsic404/kosadm/pkg/install"
)

// The formal installation hands the control plane its console origin through
// the deployment environment; neither install form adds a command flag for it
// (KOSD-C-137, ADM-C-54).
func TestPlanReadsConsoleOriginFromEnvironment(t *testing.T) {
	const origin = "https://console.example"
	t.Setenv(install.ConsoleOriginEnv, origin)
	flags := platformFlags{owner: "owner", image: supportedUpgradeControlPlaneImage}
	plan, err := flags.plan(nil)
	if err != nil {
		t.Fatalf("build the upgrade plan: %v", err)
	}
	if plan.ConsoleOrigin != origin {
		t.Fatalf("upgrade plan %s = %q, want %q", install.ConsoleOriginEnv, plan.ConsoleOrigin, origin)
	}

	unset := platformFlags{owner: "owner", image: supportedUpgradeControlPlaneImage}
	t.Setenv(install.ConsoleOriginEnv, "")
	plan, err = unset.plan(nil)
	if err != nil {
		t.Fatalf("build the unset upgrade plan: %v", err)
	}
	if plan.ConsoleOrigin != "" {
		t.Fatalf("unset upgrade plan %s = %q, want unconfigured", install.ConsoleOriginEnv, plan.ConsoleOrigin)
	}
}
