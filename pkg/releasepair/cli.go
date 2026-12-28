package releasepair

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// CommandIO is the process surface of the release-pair command. Tests replace
// the seams to drive the whole command over an in-process registry and forge.
type CommandIO struct {
	Getenv             func(string) string
	Stdout             io.Writer
	Stderr             io.Writer
	NewRegistry        func(token, actor string) *RegistryClient
	NewLedger          func(token, apiBase string) *GitHubLedgerStore
	CleanSource        func(string) (string, error)
	BuildCLI           func(sourceDir string, index []byte, platform Platform, output string) error
	RunCLI             func(string) ([]byte, error)
	ReadFile           func(string) ([]byte, error)
	ReadMigrationIndex func(sourceDir, commit, sourceCommit string) ([]byte, error)
	WriteFile          func(path string, content []byte, perm os.FileMode) error
	CheckMaintainer    func(actor string) (string, error)
}

// DefaultCommandIO wires the production GitHub/registry seams.
func DefaultCommandIO() CommandIO {
	return CommandIO{
		Getenv: func(key string) string { return os.Getenv(key) },
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		NewRegistry: func(token, actor string) *RegistryClient {
			return &RegistryClient{BaseURL: "https://ghcr.io", Username: actor, Password: token}
		},
		NewLedger: func(token, apiBase string) *GitHubLedgerStore {
			return &GitHubLedgerStore{APIBase: apiBase, Repository: LedgerRepository, Branch: LedgerBranch, Token: token}
		},
		CleanSource:        EnsureCleanSource,
		BuildCLI:           BuildKosadmCLI,
		RunCLI:             RunCapabilityIndex,
		ReadFile:           os.ReadFile,
		ReadMigrationIndex: ReadMigrationIndexAtCommit,
		WriteFile:          os.WriteFile,
	}
}

func (c CommandIO) withDefaults() CommandIO {
	if c.Getenv == nil {
		c.Getenv = func(key string) string { return os.Getenv(key) }
	}
	if c.Stdout == nil {
		c.Stdout = os.Stdout
	}
	if c.Stderr == nil {
		c.Stderr = os.Stderr
	}
	if c.NewRegistry == nil {
		c.NewRegistry = DefaultCommandIO().NewRegistry
	}
	if c.NewLedger == nil {
		c.NewLedger = DefaultCommandIO().NewLedger
	}
	if c.CleanSource == nil {
		c.CleanSource = EnsureCleanSource
	}
	if c.BuildCLI == nil {
		c.BuildCLI = BuildKosadmCLI
	}
	if c.RunCLI == nil {
		c.RunCLI = RunCapabilityIndex
	}
	if c.ReadFile == nil {
		c.ReadFile = os.ReadFile
	}
	if c.ReadMigrationIndex == nil {
		c.ReadMigrationIndex = ReadMigrationIndexAtCommit
	}
	if c.WriteFile == nil {
		c.WriteFile = os.WriteFile
	}
	return c
}

type commandUsageError struct {
	message string
}

func (e commandUsageError) Error() string { return e.message }

func usageErrorf(format string, arguments ...any) error {
	return commandUsageError{message: fmt.Sprintf(format, arguments...)}
}

func commandUsage(w io.Writer) {
	fmt.Fprint(w, `releasepair builds, verifies and registers a CLI—control-plane pair.

Usage:
  releasepair publish [flags]    build, upload and read back a candidate pair
  releasepair preflight [flags]  validate every dispatch input with no
                                credentials before any token-bearing step
  releasepair authorize [flags]  actor/environment/sourceRef gate before any
                                publish step consumes a secret
  releasepair authorize-actor [flags] actor/sourceRef preflight with no
                                environment tokens or registry secrets
  releasepair promote [flags]    verify and register an accepted candidate digest
  releasepair migrate [flags]    one-time protected docs migration: replace the
                                old hack/release.sh --finalize guidance
  releasepair verify-formal-evidence [flags]
                                credential-free check of migration formal
                                evidence against the official ledger
  releasepair help               show this message

Release flags add:
  --source-ref <ref>             existing checkout-able commit, tag or branch
                                the workflow_dispatch run publishes from

Authorize, prepare and verify-formal flags:
  --formal-evidence <file>       reader formal check evidence JSON for
                                verify-formal (--output and --local-platform
                                are also supported)

Publish flags:
  --release-id <id>              release identifier (letters, digits, '.', '_', '-')
  --control-plane-image <ref>    digest-pinned control-plane image reference
  --evidence <file>              platform capability evidence JSON
  --migration-source-commit <sha> fixed old kosadm commit whose embedded index
                                 is migrated on an empty ledger (full 40-hex)
  --migration-index-sha256 <hex> sha256 of that commit's preserved old index
  --baseline-index <file>        optional preserved old index; must match the
                                 fixed old commit's embedded index
  --source <dir>                 clean kosadm checkout the CLIs are built from
  --source-commit <sha>          require --source to be at this commit
  --local-platform <os/arch>     platform the command runs on (default: this host)
  --output <file>                write the JSON summary to this file

Promote flags add:
  --candidate-digest <sha256:…>  accepted fixed candidate manifest digest to register

Migrate flags:
  --formal-evidence <file>       reader formal check evidence JSON produced by the
                                release worker (releaseId, controlPlaneImage,
                                manifestDigest and ledgerCommit)
  --docs-path <file>             kosadm release guide updated by this migration
                                (must be exactly docs/release.md)

When the ledger baseline moved, promote writes no ledger entry and reports a
pending candidate digest that must pass pre-promotion acceptance before it can
be registered with another promote run.

GITHUB_TOKEN authorizes GHCR registry writes for ghcr.io/tsic404/kosadm;
KOS_LEDGER_TOKEN authorizes reading and appending the authoritative ledger at
github.com/tsic404/kos refs/heads/release-pairs; GITHUB_ACTOR names the
registry user, and GITHUB_API_URL (or https://api.github.com) locates the forge
API. KOSADM_DOCS_TOKEN is only accepted by migrate, which performs the
protected one-time docs/entry migration and never touches the ledger.
`)
}

