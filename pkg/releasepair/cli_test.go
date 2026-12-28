package releasepair

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeEvidenceFile(t *testing.T, evidence EvidenceDocument) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "evidence.json")
	object := map[string]any{
		"target": capabilityEvidenceMap(evidence.Target),
	}
	if len(evidence.Migrated) > 0 {
		migrated := make([]any, 0, len(evidence.Migrated))
		for _, item := range evidence.Migrated {
			migrated = append(migrated, capabilityEvidenceMap(item))
		}
		object["migrated"] = migrated
	}
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatalf("marshal evidence: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write evidence: %v", err)
	}
	return path
}

func capabilityEvidenceMap(evidence CapabilityEvidence) map[string]any {
	return map[string]any{
		"digest":    evidence.Digest,
		"supported": evidence.Supported,
		"platforms": evidencePlatformMaps(evidence.Platforms),
	}
}

func evidencePlatformMaps(platforms []PlatformEvidence) []any {
	result := make([]any, 0, len(platforms))
	for _, platform := range platforms {
		result = append(result, map[string]any{
			"goos": platform.GOOS, "goarch": platform.GOARCH, "manifestDigest": platform.ManifestDigest,
			"positive": platform.Positive, "negative": platform.Negative,
		})
	}
	return result
}

type commandFixture struct {
	registry             *fakeRegistry
	github               *fakeGitHub
	control              controlPlaneFixture
	evidence             string
	baseline             string
	migrationCommit      string
	migrationIndexSHA256 string
	stdout               bytes.Buffer
	stderr               bytes.Buffer
	streams              CommandIO
	env                  map[string]string
}

func newCommandFixture(t *testing.T) *commandFixture {
	t.Helper()
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.seedBranch(t, string(ledgerBytes(t)))
	control := seedControlPlane(t, registry, "command")
	fixture := &commandFixture{
		registry: registry,
		github:   github,
		control:  control,
		evidence: writeEvidenceFile(t, EvidenceDocument{Target: control.evidence}),
	}
	baselinePath := filepath.Join(t.TempDir(), "baseline.json")
	if err := os.WriteFile(baselinePath, []byte("[]\n"), 0o600); err != nil {
		t.Fatalf("write baseline index: %v", err)
	}
	fixture.baseline = baselinePath
	fixture.migrationCommit = strings.Repeat("a", 40)
	fixture.migrationIndexSHA256 = sha256Hex([]byte("[]\n"))
	fixture.env = map[string]string{
		"GITHUB_TOKEN":                 "test-token",
		"KOS_LEDGER_TOKEN":             "",
		"GITHUB_ACTOR":                 "push-user",
		"GITHUB_API_URL":               github.server.URL,
		"RUNNER_TEMP":                  t.TempDir(),
		"RELEASE_MAINTAINERS":          "push-user",
		"RELEASE_ENVIRONMENT":          "release-publish",
		"RELEASE_ENVIRONMENT_APPROVED": "true",
	}
	fixture.streams = CommandIO{
		Getenv: func(key string) string { return fixture.env[key] },
		Stdout: &fixture.stdout,
		Stderr: &fixture.stderr,
		NewRegistry: func(token, actor string) *RegistryClient {
			if token == "" && actor == "" {
				return registry.anonymousGHCRClient()
			}
			if token != "test-token" || actor != "push-user" {
				t.Errorf("NewRegistry(%q, %q)", token, actor)
			}
			return registry.ghcrClient()
		},
		NewLedger: func(token, apiBase string) *GitHubLedgerStore {
			if (token != "" && token != "ledger-token") || apiBase != github.server.URL {
				t.Errorf("NewLedger(%q, %q)", token, apiBase)
			}
			return github.store()
		},
		CleanSource: func(dir string) (string, error) { return "abc123", nil },
		BuildCLI:    fakeBuildCLI,
		RunCLI:      fakeRunCLI,
		ReadFile:    os.ReadFile,
		ReadMigrationIndex: func(sourceDir, commit, sourceCommit string) ([]byte, error) {
			if commit != fixture.migrationCommit {
				t.Errorf("ReadMigrationIndex commit = %q, want %q", commit, fixture.migrationCommit)
			}
			return []byte("[]\n"), nil
		},
	}
	return fixture
}

