package releasepair

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (f *commandFixture) releaseArgs(command, releaseID, controlPlane, evidence string) []string {
	args := []string{
		command,
		"--release-id", releaseID,
		"--control-plane-image", controlPlane,
		"--evidence", evidence,
		"--baseline-index", f.baseline,
		"--source", "/tmp/source",
		"--source-ref", "main",
		"--local-platform", "linux/amd64",
	}
	return append(args, f.migrationFlags()...)
}

func (f *commandFixture) run(t *testing.T, command string, args []string) (int, summary, string) {
	t.Helper()
	f.stdout.Reset()
	f.stderr.Reset()
	f.setLedgerMode(command)
	outputPath := filepath.Join(t.TempDir(), "summary.json")
	args = append(append([]string(nil), args...), "--output", outputPath)
	code := RunCommand(args, f.streams)
	output := f.stdout.String() + f.stderr.String()
	if code != 0 {
		return code, summary{}, output
	}
	return code, f.readSummary(t, outputPath), output
}

// registerPairAndFormalEvidence prepares and registers one pair, then runs
// the credential-free formal reader check to produce real formal evidence.
func (f *commandFixture) registerPairAndFormalEvidence(t *testing.T, releaseID, controlPlane, evidencePath string) (summary, FormalEvidence, string) {
	t.Helper()
	oldToken := f.env["GITHUB_TOKEN"]
	oldLedger := f.env["KOS_LEDGER_TOKEN"]
	oldRequire := f.github.requireToken
	defer func() {
		f.env["GITHUB_TOKEN"] = oldToken
		f.env["KOS_LEDGER_TOKEN"] = oldLedger
		f.github.requireToken = oldRequire
	}()
	prepareArgs := f.releaseArgs("prepare", releaseID, controlPlane, evidencePath)
	code, prepared, output := f.run(t, "prepare", prepareArgs)
	if code != 0 {
		t.Fatalf("prepare failed: %s", output)
	}
	promoteArgs := f.releaseArgs("promote", releaseID, controlPlane, evidencePath)
	promoteArgs = append(promoteArgs, "--candidate-digest", prepared.CandidateDigest, "--fail-on-pending")
	code, promoted, output := f.run(t, "promote", promoteArgs)
	if code != 0 {
		t.Fatalf("promote failed: %s", output)
	}
	f.env["GITHUB_TOKEN"] = ""
	f.env["KOS_LEDGER_TOKEN"] = ""
	f.github.requireToken = ""
	formalPath := filepath.Join(t.TempDir(), "formal-evidence.json")
	formalArgs := []string{
		"verify-formal",
		"--release-id", releaseID,
		"--control-plane-image", controlPlane,
		"--candidate-digest", prepared.CandidateDigest,
		"--expected-ledger-commit", promoted.LedgerCommit,
		"--formal-evidence", formalPath,
		"--local-platform", "linux/amd64",
	}
	code, formalSummary, output := f.run(t, "verify-formal", formalArgs)
	if code != 0 {
		t.Fatalf("verify-formal failed: %s", output)
	}
	if !formalSummary.Formal || formalSummary.LedgerCommit != promoted.LedgerCommit {
		t.Fatalf("formal summary = %+v", formalSummary)
	}
	rawEvidence, err := os.ReadFile(formalPath)
	if err != nil {
		t.Fatalf("read formal evidence: %v", err)
	}
	var evidence FormalEvidence
	if err := json.Unmarshal(rawEvidence, &evidence); err != nil {
		t.Fatalf("decode formal evidence: %v", err)
	}
	return promoted, evidence, formalPath
}