// RunCommand executes one command line and returns the process exit code.
func RunCommand(args []string, streams CommandIO) int {
	streams = streams.withDefaults()
	if err := runReleaseCommand(args, streams); err != nil {
		fmt.Fprintln(streams.Stderr, "releasepair:", err)
		var usage commandUsageError
		if errors.As(err, &usage) {
			return 2
		}
		return 1
	}
	return 0
}

type summary struct {
	ReleaseID               string            `json:"releaseId"`
	SourceCommit            string            `json:"sourceCommit,omitempty"`
	Publisher               PublisherIdentity `json:"publisher,omitempty"`
	CandidateDigest         string            `json:"candidateDigest,omitempty"`
	CandidateReference      string            `json:"candidateReference,omitempty"`
	BaselinePairDigest      string            `json:"baselinePairDigest,omitempty"`
	LedgerCommit            string            `json:"ledgerCommit,omitempty"`
	LedgerParentCommit      string            `json:"ledgerParentCommit,omitempty"`
	PromotedDigest          string            `json:"promotedDigest,omitempty"`
	Formal                  bool              `json:"formal,omitempty"`
	Reader                  ReaderEvidence    `json:"reader,omitempty"`
	Migrated                bool              `json:"migrated,omitempty"`
	DocsPath                string            `json:"docsPath,omitempty"`
	OldFinalizeEntryRemoved bool              `json:"oldFinalizeEntryRemoved,omitempty"`
	FormalEvidence          FormalEvidence    `json:"formalEvidence,omitempty"`
	Rebuilt                 bool              `json:"rebuilt,omitempty"`
	Existing                bool              `json:"existing,omitempty"`
	Idempotent              bool              `json:"idempotent,omitempty"`
	Pending                 bool              `json:"pending,omitempty"`
	MigrationSourceCommit   string            `json:"migrationSourceCommit,omitempty"`
	MigrationIndexSHA256    string            `json:"migrationIndexSha256,omitempty"`
}

// ReaderEvidence records the credential-free anonymous reader check result.
type ReaderEvidence struct {
	ManifestDigest string `json:"manifestDigest,omitempty"`
	LedgerCommit   string `json:"ledgerCommit,omitempty"`
}

// FormalEvidence is the minimal slice of a reader formal check result that the
// protected docs migration requires before it may replace the old guide.
type FormalEvidence struct {
	ReleaseID         string `json:"releaseId"`
	ControlPlaneImage string `json:"controlPlaneImage"`
	ManifestDigest    string `json:"manifestDigest"`
	LedgerCommit      string `json:"ledgerCommit"`
}

// CanonicalReleaseDocsPath is the only release guide the protected docs
// migration may modify. Other paths, aliases and absolute paths are refused.
const CanonicalReleaseDocsPath = "docs/release.md"