// setLedgerMode mirrors the workflow step boundary: only the registration
// command receives KOS_LEDGER_TOKEN; prepare, publish, authorize and the
// credential-free reader must read the ledger anonymously.
func (f *commandFixture) setLedgerMode(command string) {
	if command == "promote" {
		f.env["KOS_LEDGER_TOKEN"] = "ledger-token"
		f.github.requireToken = "ledger-token"
		return
	}
	f.env["KOS_LEDGER_TOKEN"] = ""
	f.github.requireToken = ""
}

func (f *commandFixture) migrationFlags() []string {
	return []string{
		"--migration-source-commit", f.migrationCommit,
		"--migration-index-sha256", f.migrationIndexSHA256,
	}
}

func (f *commandFixture) readSummary(t *testing.T, path string) summary {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read summary %s: %v", path, err)
	}
	var document summary
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	return document
}

func TestRunCommand__publishesAndPromotesThroughTheCommandSurface(t *testing.T) {
	fixture := newCommandFixture(t)
	outputPath := filepath.Join(t.TempDir(), "publish.json")
	publishArgs := []string{
		"publish",
		"--release-id", "v0.1.0",
		"--control-plane-image", fixture.control.reference,
		"--evidence", fixture.evidence,
		"--baseline-index", fixture.baseline,
		"--source", "/tmp/source",
		"--local-platform", "linux/amd64",
		"--output", outputPath,
	}
	publishArgs = append(publishArgs, fixture.migrationFlags()...)
	fixture.setLedgerMode("publish")
	code := RunCommand(publishArgs, fixture.streams)
	if code != 0 {
		t.Fatalf("publish code = %d, stderr = %s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "candidateReference: "+PairRepository+"@") {
		t.Fatalf("stdout = %q", fixture.stdout.String())
	}
	published := fixture.readSummary(t, outputPath)
	if published.ReleaseID != "v0.1.0" || published.SourceCommit != "abc123" || !isDigestText(published.CandidateDigest) {
		t.Fatalf("published summary = %+v", published)
	}
	if published.CandidateReference != PairRepository+"@"+published.CandidateDigest {
		t.Fatalf("candidate reference = %q", published.CandidateReference)
	}

	fixture.stdout.Reset()
	fixture.stderr.Reset()
	promoteOutput := filepath.Join(t.TempDir(), "promote.json")
	promoteArgs := []string{
		"promote",
		"--release-id", "v0.1.0",
		"--control-plane-image", fixture.control.reference,
		"--candidate-digest", published.CandidateDigest,
		"--evidence", fixture.evidence,
		"--baseline-index", fixture.baseline,
		"--source", "/tmp/source",
		"--local-platform", "linux/amd64",
		"--output", promoteOutput,
	}
	promoteArgs = append(promoteArgs, fixture.migrationFlags()...)
	fixture.setLedgerMode("promote")
	code = RunCommand(promoteArgs, fixture.streams)
	if code != 0 {
		t.Fatalf("promote code = %d, stderr = %s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "promotedReference: "+PairRepository+"@") {
		t.Fatalf("stdout = %q", fixture.stdout.String())
	}
	promoted := fixture.readSummary(t, promoteOutput)
	if promoted.PromotedDigest != published.CandidateDigest || promoted.Rebuilt || promoted.Idempotent || promoted.LedgerCommit == "" {
		t.Fatalf("promoted summary = %+v", promoted)
	}
	head, err := fixture.github.store().ReadHead()
	if err != nil {
		t.Fatalf("read ledger after promote: %v", err)
	}
	if bound, found := head.Ledger.Find("v0.1.0"); !found || bound != published.CandidateDigest {
		t.Fatalf("ledger binding = %q, %v", bound, found)
	}
	for _, request := range fixture.github.requestLog() {
		if !strings.HasPrefix(request, "GET /repos/tsic404/kos/") && !strings.HasPrefix(request, "POST /repos/tsic404/kos/") &&
			!strings.HasPrefix(request, "PATCH /repos/tsic404/kos/") {
			t.Fatalf("ledger request %q escaped the fixed kos repository", request)
		}
	}
	if store := fixture.github.store(); store.APIBase != fixture.github.server.URL || store.Repository != LedgerRepository {
		t.Fatalf("ledger fixture target = %+v, want the local fixed kos repository", store)
	}
	for _, request := range fixture.registry.requestLog() {
		_, path, found := strings.Cut(request, " ")
		if !found || (path != "/token" && !strings.HasPrefix(path, "/v2/")) {
			t.Fatalf("registry request %q escaped the local fixture", request)
		}
	}
	if !strings.Contains(fixture.env["GITHUB_API_URL"], "127.0.0.1") {
		t.Fatalf("GITHUB_API_URL = %q, want the local ledger fixture", fixture.env["GITHUB_API_URL"])
	}
}

func TestRunCommand__reportsUsageAndRuntimeFailures(t *testing.T) {
	fixture := newCommandFixture(t)
	base := []string{
		"--release-id", "v0.1.0",
		"--control-plane-image", fixture.control.reference,
		"--evidence", fixture.evidence,
		"--baseline-index", fixture.baseline,
		"--local-platform", "linux/amd64",
	}
	base = append(base, fixture.migrationFlags()...)
	argsWith := func(command string, extra ...string) []string {
		result := []string{command}
		result = append(result, base...)
		return append(result, extra...)
	}
	cases := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"no subcommand", nil, 2, "no subcommand"},
		{"unknown subcommand", []string{"delete"}, 2, "unknown subcommand"},
		{"publish missing release id", []string{"publish"}, 2, "--release-id"},
		{"publish bad control plane image", []string{"publish", "--release-id", "v1", "--control-plane-image", "tag", "--evidence", fixture.evidence}, 2, "--control-plane-image"},
		{"publish missing evidence", []string{"publish", "--release-id", "v1", "--control-plane-image", fixture.control.reference}, 2, "--evidence"},
		{"publish bad local platform", argsWith("publish", "--local-platform", "linux/arm"), 2, "--local-platform"},
		{"publish positional argument", argsWith("publish", "extra"), 2, "no positional"},
		{"publish unknown flag", []string{"publish", "--nope"}, 2, "nope"},
		{"promote missing candidate digest", argsWith("promote", "--candidate-digest", "bad"), 2, "--candidate-digest"},
		{"promote positional argument", argsWith("promote", "--candidate-digest", digestFilled("a"), "extra"), 2, "no positional"},
		{"migration flags must be paired", []string{"publish", "--release-id", "v1", "--control-plane-image", fixture.control.reference, "--evidence", fixture.evidence, "--migration-source-commit", fixture.migrationCommit}, 2, "supplied together"},
		{"migration source commit must be full", argsWith("publish", "--migration-source-commit", "abc", "--migration-index-sha256", fixture.migrationIndexSHA256), 2, "--migration-source-commit"},
		{"migration index hash format", argsWith("publish", "--migration-source-commit", fixture.migrationCommit, "--migration-index-sha256", "short"), 2, "--migration-index-sha256"},
		{"missing evidence file", []string{"publish", "--release-id", "v1", "--control-plane-image", fixture.control.reference, "--evidence", "/missing"}, 1, "read evidence"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture.stdout.Reset()
			fixture.stderr.Reset()
			code := RunCommand(testCase.args, fixture.streams)
			if code != testCase.code {
				t.Fatalf("code = %d, want %d (stderr %q)", code, testCase.code, fixture.stderr.String())
			}
			combined := fixture.stdout.String() + fixture.stderr.String()
			if !strings.Contains(combined, testCase.want) {
				t.Fatalf("output = %q, want it to mention %q", combined, testCase.want)
			}
		})
	}
}