func TestRunCommand__admC75PreparePromoteAndCredentialFreeFormalCheck(t *testing.T) {
	fixture := newCommandFixture(t)
	prepareArgs := fixture.releaseArgs("prepare", "v0.1.0", fixture.control.reference, fixture.evidence)
	code, prepared, output := fixture.run(t, "prepare", prepareArgs)
	if code != 0 {
		t.Fatalf("prepare failed: %s", output)
	}
	if prepared.ReleaseID != "v0.1.0" || !isDigestText(prepared.CandidateDigest) ||
		prepared.Publisher.Actor != "push-user" || prepared.Publisher.Environment != "release-publish" ||
		!prepared.Publisher.Approved || !prepared.Rebuilt || prepared.Existing {
		t.Fatalf("prepared summary = %+v", prepared)
	}
	if !strings.Contains(output, "candidateDigest: "+prepared.CandidateDigest) {
		t.Fatalf("prepare output = %q", output)
	}

	promoteArgs := fixture.releaseArgs("promote", "v0.1.0", fixture.control.reference, fixture.evidence)
	promoteArgs = append(promoteArgs, "--candidate-digest", prepared.CandidateDigest, "--fail-on-pending")
	code, promoted, output := fixture.run(t, "promote", promoteArgs)
	if code != 0 {
		t.Fatalf("promote failed: %s", output)
	}
	if promoted.PromotedDigest != prepared.CandidateDigest || promoted.LedgerCommit == "" ||
		promoted.LedgerParentCommit == "" || promoted.Idempotent || promoted.Pending {
		t.Fatalf("promoted summary = %+v", promoted)
	}
	head, err := fixture.github.store().ReadHead()
	if err != nil {
		t.Fatalf("read ledger head: %v", err)
	}
	if bound, found := head.Ledger.Find("v0.1.0"); !found || bound != prepared.CandidateDigest {
		t.Fatalf("ledger binding = %q, %v", bound, found)
	}
	if head.Commit != promoted.LedgerCommit {
		t.Fatalf("ledger head = %q, promoted ledgerCommit = %q", head.Commit, promoted.LedgerCommit)
	}

	// The formal reader check is credential-free: clear both tokens and run
	// the same command surface the workflow's final step uses.
	fixture.env["GITHUB_TOKEN"] = ""
	fixture.env["KOS_LEDGER_TOKEN"] = ""
	fixture.github.requireToken = ""
	formalEvidencePath := filepath.Join(t.TempDir(), "formal-evidence.json")
	formalArgs := []string{
		"verify-formal",
		"--release-id", "v0.1.0",
		"--control-plane-image", fixture.control.reference,
		"--candidate-digest", prepared.CandidateDigest,
		"--expected-ledger-commit", promoted.LedgerCommit,
		"--formal-evidence", formalEvidencePath,
		"--local-platform", "linux/amd64",
	}
	code, formal, output := fixture.run(t, "verify-formal", formalArgs)
	if code != 0 {
		t.Fatalf("verify-formal failed: %s", output)
	}
	if !formal.Formal || formal.Reader.ManifestDigest != prepared.CandidateDigest ||
		formal.Reader.LedgerCommit != promoted.LedgerCommit || formal.LedgerCommit != promoted.LedgerCommit {
		t.Fatalf("formal summary = %+v", formal)
	}
	rawEvidence, err := os.ReadFile(formalEvidencePath)
	if err != nil {
		t.Fatalf("read formal evidence: %v", err)
	}
	var evidence FormalEvidence
	if err := json.Unmarshal(rawEvidence, &evidence); err != nil {
		t.Fatalf("decode formal evidence: %v", err)
	}
	if evidence.ReleaseID != "v0.1.0" || evidence.ControlPlaneImage != fixture.control.reference ||
		evidence.ManifestDigest != prepared.CandidateDigest || evidence.LedgerCommit != promoted.LedgerCommit {
		t.Fatalf("formal evidence = %+v", evidence)
	}

	// Re-running promote for the same release ID and digest is idempotent.
	fixture.env["GITHUB_TOKEN"] = "test-token"
	fixture.setLedgerMode("promote")
	code, again, output := fixture.run(t, "promote", promoteArgs)
	if code != 0 {
		t.Fatalf("idempotent promote failed: %s", output)
	}
	if !again.Idempotent || again.PromotedDigest != prepared.CandidateDigest || again.LedgerCommit != promoted.LedgerCommit {
		t.Fatalf("idempotent promote summary = %+v", again)
	}
}