func parseFormalEvidence(raw []byte) (FormalEvidence, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var evidence FormalEvidence
	if err := decoder.Decode(&evidence); err != nil {
		return FormalEvidence{}, fmt.Errorf("decode formal evidence: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return FormalEvidence{}, errors.New("formal evidence must contain exactly one JSON object")
	}
	if !isReleaseIDText(evidence.ReleaseID) {
		return FormalEvidence{}, fmt.Errorf("formal evidence releaseId %q is not an allowed identifier", evidence.ReleaseID)
	}
	if _, err := ControlPlaneDigest(evidence.ControlPlaneImage); err != nil {
		return FormalEvidence{}, fmt.Errorf("formal evidence controlPlaneImage: %w", err)
	}
	if !isDigestText(evidence.ManifestDigest) {
		return FormalEvidence{}, fmt.Errorf("formal evidence manifestDigest %q is not sha256:<64 lowercase hex>", evidence.ManifestDigest)
	}
	if !isFullCommitText(evidence.LedgerCommit) {
		return FormalEvidence{}, fmt.Errorf("formal evidence ledgerCommit %q is not a full 40-character lowercase commit", evidence.LedgerCommit)
	}
	return evidence, nil
}

func runReleaseCommand(args []string, streams CommandIO) error {
	if len(args) == 0 {
		commandUsage(streams.Stderr)
		return commandUsageError{message: "no subcommand"}
	}
	switch args[0] {
	case "preflight":
		return runPreflightCommand(args[1:], streams)
	case "publish":
		return runPublishCommand(args[1:], streams)
	case "promote":
		return runPromoteCommand(args[1:], streams)
	case "migrate":
		return runMigrateCommand(args[1:], streams)
	case "authorize":
		return runAuthorizeCommand(args[1:], streams)
	case "authorize-actor":
		return runAuthorizeActorCommand(args[1:], streams)
	case "prepare":
		return runPrepareCommand(args[1:], streams)
	case "verify-formal":
		return runVerifyFormalCommand(args[1:], streams)
	case "verify-formal-evidence":
		return runVerifyFormalEvidenceCommand(args[1:], streams)
	case "help", "-h", "--help":
		commandUsage(streams.Stdout)
		return nil
	default:
		commandUsage(streams.Stderr)
		return commandUsageError{message: fmt.Sprintf("unknown subcommand %q", args[0])}
	}
}

type commandFlags struct {
	releaseID             string
	controlPlaneImage     string
	evidence              string
	sourceRef             string
	baselineIndex         string
	migrationSourceCommit string
	migrationIndexSHA256  string
	source                string
	sourceCommit          string
	localPlatform         string
	output                string
	candidateDigest       string
	expectedLedgerCommit  string
	failOnPending         bool
	formalEvidence        string
	docsPath              string
}

func registerCommandFlags(set *flag.FlagSet, flags *commandFlags, promote bool) {
	set.StringVar(&flags.releaseID, "release-id", "", "release identifier (required)")
	set.StringVar(&flags.controlPlaneImage, "control-plane-image", "", "digest-pinned control-plane image reference (required)")
	set.StringVar(&flags.evidence, "evidence", "", "platform capability evidence JSON file (required)")
	set.StringVar(&flags.sourceRef, "source-ref", "", "existing checkout-able commit, tag or branch the release publishes from")
	set.StringVar(&flags.baselineIndex, "baseline-index", "", "preserved old embedded index; must match the fixed old commit")
	set.StringVar(&flags.migrationSourceCommit, "migration-source-commit", "", "fixed old kosadm commit whose embedded index is migrated on an empty ledger")
	set.StringVar(&flags.migrationIndexSHA256, "migration-index-sha256", "", "sha256 of the preserved old embedded index at that commit")
	set.StringVar(&flags.source, "source", ".", "clean kosadm checkout the CLIs are built from")
	set.StringVar(&flags.sourceCommit, "source-commit", "", "require --source to be at this commit")
	set.StringVar(&flags.localPlatform, "local-platform", "", "platform the command runs on (default: this host)")
	set.StringVar(&flags.output, "output", "", "write the JSON summary to this file")
	set.StringVar(&flags.candidateDigest, "candidate-digest", "", "fixed candidate manifest digest")
	if promote {
		set.BoolVar(&flags.failOnPending, "fail-on-pending", false, "fail instead of reporting a pending candidate when the ledger baseline moved")
	}
	set.StringVar(&flags.formalEvidence, "formal-evidence", "", "reader formal check evidence JSON for the protected docs migration")
	set.StringVar(&flags.expectedLedgerCommit, "expected-ledger-commit", "", "require the anonymous reader formal check to observe this ledger commit")
	set.StringVar(&flags.docsPath, "docs-path", "docs/release.md", "kosadm release guide updated by the docs migration")
}

func (f commandFlags) validate(promote bool) error {
	if !isReleaseIDText(f.releaseID) {
		return usageErrorf("--release-id is required and must use letters, digits, '.', '_' or '-'")
	}
	if _, err := ControlPlaneDigest(f.controlPlaneImage); err != nil {
		return usageErrorf("--control-plane-image: %v", err)
	}
	if f.evidence == "" {
		return usageErrorf("--evidence is required: name the platform capability evidence file")
	}
	if promote && !isDigestText(f.candidateDigest) {
		return usageErrorf("--candidate-digest is required and must be sha256:<64 lowercase hex>")
	}
	if (f.migrationSourceCommit == "") != (f.migrationIndexSHA256 == "") {
		return usageErrorf("--migration-source-commit and --migration-index-sha256 must be supplied together")
	}
	if f.migrationSourceCommit != "" && !isFullCommitText(f.migrationSourceCommit) {
		return usageErrorf("--migration-source-commit must be a full 40-character lowercase commit")
	}
	if f.migrationIndexSHA256 != "" && !isLowerHex64(f.migrationIndexSHA256) {
		return usageErrorf("--migration-index-sha256 must be 64 lowercase hex characters")
	}
	if _, err := parseLocalPlatform(f.localPlatform); err != nil {
		return usageErrorf("--local-platform: %v", err)
	}
	return nil
}

func (f commandFlags) validateRelease() error {
	if err := f.validate(false); err != nil {
		return err
	}
	if err := validateSourceRef(f.sourceRef); err != nil {
		return usageErrorf("%v", err)
	}
	return nil
}

func parseLocalPlatform(text string) (Platform, error) {
	if text == "" {
		return Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, nil
	}
	parts := strings.Split(text, "/")
	if len(parts) != 2 {
		return Platform{}, fmt.Errorf("%q is not <goos>/<goarch>", text)
	}
	platform, supported := CanonicalPlatform(parts[0], parts[1], "")
	if !supported {
		return Platform{}, fmt.Errorf("%q is not supported by release pair v1", text)
	}
	return platform, nil
}

func (flags commandFlags) readEvidence(readFile func(string) ([]byte, error)) (EvidenceDocument, error) {
	raw, err := readFile(flags.evidence)
	if err != nil {
		return EvidenceDocument{}, fmt.Errorf("read evidence %s: %w", flags.evidence, err)
	}
	return ParseEvidenceDocument(raw)
}

// runPreflightCommand validates every workflow_dispatch input, including the
// full evidence document, before any job or step receives a GitHub, registry
// or docs token. It reads no registry or ledger state and holds no credentials.
func runPreflightCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("preflight", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var flags commandFlags
	registerCommandFlags(set, &flags, false)
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("preflight accepts no positional arguments, got %q", set.Args())
	}
	if strings.TrimSpace(streams.Getenv("GITHUB_TOKEN")) != "" ||
		strings.TrimSpace(streams.Getenv("KOS_LEDGER_TOKEN")) != "" ||
		strings.TrimSpace(streams.Getenv("KOSADM_DOCS_TOKEN")) != "" {
		return errors.New("preflight must run credential-free: GITHUB_TOKEN, KOS_LEDGER_TOKEN and KOSADM_DOCS_TOKEN must not be set")
	}
	if err := flags.validateRelease(); err != nil {
		return err
	}
	targetDigest, err := ControlPlaneDigest(flags.controlPlaneImage)
	if err != nil {
		return usageErrorf("--control-plane-image: %v", err)
	}
	evidence, err := flags.readEvidence(streams.ReadFile)
	if err != nil {
		return err
	}
	if err := validatePreflightEvidence(targetDigest, evidence); err != nil {
		return err
	}
	return writeSummary(streams, flags.output, summary{ReleaseID: flags.releaseID})
}