func TestRunCommand__promoteReportsPendingCandidateWithoutRegistering(t *testing.T) {
	fixture := newCommandFixture(t)
	run := func(args ...string) (int, summary, string) {
		t.Helper()
		fixture.stdout.Reset()
		fixture.stderr.Reset()
		fixture.setLedgerMode(args[0])
		outputPath := filepath.Join(t.TempDir(), "summary.json")
		args = append(args, "--output", outputPath, "--source", "/tmp/source", "--local-platform", "linux/amd64")
		args = append(args, fixture.migrationFlags()...)
		code := RunCommand(args, fixture.streams)
		if code != 0 {
			return code, summary{}, fixture.stdout.String() + fixture.stderr.String()
		}
		return code, fixture.readSummary(t, outputPath), fixture.stdout.String()
	}
	publish := func(releaseID string, control controlPlaneFixture) summary {
		t.Helper()
		evidence := writeEvidenceFile(t, EvidenceDocument{Target: control.evidence})
		code, document, output := run("publish", "--release-id", releaseID, "--control-plane-image", control.reference, "--evidence", evidence)
		if code != 0 {
			t.Fatalf("publish %s failed: %s", releaseID, output)
		}
		return document
	}
	promote := func(releaseID string, control controlPlaneFixture, digest string) (summary, string) {
		t.Helper()
		evidence := writeEvidenceFile(t, EvidenceDocument{Target: control.evidence})
		code, document, output := run("promote", "--release-id", releaseID, "--control-plane-image", control.reference, "--evidence", evidence, "--candidate-digest", digest)
		if code != 0 {
			t.Fatalf("promote %s failed: %s", releaseID, output)
		}
		return document, output
	}
	first := publish("v0.1.0", fixture.control)
	if promoted, _ := promote("v0.1.0", fixture.control, first.CandidateDigest); promoted.Pending || promoted.PromotedDigest != first.CandidateDigest {
		t.Fatalf("first promotion = %+v", promoted)
	}
	competingControl := seedControlPlane(t, fixture.registry, "command-competing")
	nextControl := seedControlPlane(t, fixture.registry, "command-next")
	competing := publish("v0.1.5", competingControl)
	next := publish("v0.2.0", nextControl)
	if promoted, _ := promote("v0.1.5", competingControl, competing.CandidateDigest); promoted.Pending {
		t.Fatalf("competing promotion unexpectedly pending: %+v", promoted)
	}
	pending, output := promote("v0.2.0", nextControl, next.CandidateDigest)
	if !pending.Pending || pending.PromotedDigest != "" || pending.CandidateDigest == next.CandidateDigest ||
		!strings.Contains(output, "pendingCandidateReference: ") || strings.Contains(output, "promotedReference: ") {
		t.Fatalf("stale promote = %+v, output = %q", pending, output)
	}
	head := githubHead(t, fixture.github.store())
	if len(head.Ledger.Releases) != 2 {
		t.Fatalf("pending promote registered a digest: %+v", head.Ledger.Releases)
	}
	accepted, _ := promote("v0.2.0", nextControl, pending.CandidateDigest)
	if accepted.Pending || accepted.PromotedDigest != pending.CandidateDigest {
		t.Fatalf("accepted pending promote = %+v", accepted)
	}
	head = githubHead(t, fixture.github.store())
	if len(head.Ledger.Releases) != 3 || head.Ledger.Releases[2].PairDigest != pending.CandidateDigest {
		t.Fatalf("ledger after accepting pending = %+v", head.Ledger.Releases)
	}
}