func TestRunCommand__admC75SameReleaseIDDifferentDigestIsConflict(t *testing.T) {
	fixture := newCommandFixture(t)
	other := seedControlPlane(t, fixture.registry, "command-conflict")
	otherEvidence := writeEvidenceFile(t, EvidenceDocument{Target: other.evidence})

	firstArgs := fixture.releaseArgs("prepare", "v0.1.0", fixture.control.reference, fixture.evidence)
	code, first, output := fixture.run(t, "prepare", firstArgs)
	if code != 0 {
		t.Fatalf("first prepare failed: %s", output)
	}
	secondArgs := fixture.releaseArgs("prepare", "v0.1.0", other.reference, otherEvidence)
	code, second, output := fixture.run(t, "prepare", secondArgs)
	if code != 0 {
		t.Fatalf("second prepare failed: %s", output)
	}
	if first.CandidateDigest == second.CandidateDigest {
		t.Fatalf("different control-plane candidates produced the same digest %q", first.CandidateDigest)
	}

	promoteFirst := fixture.releaseArgs("promote", "v0.1.0", fixture.control.reference, fixture.evidence)
	promoteFirst = append(promoteFirst, "--candidate-digest", first.CandidateDigest, "--fail-on-pending")
	code, _, output = fixture.run(t, "promote", promoteFirst)
	if code != 0 {
		t.Fatalf("first promote failed: %s", output)
	}

	promoteSecond := fixture.releaseArgs("promote", "v0.1.0", other.reference, otherEvidence)
	promoteSecond = append(promoteSecond, "--candidate-digest", second.CandidateDigest, "--fail-on-pending")
	code, _, output = fixture.run(t, "promote", promoteSecond)
	if code != 1 || !strings.Contains(output, "ReleaseIdConflict") {
		t.Fatalf("conflicting promote code = %d, output = %q", code, output)
	}
}

func TestRunCommand__admC75AuthorizeAndSecretBoundaries(t *testing.T) {
	fixture := newCommandFixture(t)
	fixture.env["KOS_LEDGER_TOKEN"] = ""
	fixture.github.requireToken = ""
	fixture.stdout.Reset()
	fixture.stderr.Reset()
	code := RunCommand([]string{"authorize-actor", "--source-ref", "main"}, fixture.streams)
	if code != 0 || !strings.Contains(fixture.stdout.String(), "publisher: push-user (allowlist)") {
		t.Fatalf("authorize-actor code = %d, stdout = %q, stderr = %q", code, fixture.stdout.String(), fixture.stderr.String())
	}

	fixture.env["RELEASE_MAINTAINERS"] = "someone-else"
	fixture.streams.CheckMaintainer = func(string) (string, error) { return "write", nil }
	fixture.stdout.Reset()
	fixture.stderr.Reset()
	code = RunCommand([]string{"authorize-actor", "--source-ref", "main"}, fixture.streams)
	if code != 1 || !strings.Contains(fixture.stderr.String(), "ReleaseMaintainerUnauthorized") {
		t.Fatalf("unauthorized authorize-actor code = %d, stderr = %q", code, fixture.stderr.String())
	}

	fixture.env["RELEASE_MAINTAINERS"] = "push-user"
	fixture.env["RELEASE_ENVIRONMENT_APPROVED"] = "false"
	fixture.stdout.Reset()
	fixture.stderr.Reset()
	code = RunCommand([]string{"authorize", "--source-ref", "main"}, fixture.streams)
	if code != 1 || !strings.Contains(fixture.stderr.String(), "protected approval") {
		t.Fatalf("unapproved authorize code = %d, stderr = %q", code, fixture.stderr.String())
	}
	fixture.env["RELEASE_ENVIRONMENT_APPROVED"] = "true"

	// prepare must refuse the ledger credential even if the actor is approved.
	fixture.env["KOS_LEDGER_TOKEN"] = "ledger-token"
	fixture.stdout.Reset()
	fixture.stderr.Reset()
	prepareArgs := fixture.releaseArgs("prepare", "v0.1.0", fixture.control.reference, fixture.evidence)
	code = RunCommand(append(prepareArgs, "--output", filepath.Join(t.TempDir(), "summary.json")), fixture.streams)
	if code != 1 || !strings.Contains(fixture.stderr.String(), "must not run with KOS_LEDGER_TOKEN") {
		t.Fatalf("prepare with ledger token code = %d, stderr = %q", code, fixture.stderr.String())
	}

	// verify-formal must refuse both credentials.
	fixture.env["KOS_LEDGER_TOKEN"] = ""
	fixture.env["GITHUB_TOKEN"] = "test-token"
	fixture.stdout.Reset()
	fixture.stderr.Reset()
	formalArgs := []string{
		"verify-formal",
		"--release-id", "v0.1.0",
		"--control-plane-image", fixture.control.reference,
		"--candidate-digest", digestFilled("a"),
		"--formal-evidence", filepath.Join(t.TempDir(), "formal-evidence.json"),
	}
	code = RunCommand(formalArgs, fixture.streams)
	if code != 1 || !strings.Contains(fixture.stderr.String(), "credential-free") {
		t.Fatalf("verify-formal with token code = %d, stderr = %q", code, fixture.stderr.String())
	}
}

