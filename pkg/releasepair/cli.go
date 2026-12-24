package releasepair

import (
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
  releasepair publish [flags]   build, upload and read back a candidate pair
  releasepair promote [flags]   verify and register an accepted candidate digest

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

When the ledger baseline moved, promote writes no ledger entry and reports a
pending candidate digest that must pass pre-promotion acceptance before it can
be registered with another promote run.

GITHUB_TOKEN authorizes GHCR registry writes for ghcr.io/tsic404/kosadm;
KOS_LEDGER_TOKEN authorizes reading and appending the authoritative ledger at
github.com/tsic404/kos refs/heads/release-pairs; GITHUB_ACTOR names the
registry user, and GITHUB_API_URL (or https://api.github.com) locates the forge
API.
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
	ReleaseID             string `json:"releaseId"`
	SourceCommit          string `json:"sourceCommit,omitempty"`
	MigrationSourceCommit string `json:"migrationSourceCommit,omitempty"`
	MigrationIndexSHA256  string `json:"migrationIndexSha256,omitempty"`
	CandidateDigest       string `json:"candidateDigest,omitempty"`
	CandidateReference    string `json:"candidateReference,omitempty"`
	BaselinePairDigest    string `json:"baselinePairDigest,omitempty"`
	LedgerCommit          string `json:"ledgerCommit,omitempty"`
	PromotedDigest        string `json:"promotedDigest,omitempty"`
	Rebuilt               bool   `json:"rebuilt,omitempty"`
	Idempotent            bool   `json:"idempotent,omitempty"`
	Pending               bool   `json:"pending,omitempty"`
}

func runReleaseCommand(args []string, streams CommandIO) error {
	if len(args) == 0 {
		commandUsage(streams.Stderr)
		return commandUsageError{message: "no subcommand"}
	}
	switch args[0] {
	case "publish":
		return runPublishCommand(args[1:], streams)
	case "promote":
		return runPromoteCommand(args[1:], streams)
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
	baselineIndex         string
	migrationSourceCommit string
	migrationIndexSHA256  string
	source                string
	sourceCommit          string
	localPlatform         string
	output                string
	candidateDigest       string
}

func registerCommandFlags(set *flag.FlagSet, flags *commandFlags, promote bool) {
	set.StringVar(&flags.releaseID, "release-id", "", "release identifier (required)")
	set.StringVar(&flags.controlPlaneImage, "control-plane-image", "", "digest-pinned control-plane image reference (required)")
	set.StringVar(&flags.evidence, "evidence", "", "platform capability evidence JSON file (required)")
	set.StringVar(&flags.baselineIndex, "baseline-index", "", "preserved old embedded index; must match the fixed old commit")
	set.StringVar(&flags.migrationSourceCommit, "migration-source-commit", "", "fixed old kosadm commit whose embedded index is migrated on an empty ledger")
	set.StringVar(&flags.migrationIndexSHA256, "migration-index-sha256", "", "sha256 of the preserved old embedded index at that commit")
	set.StringVar(&flags.source, "source", ".", "clean kosadm checkout the CLIs are built from")
	set.StringVar(&flags.sourceCommit, "source-commit", "", "require --source to be at this commit")
	set.StringVar(&flags.localPlatform, "local-platform", "", "platform the command runs on (default: this host)")
	set.StringVar(&flags.output, "output", "", "write the JSON summary to this file")
	if promote {
		set.StringVar(&flags.candidateDigest, "candidate-digest", "", "fixed candidate manifest digest to register (required)")
	}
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
	publisher, err := flags.publisher(streams)
	if err != nil {
		return err
	}
	candidate, err := publisher.Publish(flags.releaseID, flags.controlPlaneImage, evidence)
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
	}
	if err := writeSummary(streams, flags.output, document); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "candidateReference: %s\n", document.CandidateReference)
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

func writeSummary(streams CommandIO, output string, document summary) error {
	raw, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	if output != "" {
		if err := os.WriteFile(output, append(raw, '\n'), 0o600); err != nil {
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
