package releasepair

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readWorkflow(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", ".github", "workflows", name))
	if err != nil {
		t.Fatalf("resolve workflow path %s: %v", name, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read workflow %s: %v", name, err)
	}
	return string(raw)
}

func assertNoExpressionInRunBlocks(t *testing.T, name, content string) {
	t.Helper()
	lines := strings.Split(content, "\n")
	for index := 0; index < len(lines); index++ {
		trimmed := strings.TrimLeft(lines[index], " ")
		if !strings.HasPrefix(trimmed, "run:") {
			continue
		}
		runIndent := len(lines[index]) - len(trimmed)
		for cursor := index + 1; cursor < len(lines); cursor++ {
			line := lines[cursor]
			if strings.TrimSpace(line) == "" {
				continue
			}
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if indent <= runIndent {
				break
			}
			if strings.Contains(line, "${{") {
				t.Fatalf("%s run block at line %d interpolates an expression into shell text: %q", name, index+1, line)
			}
		}
	}
}

func extractWorkflowStep(t *testing.T, content, name string) string {
	t.Helper()
	marker := "- name: " + name
	start := strings.Index(content, marker)
	if start < 0 {
		t.Fatalf("workflow is missing step %q", name)
	}
	rest := content[start+len(marker):]
	if next := strings.Index(rest, "\n      - "); next >= 0 {
		return content[start : start+len(marker)+next]
	}
	return content[start:]
}

func assertWorkflowDispatchOnly(t *testing.T, name, content string) {
	t.Helper()
	if !strings.Contains(content, "on:\n  workflow_dispatch:") {
		t.Fatalf("%s must be triggered only by workflow_dispatch", name)
	}
	for _, forbidden := range []string{
		"  push:",
		"  pull_request:",
		"  schedule:",
		"  release:",
		"  workflow_run:",
		"  repository_dispatch:",
	} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("%s must not auto-trigger from %q", name, strings.TrimSpace(forbidden))
		}
	}
}

func TestReleasePairWorkflow__admC75TriggerAndPermissionBoundary(t *testing.T) {
	content := readWorkflow(t, "release-pair.yml")
	assertNoExpressionInRunBlocks(t, "release-pair.yml", content)
	assertWorkflowDispatchOnly(t, "release-pair.yml", content)

	for _, required := range []string{
		"source_ref:",
		"RELEASE_ID: ${{ inputs.release_id }}",
		"CONTROL_PLANE_IMAGE: ${{ inputs.control_plane_image }}",
		"RELEASE_MAINTAINERS: ${{ vars.RELEASE_MAINTAINERS }}",
		"ref: ${{ inputs.source_ref }}",
		"fetch-depth: 0",
		"environment: release-publish",
		"RELEASE_ENVIRONMENT: release-publish",
		"RELEASE_ENVIRONMENT_APPROVED: \"true\"",
		"id-token: none",
		"packages: write",
		"contents: read",
	} {
		if !strings.Contains(content, required) {
			t.Fatalf("release-pair.yml is missing %q", required)
		}
	}
	if strings.Contains(content, "inputs.action") || strings.Contains(content, "candidate_digest:") {
		t.Fatal("release-pair.yml must not expose a separate action or candidate_digest dispatch input; publish is one fixed sequence")
	}
	if strings.Contains(content, "contents: write") {
		t.Fatal("release-pair.yml must not request contents write; docs migration is a separate protected workflow")
	}
	fixedPermissions := "permissions:\n  contents: read\n  packages: write\n  id-token: none"
	if !strings.Contains(content, fixedPermissions) {
		t.Fatalf("release-pair.yml must declare the fixed default permissions %q", fixedPermissions)
	}
	if strings.Contains(content, "push") && strings.Contains(content, "ghcr.io/tsic404/kos-control-plane") {
		// The control-plane image is only an input digest; the workflow must
		// never build or republish it.
		if strings.Contains(content, "docker build") || strings.Contains(content, "docker push") {
			t.Fatal("release-pair.yml must never republish the control-plane image or use arbitrary docker push")
		}
	}
}