func TestRunCommand__admC75PreflightValidatesAllInputsWithoutCredentials(t *testing.T) {
	fixture := newCommandFixture(t)
	fixture.env["GITHUB_TOKEN"] = ""
	fixture.env["KOS_LEDGER_TOKEN"] = ""
	fixture.env["KOSADM_DOCS_TOKEN"] = ""
	githubRequests := len(fixture.github.requestLog())
	registryRequests := len(fixture.registry.requestLog())
	fixture.streams.NewRegistry = func(token, actor string) *RegistryClient {
		t.Fatalf("preflight opened a registry client (%q, %q)", token, actor)
		return nil
	}
	fixture.streams.NewLedger = func(token, apiBase string) *GitHubLedgerStore {
		t.Fatalf("preflight opened a ledger client (%q, %q)", token, apiBase)
		return nil
	}
	runPreflight := func(args ...string) (int, string) {
		fixture.stdout.Reset()
		fixture.stderr.Reset()
		code := RunCommand(args, fixture.streams)
		return code, fixture.stdout.String() + fixture.stderr.String()
	}
	withOutput := func(args []string) []string {
		return append(args, "--output", filepath.Join(t.TempDir(), "preflight.json"))
	}
	valid := withOutput(fixture.releaseArgs("preflight", "v0.1.0", fixture.control.reference, fixture.evidence))
	code, output := runPreflight(valid...)
	if code != 0 {
		t.Fatalf("preflight code = %d, output = %q", code, output)
	}
	if len(fixture.github.requestLog()) != githubRequests || len(fixture.registry.requestLog()) != registryRequests {
		t.Fatalf("preflight performed registry/ledger requests: github=%v registry=%v", fixture.github.requestLog(), fixture.registry.requestLog())
	}
	for _, key := range []string{"GITHUB_TOKEN", "KOS_LEDGER_TOKEN", "KOSADM_DOCS_TOKEN"} {
		fixture.env[key] = "forbidden-token"
		code, output := runPreflight(valid...)
		if code != 1 || !strings.Contains(output, "credential-free") {
			t.Fatalf("preflight with %s code = %d, output = %q", key, code, output)
		}
		fixture.env[key] = ""
	}

	withArg := func(args []string, flag, value string) []string {
		updated := append([]string(nil), args...)
		for index := 0; index+1 < len(updated); index++ {
			if updated[index] == flag {
				updated[index+1] = value
			}
		}
		return updated
	}
	missingPair := withOutput(withArg(fixture.releaseArgs("preflight", "v0.1.0", fixture.control.reference, fixture.evidence), "--migration-index-sha256", ""))
	badSyntax := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badSyntax, []byte(`{"target":{}}`), 0o600); err != nil {
		t.Fatalf("write bad evidence: %v", err)
	}
	mismatchedTarget := fixture.control.evidence
	mismatchedTarget.Digest = digestFilled("c")
	mismatchedEvidence := writeEvidenceFile(t, EvidenceDocument{Target: mismatchedTarget})
	unsupportedTarget := fixture.control.evidence
	unsupportedTarget.Supported = false
	unsupportedEvidence := writeEvidenceFile(t, EvidenceDocument{Target: unsupportedTarget})
	missingNegative := fixture.control.evidence
	missingNegative.Platforms = append([]PlatformEvidence(nil), fixture.control.evidence.Platforms...)
	missingNegative.Platforms[0].Negative = false
	missingNegativeEvidence := writeEvidenceFile(t, EvidenceDocument{Target: missingNegative})
	duplicateMigrated := writeEvidenceFile(t, EvidenceDocument{
		Target:   fixture.control.evidence,
		Migrated: []CapabilityEvidence{fixture.control.evidence},
	})
	validBase := func() []string {
		return withOutput(fixture.releaseArgs("preflight", "v0.1.0", fixture.control.reference, fixture.evidence))
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"invalid release id", withOutput(fixture.releaseArgs("preflight", "bad id", fixture.control.reference, fixture.evidence)), "--release-id"},
		{"invalid control plane", withOutput(fixture.releaseArgs("preflight", "v0.1.0", "ghcr.io/tsic404/kos-control-plane:latest", fixture.evidence)), "--control-plane-image"},
		{"missing migration pair", missingPair, "must be supplied together"},
		{"invalid migration commit", withOutput(withArg(validBase(), "--migration-source-commit", "abc")), "full 40-character"},
		{"invalid migration sha", withOutput(withArg(validBase(), "--migration-index-sha256", "xyz")), "64 lowercase hex"},
		{"invalid source ref", withOutput(withArg(validBase(), "--source-ref", "-bad")), "checkout-able git ref"},
		{"invalid evidence json", withOutput(fixture.releaseArgs("preflight", "v0.1.0", fixture.control.reference, badSyntax)), "evidence"},
		{"mismatched target digest", withOutput(fixture.releaseArgs("preflight", "v0.1.0", fixture.control.reference, mismatchedEvidence)), "does not name the target control plane"},
		{"unsupported target", withOutput(fixture.releaseArgs("preflight", "v0.1.0", fixture.control.reference, unsupportedEvidence)), "not proven supported"},
		{"missing negative observation", withOutput(fixture.releaseArgs("preflight", "v0.1.0", fixture.control.reference, missingNegativeEvidence)), "lacks the positive or negative"},
		{"duplicate migrated digest", withOutput(fixture.releaseArgs("preflight", "v0.1.0", fixture.control.reference, duplicateMigrated)), "more than once"},
	}
	for _, testCase := range cases {
		code, output := runPreflight(testCase.args...)
		if code == 0 || !strings.Contains(output, testCase.want) {
			t.Fatalf("%s preflight code = %d, output = %q, want %q", testCase.name, code, output, testCase.want)
		}
	}
}