func validatePreflightEvidence(targetDigest string, evidence EvidenceDocument) error {
	if evidence.Target.Digest != targetDigest {
		return fmt.Errorf("evidence digest %s does not name the target control plane %s", evidence.Target.Digest, targetDigest)
	}
	if !evidence.Target.Supported {
		return fmt.Errorf("target digest %s is not proven supported", targetDigest)
	}
	for _, platform := range evidence.Target.Platforms {
		if !platform.Positive || !platform.Negative {
			return fmt.Errorf("evidence for %s/%s lacks the positive or negative capability observation", platform.GOOS, platform.GOARCH)
		}
	}
	seen := map[string]bool{evidence.Target.Digest: true}
	for _, migrated := range evidence.Migrated {
		if seen[migrated.Digest] {
			return fmt.Errorf("evidence names digest %s more than once", migrated.Digest)
		}
		seen[migrated.Digest] = true
		for _, platform := range migrated.Platforms {
			if migrated.Supported {
				if !platform.Positive || !platform.Negative {
					return fmt.Errorf("migrated evidence for %s on %s/%s lacks the positive or negative capability observation", migrated.Digest, platform.GOOS, platform.GOARCH)
				}
				continue
			}
			if platform.Positive {
				return fmt.Errorf("migrated evidence for %s on %s/%s contradicts the unsupported claim", migrated.Digest, platform.GOOS, platform.GOARCH)
			}
			if !platform.Negative {
				return fmt.Errorf("migrated evidence for %s on %s/%s lacks the rejection observation", migrated.Digest, platform.GOOS, platform.GOARCH)
			}
		}
	}
	return nil
}

func (flags commandFlags) publisher(streams CommandIO) (*Publisher, error) {
	registryToken := streams.Getenv("GITHUB_TOKEN")
	if registryToken == "" {
		return nil, errors.New("GITHUB_TOKEN is required for registry writes")
	}
	ledgerToken := streams.Getenv("KOS_LEDGER_TOKEN")
	if ledgerToken == "" {
		return nil, errors.New("KOS_LEDGER_TOKEN is required to read and update github.com/tsic404/kos refs/heads/release-pairs")
	}
	actor := streams.Getenv("GITHUB_ACTOR")
	apiBase := streams.Getenv("GITHUB_API_URL")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	sourceCommit := flags.sourceCommit
	if sourceCommit == "" {
		commit, err := streams.CleanSource(flags.source)
		if err != nil {
			return nil, err
		}
		sourceCommit = commit
	}
	var migration []byte
	if flags.baselineIndex != "" {
		raw, err := streams.ReadFile(flags.baselineIndex)
		if err != nil {
			return nil, fmt.Errorf("read baseline index %s: %w", flags.baselineIndex, err)
		}
		migration = raw
	}
	local, err := parseLocalPlatform(flags.localPlatform)
	if err != nil {
		return nil, err
	}
	return &Publisher{
		SourceDir:             flags.source,
		SourceCommit:          sourceCommit,
		Registry:              streams.NewRegistry(registryToken, actor),
		Ledger:                streams.NewLedger(ledgerToken, apiBase),
		MigrationSourceCommit: flags.migrationSourceCommit,
		MigrationIndexSHA256:  flags.migrationIndexSHA256,
		MigrationIndex:        migration,
		LocalPlatform:         local,
		CleanSource:           streams.CleanSource,
		BuildCLI:              streams.BuildCLI,
		RunCLI:                streams.RunCLI,
		ReadFile:              streams.ReadFile,
		ReadMigrationIndex:    streams.ReadMigrationIndex,
		TempRoot:              streams.Getenv("RUNNER_TEMP"),
	}, nil
}