func TestRunCommand__helpSucceedsAndMissingTokenFails(t *testing.T) {
	fixture := newCommandFixture(t)
	fixture.stdout.Reset()
	fixture.stderr.Reset()
	if code := RunCommand([]string{"help"}, fixture.streams); code != 0 || !strings.Contains(fixture.stdout.String(), "Usage:") {
		t.Fatalf("help code = %d, stdout = %q", code, fixture.stdout.String())
	}
	args := []string{
		"publish",
		"--release-id", "v0.1.0",
		"--control-plane-image", fixture.control.reference,
		"--evidence", fixture.evidence,
		"--local-platform", "linux/amd64",
	}
	registryToken := fixture.env["GITHUB_TOKEN"]
	fixture.env["GITHUB_TOKEN"] = ""
	code := RunCommand(args, fixture.streams)
	if code != 1 || !strings.Contains(fixture.stderr.String(), "GITHUB_TOKEN") {
		t.Fatalf("missing token code = %d, stderr = %q", code, fixture.stderr.String())
	}
	fixture.env["GITHUB_TOKEN"] = registryToken
	fixture.stderr.Reset()
	fixture.setLedgerMode("publish")
	promoteArgs := append([]string{"promote", "--candidate-digest", digestFilled("a")}, args[1:]...)
	code = RunCommand(promoteArgs, fixture.streams)
	if code != 1 || !strings.Contains(fixture.stderr.String(), "KOS_LEDGER_TOKEN") {
		t.Fatalf("missing ledger token code = %d, stderr = %q", code, fixture.stderr.String())
	}
}