func TestRunCommand__admC75VerifyFormalEvidenceRejectsForgedAndCredentials(t *testing.T) {
	fixture := newCommandFixture(t)
	_, evidence, formalPath := fixture.registerPairAndFormalEvidence(t, "v0.1.0", fixture.control.reference, fixture.evidence)
	fixture.env["GITHUB_TOKEN"] = ""
	fixture.env["KOS_LEDGER_TOKEN"] = ""
	fixture.env["KOSADM_DOCS_TOKEN"] = ""
	runVerify := func(args ...string) (int, string) {
		fixture.stdout.Reset()
		fixture.stderr.Reset()
		code := RunCommand(args, fixture.streams)
		return code, fixture.stdout.String() + fixture.stderr.String()
	}
	outputPath := filepath.Join(t.TempDir(), "verify.json")
	code, output := runVerify(
		"verify-formal-evidence",
		"--release-id", "v0.1.0",
		"--formal-evidence", formalPath,
		"--local-platform", "linux/amd64",
		"--output", outputPath,
	)
	if code != 0 {
		t.Fatalf("verify-formal-evidence code = %d, output = %q", code, output)
	}
	verified := fixture.readSummary(t, outputPath)
	if !verified.Formal || verified.FormalEvidence != evidence || verified.LedgerCommit != evidence.LedgerCommit ||
		verified.CandidateDigest != evidence.ManifestDigest {
		t.Fatalf("verify-formal-evidence summary = %+v", verified)
	}
	for _, key := range []string{"GITHUB_TOKEN", "KOS_LEDGER_TOKEN", "KOSADM_DOCS_TOKEN"} {
		fixture.env[key] = "forbidden-token"
		code, output := runVerify("verify-formal-evidence", "--release-id", "v0.1.0", "--formal-evidence", formalPath, "--local-platform", "linux/amd64")
		if code != 1 || !strings.Contains(output, "credential-free") {
			t.Fatalf("verify-formal-evidence with %s code = %d, output = %q", key, code, output)
		}
		fixture.env[key] = ""
	}
	writeFormal := func(mutate func(*FormalEvidence)) string {
		forged := evidence
		mutate(&forged)
		raw, err := json.Marshal(forged)
		if err != nil {
			t.Fatalf("marshal forged evidence: %v", err)
		}
		path := filepath.Join(t.TempDir(), "formal-evidence.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("write forged evidence: %v", err)
		}
		return path
	}
	forgedCases := []struct {
		name string
		path string
		want string
	}{
		{"wrong release id", writeFormal(func(item *FormalEvidence) { item.ReleaseID = "v0.2.0" }), "does not match --release-id"},
		{"wrong control plane", writeFormal(func(item *FormalEvidence) {
			item.ControlPlaneImage = "ghcr.io/tsic404/kos-control-plane@" + digestFilled("7")
		}), "targets"},
		{"wrong manifest digest", writeFormal(func(item *FormalEvidence) { item.ManifestDigest = digestFilled("f") }), "reader read candidate"},
		{"missing ledger commit", writeFormal(func(item *FormalEvidence) { item.LedgerCommit = strings.Repeat("c", 40) }), "reader read ledger commit"},
	}
	for _, testCase := range forgedCases {
		code, output := runVerify(
			"verify-formal-evidence",
			"--release-id", "v0.1.0",
			"--formal-evidence", testCase.path,
			"--local-platform", "linux/amd64",
		)
		if code == 0 || !strings.Contains(output, testCase.want) {
			t.Fatalf("%s verify-formal-evidence code = %d, output = %q, want %q", testCase.name, code, output, testCase.want)
		}
	}
	for name, raw := range map[string]string{
		"unknown field":   `{"releaseId":"v0.1.0","controlPlaneImage":"` + evidence.ControlPlaneImage + `","manifestDigest":"` + evidence.ManifestDigest + `","ledgerCommit":"` + evidence.LedgerCommit + `","extra":true}`,
		"trailing object": `{"releaseId":"v0.1.0","controlPlaneImage":"` + evidence.ControlPlaneImage + `","manifestDigest":"` + evidence.ManifestDigest + `","ledgerCommit":"` + evidence.LedgerCommit + `"}{}`,
		"missing release": `{"controlPlaneImage":"` + evidence.ControlPlaneImage + `","manifestDigest":"` + evidence.ManifestDigest + `","ledgerCommit":"` + evidence.LedgerCommit + `"}`,
	} {
		path := filepath.Join(t.TempDir(), "raw-formal-evidence.json")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatalf("write %s evidence: %v", name, err)
		}
		code, output := runVerify(
			"verify-formal-evidence",
			"--release-id", "v0.1.0",
			"--formal-evidence", path,
			"--local-platform", "linux/amd64",
		)
		if code == 0 {
			t.Fatalf("%s verify-formal-evidence succeeded: %q", name, output)
		}
	}
}