// preparePublisher builds the anonymous-read candidate runner for the build,
// upload, read-back and pre-promotion steps. It must never receive
// KOS_LEDGER_TOKEN: the registration step is the only ledger writer.
func (flags commandFlags) preparePublisher(streams CommandIO) (*Publisher, error) {
	registryToken := streams.Getenv("GITHUB_TOKEN")
	if registryToken == "" {
		return nil, errors.New("GITHUB_TOKEN is required for registry writes")
	}
	if ledgerToken := streams.Getenv("KOS_LEDGER_TOKEN"); ledgerToken != "" {
		return nil, errors.New("prepare must not run with KOS_LEDGER_TOKEN; the registration step owns the ledger write token")
	}
	actor := streams.Getenv("GITHUB_ACTOR")
	apiBase := streams.Getenv("GITHUB_API_URL")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	sourceCommit := flags.sourceCommit
	if sourceCommit == "" {
		commit, err := streams.CleanSource(flags.source)
		if err != nil {
			return nil, err
		}
		sourceCommit = commit
	}
	var migration []byte
	if flags.baselineIndex != "" {
		raw, err := streams.ReadFile(flags.baselineIndex)
		if err != nil {
			return nil, fmt.Errorf("read baseline index %s: %w", flags.baselineIndex, err)
		}
		migration = raw
	}
	local, err := parseLocalPlatform(flags.localPlatform)
	if err != nil {
		return nil, err
	}
	return &Publisher{
		SourceDir:             flags.source,
		SourceCommit:          sourceCommit,
		Registry:              streams.NewRegistry(registryToken, actor),
		Ledger:                streams.NewLedger("", apiBase),
		MigrationSourceCommit: flags.migrationSourceCommit,
		MigrationIndexSHA256:  flags.migrationIndexSHA256,
		MigrationIndex:        migration,
		LocalPlatform:         local,
		CleanSource:           streams.CleanSource,
		BuildCLI:              streams.BuildCLI,
		RunCLI:                streams.RunCLI,
		ReadFile:              streams.ReadFile,
		ReadMigrationIndex:    streams.ReadMigrationIndex,
		TempRoot:              streams.Getenv("RUNNER_TEMP"),
	}, nil
}

func runPublishCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("publish", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var flags commandFlags
	registerCommandFlags(set, &flags, false)
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("publish accepts no positional arguments, got %q", set.Args())
	}
	if err := flags.validate(false); err != nil {
		return err
	}
	evidence, err := flags.readEvidence(streams.ReadFile)
	if err != nil {
		return err
	}
	publisher, err := flags.preparePublisher(streams)
	if err != nil {
		return err
	}
	candidate, existing, err := publisher.PrepareCandidate(flags.releaseID, flags.controlPlaneImage, evidence)
	if err != nil {
		return err
	}
	document := summary{
		ReleaseID:             flags.releaseID,
		SourceCommit:          publisher.SourceCommit,
		MigrationSourceCommit: candidate.MigrationSourceCommit,
		MigrationIndexSHA256:  candidate.MigrationIndexSHA256,
		CandidateDigest:       candidate.PairDigest,
		CandidateReference:    PairRepository + "@" + candidate.PairDigest,
		BaselinePairDigest:    candidate.BaselinePairDigest,
		Existing:              existing,
	}
	if err := writeSummary(streams, flags.output, document); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "candidateReference: %s\n", document.CandidateReference)
	return nil
}

// runAuthorizeCommand enforces the ADM-C-75 workflow_dispatch actor and
// protected-environment gate before any secret-bearing step is allowed to
// start. It reads no registry or ledger write token.
func runAuthorizeCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("authorize", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var sourceRef string
	set.StringVar(&sourceRef, "source-ref", "", "existing checkout-able commit, tag or branch the workflow_dispatch run publishes from")
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("authorize accepts no positional arguments, got %q", set.Args())
	}
	if strings.TrimSpace(streams.Getenv("KOS_LEDGER_TOKEN")) != "" {
		return errors.New("authorize must not run with KOS_LEDGER_TOKEN; the registration step owns the ledger write token")
	}
	identity, err := ResolvePublisherIdentity(streams, sourceRef)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		return err
	}
	if _, err := streams.Stdout.Write(append(raw, '\n')); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "publisher: %s (%s)\n", identity.Actor, identity.Role)
	return nil
}

// runAuthorizeActorCommand is the no-secret preflight for the separate
// authorize job. It enforces only the actor allowlist/role gate and the
// checkout-able sourceRef input, so an unauthorized run fails with
// ReleaseMaintainerUnauthorized before the protected publish job starts.
func runAuthorizeActorCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("authorize-actor", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var sourceRef string
	set.StringVar(&sourceRef, "source-ref", "", "existing checkout-able commit, tag or branch the workflow_dispatch run publishes from")
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("authorize-actor accepts no positional arguments, got %q", set.Args())
	}
	if strings.TrimSpace(streams.Getenv("KOS_LEDGER_TOKEN")) != "" {
		return errors.New("authorize-actor must not run with KOS_LEDGER_TOKEN; the registration step owns the ledger write token")
	}
	identity, err := AuthorizeActor(streams, sourceRef)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		return err
	}
	if _, err := streams.Stdout.Write(append(raw, '\n')); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "publisher: %s (%s)\n", identity.Actor, identity.Role)
	return nil
}

// runPrepareCommand builds, uploads, reads back and pre-promotion-verifies the
// candidate using only the registry token and anonymous ledger reads. It must
// never receive KOS_LEDGER_TOKEN, which is confined to the registration step.
func runPrepareCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("prepare", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var flags commandFlags
	registerCommandFlags(set, &flags, false)
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("prepare accepts no positional arguments, got %q", set.Args())
	}
	if err := flags.validateRelease(); err != nil {
		return err
	}
	identity, err := ResolvePublisherIdentity(streams, flags.sourceRef)
	if err != nil {
		return err
	}
	evidence, err := flags.readEvidence(streams.ReadFile)
	if err != nil {
		return err
	}
	publisher, err := flags.preparePublisher(streams)
	if err != nil {
		return err
	}
	candidate, existing, err := publisher.PrepareCandidate(flags.releaseID, flags.controlPlaneImage, evidence)
	if err != nil {
		return err
	}
	document := summary{
		ReleaseID:             flags.releaseID,
		SourceCommit:          publisher.SourceCommit,
		Publisher:             identity,
		MigrationSourceCommit: candidate.MigrationSourceCommit,
		MigrationIndexSHA256:  candidate.MigrationIndexSHA256,
		CandidateDigest:       candidate.PairDigest,
		CandidateReference:    PairRepository + "@" + candidate.PairDigest,
		BaselinePairDigest:    candidate.BaselinePairDigest,
		Existing:              existing,
		Rebuilt:               !existing,
	}
	if err := writeSummary(streams, flags.output, document); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "candidateReference: %s\n", document.CandidateReference)
	fmt.Fprintf(streams.Stdout, "candidateDigest: %s\n", document.CandidateDigest)
	return nil
}