func TestReleasePairWorkflow__singlePublishJobFixedOrderAndTokenIsolation(t *testing.T) {
	content := readWorkflow(t, "release-pair.yml")
	preflightIndex := strings.Index(content, "  preflight:")
	authorizeIndex := strings.Index(content, "  authorize:")
	publishIndex := strings.Index(content, "  publish:")
	if preflightIndex < 0 || authorizeIndex < 0 || publishIndex < 0 ||
		!(preflightIndex < authorizeIndex && authorizeIndex < publishIndex) {
		t.Fatal("release-pair.yml must run the preflight job before authorize and publish")
	}
	preflightJob := content[preflightIndex:authorizeIndex]
	for _, forbidden := range []string{"secrets.", "GITHUB_TOKEN", "KOS_LEDGER_TOKEN", "KOSADM_DOCS_TOKEN", "packages: write"} {
		if strings.Contains(preflightJob, forbidden) {
			t.Fatalf("preflight job must run credential-free before any token step (found %q)", forbidden)
		}
	}
	for _, required := range []string{
		"- name: Validate all dispatch inputs without credentials",
		"go run ./cmd/releasepair preflight",
		"--release-id \"$RELEASE_ID\"",
		"--control-plane-image \"$CONTROL_PLANE_IMAGE\"",
		"--evidence \"$RUNNER_TEMP/evidence.json\"",
		"--source-ref \"$SOURCE_REF\"",
		"--migration-source-commit \"$MIGRATION_SOURCE_COMMIT\"",
		"--migration-index-sha256 \"$MIGRATION_INDEX_SHA256\"",
	} {
		if !strings.Contains(preflightJob, required) {
			t.Fatalf("preflight job is missing %q", required)
		}
	}
	authorizeJob := content[authorizeIndex:publishIndex]
	if !strings.Contains(authorizeJob, "needs: preflight") {
		t.Fatal("authorize job must need the credential-free preflight")
	}
	if strings.Contains(authorizeJob, "KOS_LEDGER_TOKEN") {
		t.Fatal("authorize preflight job must not receive KOS_LEDGER_TOKEN")
	}
	if strings.Contains(authorizeJob, "KOSADM_DOCS_TOKEN") {
		t.Fatal("authorize preflight job must not receive KOSADM_DOCS_TOKEN")
	}
	if strings.Contains(authorizeJob, "packages: write") {
		t.Fatal("authorize preflight job must not receive packages write")
	}
	if !strings.Contains(content, "needs: authorize") {
		t.Fatal("protected publish job must need the authorize preflight")
	}

	for _, ordered := range []string{
		"- name: Confirm protected publish identity",
		"- name: Build, upload and read back the candidate",
		"- name: Verify and register the accepted candidate",
		"- name: Credential-free formal reader check",
	} {
		if !strings.Contains(content, ordered) {
			t.Fatalf("release-pair.yml is missing ordered step %q", ordered)
		}
	}
	if !(strings.Index(content, "Confirm protected publish identity") <
		strings.Index(content, "Build, upload and read back the candidate") &&
		strings.Index(content, "Build, upload and read back the candidate") <
			strings.Index(content, "Verify and register the accepted candidate") &&
		strings.Index(content, "Verify and register the accepted candidate") <
			strings.Index(content, "Credential-free formal reader check")) {
		t.Fatal("publish job steps must keep the ADM-C-75 fixed order")
	}

	if strings.Count(content, "KOS_LEDGER_TOKEN: ${{ secrets.KOS_LEDGER_TOKEN }}") != 1 {
		t.Fatal("KOS_LEDGER_TOKEN must be injected into exactly one step: the registration step")
	}
	registration := extractWorkflowStep(t, content, "Verify and register the accepted candidate")
	if !strings.Contains(registration, "KOS_LEDGER_TOKEN: ${{ secrets.KOS_LEDGER_TOKEN }}") {
		t.Fatal("KOS_LEDGER_TOKEN must be injected into the registration step")
	}
	if !strings.Contains(registration, "--fail-on-pending") {
		t.Fatal("registration step must fail closed when the ledger baseline moved before registration")
	}

	prepare := extractWorkflowStep(t, content, "Build, upload and read back the candidate")
	if strings.Contains(prepare, "KOS_LEDGER_TOKEN") {
		t.Fatal("prepare step must not receive KOS_LEDGER_TOKEN")
	}
	if !strings.Contains(prepare, "--source-ref \"$SOURCE_REF\"") || !strings.Contains(prepare, "--source-commit") {
		t.Fatal("prepare step must build from the dispatch sourceRef and pin the checked-out source commit")
	}

	formal := extractWorkflowStep(t, content, "Credential-free formal reader check")
	if strings.Contains(formal, "GITHUB_TOKEN") || strings.Contains(formal, "KOS_LEDGER_TOKEN") {
		t.Fatal("formal reader check step must run credential-free (no GITHUB_TOKEN or KOS_LEDGER_TOKEN)")
	}
	if !strings.Contains(formal, "verify-formal") || !strings.Contains(formal, "--expected-ledger-commit") {
		t.Fatal("formal reader check step must verify the registered pair against the expected ledger commit")
	}

	for _, forbidden := range []string{
		"docs/release.md",
		"hack/release.sh",
		"git commit",
		"git push",
	} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("publish workflow must not switch docs or remove the old finalize entry (found %q)", forbidden)
		}
	}
}