func TestRunCommand__admC75DocsMigrationUsesVerifiedEvidenceAndCanonicalGuide(t *testing.T) {
	fixture := newCommandFixture(t)
	emptyHead, err := fixture.github.store().ReadHead()
	if err != nil {
		t.Fatalf("read empty ledger head: %v", err)
	}
	_, evidence, formalPath := fixture.registerPairAndFormalEvidence(t, "v0.1.0", fixture.control.reference, fixture.evidence)
	root := t.TempDir()
	canonicalDocs := filepath.Join(root, "docs", "release.md")
	if err := os.MkdirAll(filepath.Dir(canonicalDocs), 0o755); err != nil {
		t.Fatalf("create docs dir: %v", err)
	}
	oldDocs := "# 指南\n\n正文。\n\n## 本地构建与旧路径\n\n旧入口 `hack/release.sh --finalize` 与重建指引。\n"
	if err := os.WriteFile(canonicalDocs, []byte(oldDocs), 0o600); err != nil {
		t.Fatalf("write docs: %v", err)
	}
	t.Chdir(root)
	fixture.env["GITHUB_TOKEN"] = ""
	fixture.env["KOS_LEDGER_TOKEN"] = ""
	fixture.env["KOSADM_DOCS_TOKEN"] = "docs-token"
	fixture.env["RELEASE_ENVIRONMENT"] = "release-docs-migration"
	fixture.env["RELEASE_ENVIRONMENT_APPROVED"] = "true"
	runMigrate := func(args ...string) (int, string) {
		fixture.stdout.Reset()
		fixture.stderr.Reset()
		code := RunCommand(args, fixture.streams)
		return code, fixture.stdout.String() + fixture.stderr.String()
	}
	migrateArgs := func(evidencePath, docsPath string) []string {
		return []string{
			"migrate",
			"--release-id", "v0.1.0",
			"--formal-evidence", evidencePath,
			"--docs-path", docsPath,
			"--local-platform", "linux/amd64",
			"--output", filepath.Join(t.TempDir(), "migrate.json"),
		}
	}
	githubRequestsBefore := len(fixture.github.requestLog())
	registryRequestsBefore := len(fixture.registry.requestLog())
	successOutput := filepath.Join(t.TempDir(), "migrate.json")
	successArgs := migrateArgs(formalPath, CanonicalReleaseDocsPath)
	successArgs[len(successArgs)-1] = successOutput
	code, output := runMigrate(successArgs...)
	if code != 0 {
		t.Fatalf("migrate code = %d, output = %q", code, output)
	}
	migrated := fixture.readSummary(t, successOutput)
	if !migrated.Migrated || !migrated.OldFinalizeEntryRemoved || migrated.DocsPath != CanonicalReleaseDocsPath ||
		migrated.FormalEvidence != evidence || migrated.Publisher.Environment != "release-docs-migration" ||
		migrated.Publisher.Actor != "push-user" || !migrated.Publisher.Approved {
		t.Fatalf("migrate summary = %+v", migrated)
	}
	updated, err := os.ReadFile(canonicalDocs)
	if err != nil {
		t.Fatalf("read updated docs: %v", err)
	}
	if strings.Contains(string(updated), "hack/release.sh") || !strings.Contains(string(updated), "一次性文档迁移证据") {
		t.Fatalf("updated docs = %q", string(updated))
	}
	for _, request := range fixture.github.requestLog()[githubRequestsBefore:] {
		if !strings.HasPrefix(request, "GET ") {
			t.Fatalf("docs migration wrote the ledger: %q", request)
		}
	}
	for _, request := range fixture.registry.requestLog()[registryRequestsBefore:] {
		if !strings.HasPrefix(request, "GET ") {
			t.Fatalf("docs migration wrote the registry: %q", request)
		}
	}

	resetDocs := func() {
		if err := os.WriteFile(canonicalDocs, []byte(oldDocs), 0o600); err != nil {
			t.Fatalf("reset docs: %v", err)
		}
	}
	otherDocs := filepath.Join(root, "docs", "other.md")
	const otherSentinel = "# 其他指南\n"
	if err := os.WriteFile(otherDocs, []byte(otherSentinel), 0o600); err != nil {
		t.Fatalf("write other docs: %v", err)
	}
	for _, docsPath := range []string{"docs/other.md", "./docs/release.md", canonicalDocs, "docs/../docs/release.md"} {
		resetDocs()
		code, output := runMigrate(migrateArgs(formalPath, docsPath)...)
		if code != 2 || !strings.Contains(output, "must be exactly docs/release.md") {
			t.Fatalf("migrate docs path %q code = %d, output = %q", docsPath, code, output)
		}
		after, err := os.ReadFile(canonicalDocs)
		if err != nil {
			t.Fatalf("read docs after rejected path: %v", err)
		}
		if string(after) != oldDocs {
			t.Fatalf("rejected docs path %q changed the guide: %q", docsPath, string(after))
		}
		otherAfter, err := os.ReadFile(otherDocs)
		if err != nil {
			t.Fatalf("read other docs: %v", err)
		}
		if string(otherAfter) != otherSentinel {
			t.Fatalf("rejected docs path %q changed another file: %q", docsPath, string(otherAfter))
		}
	}

	resetDocs()
	fixture.env["RELEASE_MAINTAINERS"] = "someone-else"
	fixture.streams.CheckMaintainer = func(string) (string, error) { return "write", nil }
	fixture.env["KOSADM_DOCS_TOKEN"] = ""
	code, output = runMigrate(migrateArgs(formalPath, CanonicalReleaseDocsPath)...)
	if code != 1 || !strings.Contains(output, "ReleaseMaintainerUnauthorized") {
		t.Fatalf("unauthorized migrate code = %d, output = %q", code, output)
	}
	if after, _ := os.ReadFile(canonicalDocs); string(after) != oldDocs {
		t.Fatalf("unauthorized migrate changed docs: %q", string(after))
	}
	fixture.env["RELEASE_MAINTAINERS"] = "push-user"
	fixture.streams.CheckMaintainer = nil
	fixture.env["KOSADM_DOCS_TOKEN"] = "docs-token"

	resetDocs()
	fixture.env["KOS_LEDGER_TOKEN"] = "ledger-token"
	code, output = runMigrate(migrateArgs(formalPath, CanonicalReleaseDocsPath)...)
	if code != 1 || !strings.Contains(output, "must not run with KOS_LEDGER_TOKEN") {
		t.Fatalf("migrate with ledger token code = %d, output = %q", code, output)
	}
	fixture.env["KOS_LEDGER_TOKEN"] = ""

	resetDocs()
	fixture.env["KOSADM_DOCS_TOKEN"] = ""
	code, output = runMigrate(migrateArgs(formalPath, CanonicalReleaseDocsPath)...)
	if code != 1 || !strings.Contains(output, "KOSADM_DOCS_TOKEN") {
		t.Fatalf("missing docs token code = %d, output = %q", code, output)
	}
	fixture.env["KOSADM_DOCS_TOKEN"] = "docs-token"

	if err := os.WriteFile(canonicalDocs, []byte("# 指南\n\n没有旧入口。\n"), 0o600); err != nil {
		t.Fatalf("write missing section docs: %v", err)
	}
	code, output = runMigrate(migrateArgs(formalPath, CanonicalReleaseDocsPath)...)
	if code != 1 || !strings.Contains(output, "no old local build") {
		t.Fatalf("migrate without old section code = %d, output = %q", code, output)
	}

	writeFormal := func(mutate func(*FormalEvidence)) string {
		forged := evidence
		mutate(&forged)
		raw, err := json.Marshal(forged)
		if err != nil {
			t.Fatalf("marshal forged evidence: %v", err)
		}
		path := filepath.Join(t.TempDir(), "formal-evidence.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("write forged evidence: %v", err)
		}
		return path
	}
	forgedCases := []struct {
		name string
		path string
		want string
	}{
		{"wrong release id", writeFormal(func(item *FormalEvidence) { item.ReleaseID = "v0.2.0" }), "does not match --release-id"},
		{"wrong control plane", writeFormal(func(item *FormalEvidence) {
			item.ControlPlaneImage = "ghcr.io/tsic404/kos-control-plane@" + digestFilled("7")
		}), "targets"},
		{"forged manifest digest", writeFormal(func(item *FormalEvidence) { item.ManifestDigest = digestFilled("f") }), "reader read candidate"},
		{"missing ledger commit", writeFormal(func(item *FormalEvidence) { item.LedgerCommit = strings.Repeat("c", 40) }), "reader read ledger commit"},
		{"unbound ledger commit", writeFormal(func(item *FormalEvidence) { item.LedgerCommit = emptyHead.Commit }), "not present in the official release ledger"},
	}
	for _, testCase := range forgedCases {
		resetDocs()
		code, output := runMigrate(migrateArgs(testCase.path, CanonicalReleaseDocsPath)...)
		if code == 0 || !strings.Contains(output, testCase.want) {
			t.Fatalf("%s migrate code = %d, output = %q, want %q", testCase.name, code, output, testCase.want)
		}
		if after, _ := os.ReadFile(canonicalDocs); string(after) != oldDocs {
			t.Fatalf("%s migrate changed docs: %q", testCase.name, string(after))
		}
	}
}