// runVerifyFormalCommand runs the post-registration credential-free anonymous
// reader formal check (ADM-C-74/ADM-C-75) and writes the minimal formal check
// evidence the separate protected docs migration requires. It accepts no
// GITHUB_TOKEN or KOS_LEDGER_TOKEN and never writes registry or ledger state.
func runVerifyFormalCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("verify-formal", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var flags commandFlags
	registerCommandFlags(set, &flags, false)
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("verify-formal accepts no positional arguments, got %q", set.Args())
	}
	if !isReleaseIDText(flags.releaseID) {
		return usageErrorf("--release-id is required and must use letters, digits, '.', '_' or '-'")
	}
	if _, err := ControlPlaneDigest(flags.controlPlaneImage); err != nil {
		return usageErrorf("--control-plane-image: %v", err)
	}
	if !isDigestText(flags.candidateDigest) {
		return usageErrorf("--candidate-digest is required and must be sha256:<64 lowercase hex>")
	}
	if flags.expectedLedgerCommit != "" && !isFullCommitText(flags.expectedLedgerCommit) {
		return usageErrorf("--expected-ledger-commit must be a full 40-character lowercase commit")
	}
	if flags.formalEvidence == "" {
		return usageErrorf("--formal-evidence is required: name the output file for the reader formal check evidence")
	}
	if strings.TrimSpace(streams.Getenv("GITHUB_TOKEN")) != "" || strings.TrimSpace(streams.Getenv("KOS_LEDGER_TOKEN")) != "" {
		return errors.New("verify-formal must run credential-free: GITHUB_TOKEN and KOS_LEDGER_TOKEN must not be set")
	}
	apiBase := strings.TrimSpace(streams.Getenv("GITHUB_API_URL"))
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	local, err := parseLocalPlatform(flags.localPlatform)
	if err != nil {
		return err
	}
	reader := ReaderIO{
		Registry:   streams.NewRegistry("", ""),
		Ledger:     streams.NewLedger("", apiBase),
		ReadExport: streams.RunCLI,
	}
	formal, err := reader.FormalReaderCheck(flags.releaseID, flags.controlPlaneImage, flags.candidateDigest, local)
	if err != nil {
		return fmt.Errorf("credential-free formal reader check: %w", err)
	}
	if formal.LedgerBinding != flags.candidateDigest {
		return fmt.Errorf("formal reader check bound %q, want %q", formal.LedgerBinding, flags.candidateDigest)
	}
	if flags.expectedLedgerCommit != "" && formal.LedgerCommit != flags.expectedLedgerCommit {
		return fmt.Errorf("formal reader check observed ledger commit %s, want %s", formal.LedgerCommit, flags.expectedLedgerCommit)
	}
	evidence := FormalEvidence{
		ReleaseID:         flags.releaseID,
		ControlPlaneImage: flags.controlPlaneImage,
		ManifestDigest:    formal.LedgerBinding,
		LedgerCommit:      formal.LedgerCommit,
	}
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return err
	}
	if err := streams.WriteFile(flags.formalEvidence, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("write formal evidence %s: %w", flags.formalEvidence, err)
	}
	document := summary{
		ReleaseID:          flags.releaseID,
		CandidateDigest:    flags.candidateDigest,
		CandidateReference: PairRepository + "@" + flags.candidateDigest,
		LedgerCommit:       formal.LedgerCommit,
		Formal:             true,
		Reader: ReaderEvidence{
			ManifestDigest: formal.LedgerBinding,
			LedgerCommit:   formal.LedgerCommit,
		},
		FormalEvidence: evidence,
	}
	if err := writeSummary(streams, flags.output, document); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "formalReference: %s@%s\n", PairRepository, formal.LedgerBinding)
	fmt.Fprintf(streams.Stdout, "formalEvidence: %s\n", flags.formalEvidence)
	return nil
}

func runPromoteCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("promote", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var flags commandFlags
	registerCommandFlags(set, &flags, true)
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("promote accepts no positional arguments, got %q", set.Args())
	}
	if err := flags.validate(true); err != nil {
		return err
	}
	evidence, err := flags.readEvidence(streams.ReadFile)
	if err != nil {
		return err
	}
	publisher, err := flags.publisher(streams)
	if err != nil {
		return err
	}
	result, err := publisher.PromoteCandidate(flags.releaseID, flags.controlPlaneImage, flags.candidateDigest, evidence)
	if err != nil {
		return err
	}
	if result.Pending {
		document := summary{
			ReleaseID:             flags.releaseID,
			SourceCommit:          publisher.SourceCommit,
			MigrationSourceCommit: result.Candidate.MigrationSourceCommit,
			MigrationIndexSHA256:  result.Candidate.MigrationIndexSHA256,
			CandidateDigest:       result.Candidate.PairDigest,
			CandidateReference:    PairRepository + "@" + result.Candidate.PairDigest,
			BaselinePairDigest:    result.Candidate.BaselinePairDigest,
			LedgerCommit:          result.Commit,
			Rebuilt:               result.Candidate.PairDigest != flags.candidateDigest,
			Pending:               true,
		}
		if err := writeSummary(streams, flags.output, document); err != nil {
			return err
		}
		fmt.Fprintf(streams.Stdout, "pendingCandidateReference: %s\n", document.CandidateReference)
		if flags.failOnPending {
			return fmt.Errorf("releaseId %q: ledger baseline moved before registration; no ledger entry was appended, the pending candidate must be rebuilt and re-verified", flags.releaseID)
		}
		return nil
	}
	document := summary{
		ReleaseID:             flags.releaseID,
		SourceCommit:          publisher.SourceCommit,
		MigrationSourceCommit: result.Candidate.MigrationSourceCommit,
		MigrationIndexSHA256:  result.Candidate.MigrationIndexSHA256,
		CandidateDigest:       flags.candidateDigest,
		CandidateReference:    PairRepository + "@" + result.Candidate.PairDigest,
		BaselinePairDigest:    result.Candidate.BaselinePairDigest,
		LedgerCommit:          result.Commit,
		LedgerParentCommit:    result.ParentCommit,
		PromotedDigest:        result.Candidate.PairDigest,
		Rebuilt:               result.Candidate.PairDigest != flags.candidateDigest,
		Idempotent:            result.Idempotent,
	}
	if err := writeSummary(streams, flags.output, document); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "promotedReference: %s@%s\n", PairRepository, result.Candidate.PairDigest)
	return nil
}

// verifyMigrationFormalEvidence parses the supplied formal evidence strictly
// and re-runs the anonymous reader formal check pinned to the evidence ledger
// commit. It proves the evidence names a real ledger registration of the
// fixed control-plane pair, not a forged well-formed JSON document.
func (flags commandFlags) verifyMigrationFormalEvidence(streams CommandIO) (FormalEvidence, FormalResult, error) {
	rawEvidence, err := streams.ReadFile(flags.formalEvidence)
	if err != nil {
		return FormalEvidence{}, FormalResult{}, fmt.Errorf("read formal evidence %s: %w", flags.formalEvidence, err)
	}
	evidence, err := parseFormalEvidence(rawEvidence)
	if err != nil {
		return FormalEvidence{}, FormalResult{}, err
	}
	if evidence.ReleaseID != flags.releaseID {
		return FormalEvidence{}, FormalResult{}, fmt.Errorf("formal evidence releaseId %q does not match --release-id %q", evidence.ReleaseID, flags.releaseID)
	}
	local, err := parseLocalPlatform(flags.localPlatform)
	if err != nil {
		return FormalEvidence{}, FormalResult{}, err
	}
	apiBase := strings.TrimSpace(streams.Getenv("GITHUB_API_URL"))
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	reader := ReaderIO{
		Registry:   streams.NewRegistry("", ""),
		Ledger:     streams.NewLedger("", apiBase),
		ReadExport: streams.RunCLI,
	}
	formal, err := reader.FormalReaderCheckAtLedgerCommit(
		evidence.ReleaseID,
		evidence.ControlPlaneImage,
		evidence.ManifestDigest,
		evidence.LedgerCommit,
		local,
	)
	if err != nil {
		return FormalEvidence{}, FormalResult{}, fmt.Errorf("verify formal evidence against the official ledger: %w", err)
	}
	if formal.LedgerBinding != evidence.ManifestDigest || formal.LedgerCommit != evidence.LedgerCommit {
		return FormalEvidence{}, FormalResult{}, fmt.Errorf(
			"formal evidence claims manifest %s at ledger commit %s, but the anonymous reader verified %s at %s",
			evidence.ManifestDigest, evidence.LedgerCommit, formal.LedgerBinding, formal.LedgerCommit,
		)
	}
	return evidence, formal, nil
}

// runVerifyFormalEvidenceCommand checks the protected migration's formal
// evidence before any job receives KOSADM_DOCS_TOKEN. It is credential-free
// and writes neither the guide nor the ledger.
func runVerifyFormalEvidenceCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("verify-formal-evidence", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var flags commandFlags
	registerCommandFlags(set, &flags, false)
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("verify-formal-evidence accepts no positional arguments, got %q", set.Args())
	}
	if !isReleaseIDText(flags.releaseID) {
		return usageErrorf("--release-id is required and must use letters, digits, '.', '_' or '-'")
	}
	if flags.formalEvidence == "" {
		return usageErrorf("verify-formal-evidence requires --formal-evidence")
	}
	if _, err := parseLocalPlatform(flags.localPlatform); err != nil {
		return usageErrorf("--local-platform: %v", err)
	}
	if strings.TrimSpace(streams.Getenv("GITHUB_TOKEN")) != "" ||
		strings.TrimSpace(streams.Getenv("KOS_LEDGER_TOKEN")) != "" ||
		strings.TrimSpace(streams.Getenv("KOSADM_DOCS_TOKEN")) != "" {
		return errors.New("verify-formal-evidence must run credential-free: GITHUB_TOKEN, KOS_LEDGER_TOKEN and KOSADM_DOCS_TOKEN must not be set")
	}
	evidence, formal, err := flags.verifyMigrationFormalEvidence(streams)
	if err != nil {
		return err
	}
	document := summary{
		ReleaseID:          flags.releaseID,
		CandidateDigest:    evidence.ManifestDigest,
		CandidateReference: PairRepository + "@" + evidence.ManifestDigest,
		LedgerCommit:       formal.LedgerCommit,
		Formal:             true,
		Reader: ReaderEvidence{
			ManifestDigest: formal.LedgerBinding,
			LedgerCommit:   formal.LedgerCommit,
		},
		FormalEvidence: evidence,
	}
	if err := writeSummary(streams, flags.output, document); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "formalReference: %s@%s\n", PairRepository, formal.LedgerBinding)
	return nil
}