func TestReleaseDocsMigrationWorkflow__protectedMinimalWriteAndOldEntryRemoval(t *testing.T) {
	content := readWorkflow(t, "release-docs-migration.yml")
	assertNoExpressionInRunBlocks(t, "release-docs-migration.yml", content)
	assertWorkflowDispatchOnly(t, "release-docs-migration.yml", content)

	for _, required := range []string{
		"formal_evidence:",
		"environment: release-docs-migration",
		"RELEASE_ENVIRONMENT: release-docs-migration",
		"RELEASE_ENVIRONMENT_APPROVED: \"true\"",
		"KOSADM_DOCS_TOKEN: ${{ secrets.KOSADM_DOCS_TOKEN }}",
		"go run ./cmd/releasepair migrate",
		"--formal-evidence \"$RUNNER_TEMP/formal-evidence.json\"",
		"--docs-path docs/release.md",
		"docs/release.md",
		"git add docs/release.md",
		"git commit -m",
		"git push",
		"permissions:\n  contents: read",
		"--local-platform linux/amd64",
	} {
		if !strings.Contains(content, required) {
			t.Fatalf("release-docs-migration.yml is missing %q", required)
		}
	}
	if strings.Contains(content, "KOS_LEDGER_TOKEN") {
		t.Fatal("docs migration workflow must never receive KOS_LEDGER_TOKEN")
	}
	if strings.Contains(content, "contents: write") {
		t.Fatal("docs migration workflow must not grant GITHUB_TOKEN contents write; it uses KOSADM_DOCS_TOKEN for the push")
	}
	if strings.Contains(content, "git add -A") || strings.Contains(content, "git add .") {
		t.Fatal("docs migration must stage only docs/release.md, not the whole tree")
	}
	if !strings.Contains(content, "-- docs/release.md") {
		t.Fatal("docs migration commit must be limited to docs/release.md")
	}
	authorizeIndex := strings.Index(content, "  authorize:")
	migrateIndex := strings.Index(content, "  migrate-docs:")
	if authorizeIndex < 0 || migrateIndex < 0 || !(authorizeIndex < migrateIndex) {
		t.Fatal("release-docs-migration.yml must authorize before the docs-token job")
	}
	authorizeJob := content[authorizeIndex:migrateIndex]
	for _, forbidden := range []string{"KOSADM_DOCS_TOKEN", "KOS_LEDGER_TOKEN", "contents: write"} {
		if strings.Contains(authorizeJob, forbidden) {
			t.Fatalf("migration authorize job must not receive %q", forbidden)
		}
	}
	for _, required := range []string{
		"authorize-actor --source-ref main",
		"go run ./cmd/releasepair verify-formal-evidence",
		"--release-id \"$RELEASE_ID\"",
		"--formal-evidence \"$RUNNER_TEMP/formal-evidence.json\"",
		"--local-platform linux/amd64",
	} {
		if !strings.Contains(authorizeJob, required) {
			t.Fatalf("migration authorize job is missing %q", required)
		}
	}
	migrateJob := content[migrateIndex:]
	if !strings.Contains(migrateJob, "needs: authorize") {
		t.Fatal("docs-token job must need the maintainer and evidence authorize job")
	}
	verifyStep := extractWorkflowStep(t, content, "Verify formal evidence binding without credentials")
	for _, forbidden := range []string{"GITHUB_TOKEN", "KOS_LEDGER_TOKEN", "KOSADM_DOCS_TOKEN", "secrets."} {
		if strings.Contains(verifyStep, forbidden) {
			t.Fatalf("migration formal evidence check must be credential-free (found %q)", forbidden)
		}
	}
}