func TestRunCommand__reportsSourceBaselineAndSummaryWriteFailures(t *testing.T) {
	fixture := newCommandFixture(t)
	fixture.setLedgerMode("publish")
	args := []string{
		"publish",
		"--release-id", "v0.1.0",
		"--control-plane-image", fixture.control.reference,
		"--evidence", fixture.evidence,
		"--baseline-index", fixture.baseline,
		"--local-platform", "linux/amd64",
	}
	args = append(args, fixture.migrationFlags()...)
	originalClean := fixture.streams.CleanSource
	fixture.streams.CleanSource = func(string) (string, error) { return "", os.ErrPermission }
	if code := RunCommand(args, fixture.streams); code != 1 || !strings.Contains(fixture.stderr.String(), "permission") {
		t.Fatalf("clean source failure code = %d, stderr = %q", code, fixture.stderr.String())
	}
	fixture.streams.CleanSource = originalClean

	fixture.stderr.Reset()
	badBaseline := append(append([]string(nil), args...), "--baseline-index", "/missing/baseline")
	if code := RunCommand(badBaseline, fixture.streams); code != 1 || !strings.Contains(fixture.stderr.String(), "baseline index") {
		t.Fatalf("bad baseline code = %d, stderr = %q", code, fixture.stderr.String())
	}
	fixture.stderr.Reset()
	badOutput := append(append([]string(nil), args...), "--output", "/missing/directory/summary.json")
	if code := RunCommand(badOutput, fixture.streams); code != 1 || !strings.Contains(fixture.stderr.String(), "write summary") {
		t.Fatalf("bad output code = %d, stderr = %q", code, fixture.stderr.String())
	}
	fixture.stderr.Reset()
	badEvidence := filepath.Join(t.TempDir(), "evidence.json")
	if err := os.WriteFile(badEvidence, []byte("{"), 0o600); err != nil {
		t.Fatalf("write bad evidence: %v", err)
	}
	badEvidenceArgs := []string{
		"publish",
		"--release-id", "v0.1.0",
		"--control-plane-image", fixture.control.reference,
		"--evidence", badEvidence,
		"--local-platform", "linux/amd64",
	}
	badEvidenceArgs = append(badEvidenceArgs, fixture.migrationFlags()...)
	if code := RunCommand(badEvidenceArgs, fixture.streams); code != 1 || !strings.Contains(fixture.stderr.String(), "evidence") {
		t.Fatalf("bad evidence code = %d, stderr = %q", code, fixture.stderr.String())
	}
}

func TestDefaultCommandIO__wiresTheProductionSeams(t *testing.T) {
	streams := DefaultCommandIO()
	if streams.Getenv == nil || streams.Stdout == nil || streams.Stderr == nil ||
		streams.NewRegistry == nil || streams.NewLedger == nil ||
		streams.CleanSource == nil || streams.BuildCLI == nil || streams.RunCLI == nil ||
		streams.ReadFile == nil || streams.ReadMigrationIndex == nil {
		t.Fatalf("DefaultCommandIO has a nil seam: %+v", streams)
	}
	registry := streams.NewRegistry("token", "actor")
	if registry.BaseURL != "https://ghcr.io" || registry.Username != "actor" || registry.Password != "token" {
		t.Fatalf("default registry client = %+v", registry)
	}
	ledger := streams.NewLedger("token", "https://api.example.test")
	if ledger.APIBase != "https://api.example.test" || ledger.Repository != LedgerRepository || ledger.Branch != LedgerBranch || ledger.Token != "token" {
		t.Fatalf("default ledger store = %+v", ledger)
	}
}