// runMigrateCommand executes the separate one-time protected docs/entry
// migration (ADM-C-75): it consumes only the reader formal check evidence,
// replaces the old hack/release.sh --finalize guidance in the release guide,
// and never touches the ledger or the registry. A failure before the formal
// check evidence is present leaves the old guide in place.
func runMigrateCommand(args []string, streams CommandIO) error {
	set := flag.NewFlagSet("migrate", flag.ContinueOnError)
	set.SetOutput(streams.Stderr)
	var flags commandFlags
	registerCommandFlags(set, &flags, false)
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return commandUsageError{message: err.Error()}
	}
	if set.NArg() > 0 {
		return usageErrorf("migrate accepts no positional arguments, got %q", set.Args())
	}
	if !isReleaseIDText(flags.releaseID) {
		return usageErrorf("--release-id is required and must use letters, digits, '.', '_' or '-'")
	}
	if flags.formalEvidence == "" {
		return usageErrorf("migrate requires --formal-evidence: the reader formal check evidence produced by the release worker")
	}
	if flags.docsPath != CanonicalReleaseDocsPath {
		return usageErrorf("--docs-path must be exactly %s; the protected migration updates only the kosadm release guide", CanonicalReleaseDocsPath)
	}
	if strings.TrimSpace(streams.Getenv("KOS_LEDGER_TOKEN")) != "" {
		return errors.New("migrate must not run with KOS_LEDGER_TOKEN; it never appends to the ledger")
	}
	identity, err := ResolveMigrationIdentity(streams)
	if err != nil {
		return err
	}
	evidence, _, err := flags.verifyMigrationFormalEvidence(streams)
	if err != nil {
		return err
	}
	rawDocs, err := streams.ReadFile(flags.docsPath)
	if err != nil {
		return fmt.Errorf("read docs %s: %w", flags.docsPath, err)
	}
	updated, removed, err := replaceOldFinalizeGuidance(rawDocs)
	if err != nil {
		return err
	}
	if !removed {
		return errors.New("migrate: no old hack/release.sh --finalize guidance was found to remove from the release guide")
	}
	if strings.TrimSpace(streams.Getenv("KOSADM_DOCS_TOKEN")) == "" {
		return errors.New("KOSADM_DOCS_TOKEN is required for the protected docs migration")
	}
	if err := streams.WriteFile(flags.docsPath, updated, 0o600); err != nil {
		return fmt.Errorf("write docs %s: %w", flags.docsPath, err)
	}
	document := summary{
		ReleaseID:               flags.releaseID,
		Publisher:               identity,
		DocsPath:                flags.docsPath,
		OldFinalizeEntryRemoved: true,
		Migrated:                true,
		FormalEvidence:          evidence,
	}
	if err := writeSummary(streams, flags.output, document); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "migratedDocs: %s\n", flags.docsPath)
	fmt.Fprintf(streams.Stdout, "removedOldFinalizeEntry: true\n")
	return nil
}

// replaceOldFinalizeGuidance replaces the old local release assembly
// guidance (hack/release.sh --finalize and the registration-rebuild text
// beside it) with the one-time migration note. The old entry removal is
// evidence that the migration completed; if the guide already lost that
// section the migration refuses so the change set stays explicit.
func replaceOldFinalizeGuidance(raw []byte) ([]byte, bool, error) {
	text := string(raw)
	marker := "## 本地构建与旧路径"
	start := strings.Index(text, marker)
	if start < 0 {
		return nil, false, errors.New("release guide has no old local build and legacy path section to migrate")
	}
	oldSection := strings.TrimSpace(text[start:])
	if !strings.Contains(oldSection, "--finalize") || !strings.Contains(oldSection, "hack/release.sh") {
		return nil, false, errors.New("legacy section does not contain the old hack/release.sh --finalize guidance to remove")
	}
	replacement := strings.Join([]string{
		marker,
		"",
		"本节记录一次性文档迁移证据。ADM-C-75 已把发布入口收敛为受保护的",
		"`workflow_dispatch` 发布作业：本指南已移除旧的本地组装脚本与 `--finalize`",
		"入口，不再作为发布路径；旧路径由本次受保护迁移删除，发布作业不负责切换文档。",
		"迁移依据的登记器新 head 与固定清单摘要见迁移证据（`--formal-evidence`）。",
		"",
	}, "\n")
	updated := text[:start] + replacement
	return []byte(updated), true, nil
}

func writeSummary(streams CommandIO, output string, document summary) error {
	raw, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	if output != "" {
		if err := streams.WriteFile(output, append(raw, '\n'), 0o600); err != nil {
			return fmt.Errorf("write summary %s: %w", output, err)
		}
	}
	fmt.Fprintf(streams.Stdout, "releaseId: %s\n", document.ReleaseID)
	if document.SourceCommit != "" {
		fmt.Fprintf(streams.Stdout, "sourceCommit: %s\n", document.SourceCommit)
	}
	if document.LedgerCommit != "" {
		fmt.Fprintf(streams.Stdout, "ledgerCommit: %s\n", document.LedgerCommit)
	}
	return nil
}
