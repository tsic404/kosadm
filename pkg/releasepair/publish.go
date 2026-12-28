package releasepair

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// EnsureCleanSource checks sourceDir is a clean checkout and returns its head
// commit, which is the source commit the release CLIs are built from.
func EnsureCleanSource(sourceDir string) (string, error) {
	status, err := runGit(sourceDir, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(status) != "" {
		return "", fmt.Errorf("source checkout %s has uncommitted changes", sourceDir)
	}
	commit, err := runGit(sourceDir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(commit), nil
}

func runGit(directory string, arguments ...string) (string, error) {
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(arguments, " "), err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

// ReadMigrationIndexAtCommit reads the embedded capability index from the
// fixed pre-flow source commit. The commit must be an ancestor of the clean
// source checkout, so an empty-ledger migration cannot silently use the
// current checkout's index or an unrelated file (ADM-C-74).
func ReadMigrationIndexAtCommit(sourceDir, commit, sourceCommit string) ([]byte, error) {
	if !isFullCommitText(commit) {
		return nil, fmt.Errorf("migration source commit %q is not a full 40-character lowercase commit", commit)
	}
	if !isFullCommitText(sourceCommit) {
		return nil, fmt.Errorf("source commit %q is not a full 40-character lowercase commit", sourceCommit)
	}
	if _, err := runGit(sourceDir, "merge-base", "--is-ancestor", commit, sourceCommit); err != nil {
		return nil, fmt.Errorf("migration source commit %s is not an ancestor of %s: %w", commit, sourceCommit, err)
	}
	raw, err := runGit(sourceDir, "show", commit+":pkg/install/capability_index.json")
	if err != nil {
		return nil, err
	}
	return []byte(raw), nil
}

// BuildKosadmCLI builds cmd/kosadm for one platform with index as the only
// build input. The overlay replaces the embedded file for this build without
// changing the source commit or working tree (ADM-C-74).
func BuildKosadmCLI(sourceDir string, index []byte, platform Platform, output string) error {
	absoluteSource, err := filepath.Abs(sourceDir)
	if err != nil {
		return err
	}
	sourceIndex := filepath.Join(absoluteSource, "pkg", "install", "capability_index.json")
	if _, err := os.Stat(sourceIndex); err != nil {
		return fmt.Errorf("source checkout %s has no embedded capability index: %w", absoluteSource, err)
	}
	workDir, err := os.MkdirTemp("", "kosadm-overlay-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)
	indexPath := filepath.Join(workDir, "capability_index.json")
	if err := os.WriteFile(indexPath, index, 0o600); err != nil {
		return err
	}
	overlayPath := filepath.Join(workDir, "overlay.json")
	overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{sourceIndex: indexPath}})
	if err != nil {
		return err
	}
	if err := os.WriteFile(overlayPath, overlay, 0o600); err != nil {
		return err
	}
	command := exec.Command("go", "build", "-trimpath", "-overlay", overlayPath, "-o", output, "./cmd/kosadm")
	command.Dir = absoluteSource
	command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+platform.GOOS, "GOARCH="+platform.GOARCH)
	if combined, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("build kosadm for %s/%s: %w: %s", platform.GOOS, platform.GOARCH, err, strings.TrimSpace(string(combined)))
	}
	return nil
}

// RunCapabilityIndex executes one kosadm binary and returns the raw capability
// index bytes it exports.
func RunCapabilityIndex(binaryPath string) ([]byte, error) {
	command := exec.Command(binaryPath, "capability-index", "--output", "json")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("run %s capability-index: %w: %s", binaryPath, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// Publisher builds, uploads, verifies and promotes release pairs.
type Publisher struct {
	SourceDir             string
	SourceCommit          string
	Registry              *RegistryClient
	Ledger                LedgerStore
	MigrationSourceCommit string
	MigrationIndexSHA256  string
	MigrationIndex        []byte
	LocalPlatform         Platform
	CleanSource           func(string) (string, error)
	BuildCLI              func(sourceDir string, index []byte, platform Platform, output string) error
	RunCLI                func(binaryPath string) ([]byte, error)
	ReadFile              func(path string) ([]byte, error)
	ReadMigrationIndex    func(sourceDir, commit, sourceCommit string) ([]byte, error)
	TempRoot              string
}

func (p *Publisher) localPlatform() Platform {
	if p.LocalPlatform.GOOS != "" && p.LocalPlatform.GOARCH != "" {
		return p.LocalPlatform
	}
	return Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
}

func (p *Publisher) buildCLI(sourceDir string, index []byte, platform Platform, output string) error {
	if p.BuildCLI != nil {
		return p.BuildCLI(sourceDir, index, platform, output)
	}
	return BuildKosadmCLI(sourceDir, index, platform, output)
}

func (p *Publisher) runCLI(binaryPath string) ([]byte, error) {
	if p.RunCLI != nil {
		return p.RunCLI(binaryPath)
	}
	return RunCapabilityIndex(binaryPath)
}

func (p *Publisher) readFile(path string) ([]byte, error) {
	if p.ReadFile != nil {
		return p.ReadFile(path)
	}
	return os.ReadFile(path)
}

func (p *Publisher) readMigrationIndex(commit string) ([]byte, error) {
	if p.ReadMigrationIndex != nil {
		return p.ReadMigrationIndex(p.SourceDir, commit, p.SourceCommit)
	}
	return ReadMigrationIndexAtCommit(p.SourceDir, commit, p.SourceCommit)
}

func (p *Publisher) tempDir() (string, error) {
	if p.TempRoot != "" {
		return os.MkdirTemp(p.TempRoot, "releasepair-*")
	}
	return os.MkdirTemp("", "releasepair-*")
}

func (p *Publisher) registryHost() (string, error) {
	base, err := p.Registry.baseURL()
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		return "", fmt.Errorf("registry base URL %q is invalid", p.Registry.BaseURL)
	}
	return parsed.Host, nil
}

func (p *Publisher) pairRepository() (string, ContentRepository, error) {
	host, repository, err := SplitRepositoryHost(PairRepository)
	if err != nil {
		return "", nil, err
	}
	registryHost, err := p.registryHost()
	if err != nil {
		return "", nil, err
	}
	if registryHost != host {
		return "", nil, fmt.Errorf("registry %q does not serve the official pair repository %s", p.Registry.BaseURL, PairRepository)
	}
	return repository, p.Registry.Repository(repository), nil
}

func (p *Publisher) controlPlaneRepository(controlPlaneImage string) (ContentRepository, error) {
	name := controlPlaneImage
	if at := strings.IndexByte(name, '@'); at >= 0 {
		name = name[:at]
	}
	if name != ControlPlaneRepository {
		return nil, fmt.Errorf("control-plane image repository %q is not the official %s", name, ControlPlaneRepository)
	}
	host, repository, err := SplitRepositoryHost(name)
	if err != nil {
		return nil, err
	}
	registryHost, err := p.registryHost()
	if err != nil {
		return nil, err
	}
	if registryHost != host {
		return nil, fmt.Errorf("control-plane image host %q is not served by registry %q", host, p.Registry.BaseURL)
	}
	return p.Registry.Repository(repository), nil
}

// baselineIndex returns the embedded index of the ledger tip: the old embedded
// index preserved at the fixed pre-flow source commit for an empty ledger
// (migration), otherwise the verified tip pair's embedded index (ADM-C-74).
func (p *Publisher) baselineIndex(head LedgerHead, pairRepo, controlRepo ContentRepository) ([]byte, error) {
	tip, hasTip := head.Ledger.Tip()
	if !hasTip {
		if !isFullCommitText(p.MigrationSourceCommit) {
			return nil, errors.New("empty ledger migration requires a fixed old source commit (--migration-source-commit)")
		}
		if !isLowerHex64(p.MigrationIndexSHA256) {
			return nil, errors.New("empty ledger migration requires the preserved old index sha256 (--migration-index-sha256)")
		}
		raw, err := p.readMigrationIndex(p.MigrationSourceCommit)
		if err != nil {
			return nil, fmt.Errorf("read migration index at %s: %w", p.MigrationSourceCommit, err)
		}
		if sha256Hex(raw) != p.MigrationIndexSHA256 {
			return nil, fmt.Errorf("migration index at %s has sha256 %s, want the fixed %s", p.MigrationSourceCommit, sha256Hex(raw), p.MigrationIndexSHA256)
		}
		if p.MigrationIndex != nil && !bytes.Equal(p.MigrationIndex, raw) {
			return nil, fmt.Errorf("supplied baseline index does not match the index preserved at %s", p.MigrationSourceCommit)
		}
		return append([]byte(nil), raw...), nil
	}
	_, manifestBytes, err := pairRepo.ReadManifest(tip.PairDigest)
	if err != nil {
		return nil, fmt.Errorf("read baseline pair %s: %w", tip.PairDigest, err)
	}
	verified, err := VerifyCandidateReadback(PairRepository, tip.PairDigest, manifestBytes, pairRepo, controlRepo, p.localPlatform())
	if err != nil {
		return nil, fmt.Errorf("verify baseline pair %s: %w", tip.PairDigest, err)
	}
	if verified.Pair.Pair.ReleaseID != tip.ReleaseID {
		return nil, fmt.Errorf("baseline pair %s declares releaseId %q but the ledger binds %q", tip.PairDigest, verified.Pair.Pair.ReleaseID, tip.ReleaseID)
	}
	return verified.Index, nil
}

// buildCandidate derives the platform set from the fixed control-plane image,
// generates the index from the current ledger baseline, builds the CLIs with
// that index as their only build input, uploads the whole candidate and
// verifies the read-back as a pre-promotion check.
func (p *Publisher) buildCandidate(head LedgerHead, releaseID, controlPlaneImage string, evidence EvidenceDocument) (Candidate, error) {
	if !isReleaseIDText(releaseID) {
		return Candidate{}, fmt.Errorf("releaseId %q is not an allowed identifier", releaseID)
	}
	targetDigest, err := ControlPlaneDigest(controlPlaneImage)
	if err != nil {
		return Candidate{}, err
	}
	if p.Registry == nil {
		return Candidate{}, errors.New("publisher has no registry client")
	}
	if p.SourceCommit != "" {
		cleanSource := p.CleanSource
		if cleanSource == nil {
			cleanSource = EnsureCleanSource
		}
		commit, err := cleanSource(p.SourceDir)
		if err != nil {
			return Candidate{}, err
		}
		if commit != p.SourceCommit {
			return Candidate{}, fmt.Errorf("source checkout is at %s, want the fixed commit %s", commit, p.SourceCommit)
		}
	}
	pairRepoName, pairRepo, err := p.pairRepository()
	if err != nil {
		return Candidate{}, err
	}
	controlRepo, err := p.controlPlaneRepository(controlPlaneImage)
	if err != nil {
		return Candidate{}, err
	}
	images, err := ReadControlPlanePlatforms(controlPlaneImage, controlRepo)
	if err != nil {
		return Candidate{}, err
	}
	local := p.localPlatform()
	baseline, err := p.baselineIndex(head, pairRepo, controlRepo)
	if err != nil {
		return Candidate{}, err
	}
	migratedImages := func(digest string) ([]PlatformImage, error) {
		return ReadControlPlanePlatforms(ControlPlaneRepository+"@"+digest, controlRepo)
	}
	var index []byte
	if _, hasTip := head.Ledger.Tip(); hasTip {
		index, err = ExtendIndex(baseline, targetDigest, images, evidence.Target)
	} else {
		index, err = BuildInitialIndex(baseline, targetDigest, images, evidence, migratedImages)
	}
	if err != nil {
		return Candidate{}, err
	}
	indexSHA256 := sha256Hex(index)
	workDir, err := p.tempDir()
	if err != nil {
		return Candidate{}, err
	}
	defer os.RemoveAll(workDir)
	entries := make([]CLIEntry, 0, len(images))
	cliBlobs := map[string][]byte{}
	for _, platformImage := range images {
		asset := AssetName(releaseID, platformImage.Platform)
		output := filepath.Join(workDir, asset)
		if err := p.buildCLI(p.SourceDir, index, platformImage.Platform, output); err != nil {
			return Candidate{}, err
		}
		raw, err := p.readFile(output)
		if err != nil {
			return Candidate{}, fmt.Errorf("read built CLI %s: %w", asset, err)
		}
		if _, err := ExtractEmbeddedCapabilityIndex(raw, indexSHA256); err != nil {
			return Candidate{}, fmt.Errorf("built CLI %s does not embed the build input index: %w", asset, err)
		}
		entries = append(entries, CLIEntry{
			GOOS: platformImage.Platform.GOOS, GOARCH: platformImage.Platform.GOARCH,
			Asset: asset, SHA256: sha256Hex(raw),
		})
		cliBlobs[asset] = raw
		if platformImage.Platform == local {
			exported, err := p.runCLI(output)
			if err != nil {
				return Candidate{}, err
			}
			if !bytes.Equal(exported, index) {
				return Candidate{}, fmt.Errorf("built %s exports index %s, want the build input %s", asset, sha256Hex(exported), sha256Hex(index))
			}
		}
	}
	pair := Pair{
		SchemaVersion:     1,
		ReleaseID:         releaseID,
		ControlPlaneImage: controlPlaneImage,
		IndexSHA256:       indexSHA256,
		CLI:               entries,
	}
	pairBytes, err := MarshalPair(pair)
	if err != nil {
		return Candidate{}, err
	}
	manifestBytes, err := BuildPairManifest(pairBytes, cliBlobs)
	if err != nil {
		return Candidate{}, err
	}
	for _, blob := range [][]byte{[]byte(EmptyConfigBytes), pairBytes} {
		if _, err := p.Registry.PushBlob(pairRepoName, blob); err != nil {
			return Candidate{}, err
		}
	}
	for _, platformImage := range images {
		asset := AssetName(releaseID, platformImage.Platform)
		if _, err := p.Registry.PushBlob(pairRepoName, cliBlobs[asset]); err != nil {
			return Candidate{}, err
		}
	}
	manifestDigest := sha256Digest(manifestBytes)
	if _, err := p.Registry.PushManifest(pairRepoName, manifestDigest, PairManifestMedia, manifestBytes); err != nil {
		return Candidate{}, err
	}
	_, readBack, err := pairRepo.ReadManifest(manifestDigest)
	if err != nil {
		return Candidate{}, fmt.Errorf("read back candidate %s: %w", manifestDigest, err)
	}
	verified, err := VerifyCandidateReadback(PairRepository, manifestDigest, readBack, pairRepo, controlRepo, local)
	if err != nil {
		return Candidate{}, fmt.Errorf("pre-promotion verification of %s: %w", manifestDigest, err)
	}
	if !bytes.Equal(verified.Index, index) {
		return Candidate{}, fmt.Errorf("read-back candidate %s embeds index %s, want the build input %s", manifestDigest, sha256Hex(verified.Index), indexSHA256)
	}
	if verified.LocalCLI != nil {
		binaryPath := filepath.Join(workDir, "readback-"+verified.LocalCLI.Asset)
		if err := os.WriteFile(binaryPath, verified.Pair.CLIs[verified.LocalCLI.Asset], 0o700); err != nil {
			return Candidate{}, err
		}
		exported, err := p.runCLI(binaryPath)
		if err != nil {
			return Candidate{}, err
		}
		if !bytes.Equal(exported, index) {
			return Candidate{}, fmt.Errorf("read-back %s exports index %s, want the build input %s", verified.LocalCLI.Asset, sha256Hex(exported), indexSHA256)
		}
	}
	candidate := Candidate{
		ReleaseID:          releaseID,
		PairDigest:         manifestDigest,
		BaselinePairDigest: tipPairDigest(head.Ledger),
	}
	if _, hasTip := head.Ledger.Tip(); !hasTip {
		candidate.MigrationSourceCommit = p.MigrationSourceCommit
		candidate.MigrationIndexSHA256 = p.MigrationIndexSHA256
	}
	return candidate, nil
}

// Publish builds, uploads and reads back a pre-promotion-verified candidate
// without registering it.
func (p *Publisher) Publish(releaseID, controlPlaneImage string, evidence EvidenceDocument) (Candidate, error) {
	if p.Ledger == nil {
		return Candidate{}, errors.New("publisher has no ledger store")
	}
	head, err := p.Ledger.ReadHead()
	if err != nil {
		return Candidate{}, fmt.Errorf("read %s: %w", LedgerBranch, err)
	}
	if existing, found := head.Ledger.Find(releaseID); found {
		return Candidate{}, fmt.Errorf("releaseId %q is already registered at %s; refusing to build another candidate", releaseID, existing)
	}
	return p.buildCandidate(head, releaseID, controlPlaneImage, evidence)
}

// PrepareCandidate returns an accepted candidate for the release without
// registering it. When the ledger already binds the releaseId, the existing
// digest is returned as-is so a retry of the same ID and control-plane digest
// is idempotent; promotion is the step that verifies and records it.
func (p *Publisher) PrepareCandidate(releaseID, controlPlaneImage string, evidence EvidenceDocument) (Candidate, bool, error) {
	if p.Ledger == nil {
		return Candidate{}, false, errors.New("publisher has no ledger store")
	}
	head, err := p.Ledger.ReadHead()
	if err != nil {
		return Candidate{}, false, fmt.Errorf("read %s: %w", LedgerBranch, err)
	}
	if existing, found := head.Ledger.Find(releaseID); found {
		return Candidate{
			ReleaseID:          releaseID,
			PairDigest:         existing,
			BaselinePairDigest: tipPairDigest(head.Ledger),
		}, true, nil
	}
	candidate, err := p.buildCandidate(head, releaseID, controlPlaneImage, evidence)
	if err != nil {
		return Candidate{}, false, err
	}
	return candidate, false, nil
}

// PromoteCandidate registers an accepted candidate digest after verifying its
// read-back. When the candidate's index no longer matches the baseline at the
// current ledger tip (or the tip moves while registering), it returns a newly
// built pending candidate instead of appending a digest that has not passed
// pre-promotion acceptance (ADM-C-74); a same ID with another digest is
// ReleaseIdConflict.
func (p *Publisher) PromoteCandidate(releaseID, controlPlaneImage, candidateDigest string, evidence EvidenceDocument) (PromoteResult, error) {
	if p.Ledger == nil {
		return PromoteResult{}, errors.New("publisher has no ledger store")
	}
	if !isDigestText(candidateDigest) {
		return PromoteResult{}, fmt.Errorf("candidate digest %q is not sha256:<64 lowercase hex>", candidateDigest)
	}
	head, err := p.Ledger.ReadHead()
	if err != nil {
		return PromoteResult{}, fmt.Errorf("read %s: %w", LedgerBranch, err)
	}
	if existing, found := head.Ledger.Find(releaseID); found {
		if existing == candidateDigest {
			return PromoteResult{
				Commit: head.Commit, ParentCommit: head.Commit, Ledger: head.Ledger, Idempotent: true,
				Candidate: Candidate{ReleaseID: releaseID, PairDigest: candidateDigest, BaselinePairDigest: tipPairDigest(head.Ledger)},
			}, nil
		}
		return PromoteResult{}, ReleaseIDConflictError{ReleaseID: releaseID, ExistingDigest: existing, NewDigest: candidateDigest}
	}
	if p.Registry == nil {
		return PromoteResult{}, errors.New("publisher has no registry client")
	}
	_, pairRepo, err := p.pairRepository()
	if err != nil {
		return PromoteResult{}, err
	}
	controlRepo, err := p.controlPlaneRepository(controlPlaneImage)
	if err != nil {
		return PromoteResult{}, err
	}
	images, err := ReadControlPlanePlatforms(controlPlaneImage, controlRepo)
	if err != nil {
		return PromoteResult{}, err
	}
	targetDigest, err := ControlPlaneDigest(controlPlaneImage)
	if err != nil {
		return PromoteResult{}, err
	}
	_, manifestBytes, err := pairRepo.ReadManifest(candidateDigest)
	if err != nil {
		return PromoteResult{}, fmt.Errorf("read candidate %s: %w", candidateDigest, err)
	}
	local := p.localPlatform()
	verified, err := VerifyCandidateReadback(PairRepository, candidateDigest, manifestBytes, pairRepo, controlRepo, local)
	if err != nil {
		return PromoteResult{}, fmt.Errorf("pre-promotion verification of %s: %w", candidateDigest, err)
	}
	if verified.Pair.Pair.ReleaseID != releaseID {
		return PromoteResult{}, fmt.Errorf("candidate %s declares releaseId %q, want %q", candidateDigest, verified.Pair.Pair.ReleaseID, releaseID)
	}
	if verified.Pair.Pair.ControlPlaneImage != controlPlaneImage {
		return PromoteResult{}, fmt.Errorf("candidate %s targets %q, want %q", candidateDigest, verified.Pair.Pair.ControlPlaneImage, controlPlaneImage)
	}
	workDir, err := p.tempDir()
	if err != nil {
		return PromoteResult{}, err
	}
	defer os.RemoveAll(workDir)
	if verified.LocalCLI != nil {
		binaryPath := filepath.Join(workDir, verified.LocalCLI.Asset)
		if err := os.WriteFile(binaryPath, verified.Pair.CLIs[verified.LocalCLI.Asset], 0o700); err != nil {
			return PromoteResult{}, err
		}
		exported, err := p.runCLI(binaryPath)
		if err != nil {
			return PromoteResult{}, err
		}
		if !bytes.Equal(exported, verified.Index) {
			return PromoteResult{}, fmt.Errorf("candidate %s local CLI exports index %s, want %s", candidateDigest, sha256Hex(exported), verified.Pair.Pair.IndexSHA256)
		}
	}
	build := func(next LedgerHead) (Candidate, error) {
		return p.buildCandidate(next, releaseID, controlPlaneImage, evidence)
	}
	baseline, err := p.baselineIndex(head, pairRepo, controlRepo)
	if err != nil {
		return PromoteResult{}, err
	}
	migratedImages := func(digest string) ([]PlatformImage, error) {
		return ReadControlPlanePlatforms(ControlPlaneRepository+"@"+digest, controlRepo)
	}
	var expected []byte
	if _, hasTip := head.Ledger.Tip(); hasTip {
		expected, err = ExtendIndex(baseline, targetDigest, images, evidence.Target)
	} else {
		expected, err = BuildInitialIndex(baseline, targetDigest, images, evidence, migratedImages)
	}
	if err != nil {
		return PromoteResult{}, err
	}
	if sha256Hex(expected) != verified.Pair.Pair.IndexSHA256 {
		pending, err := p.buildCandidate(head, releaseID, controlPlaneImage, evidence)
		if err != nil {
			return PromoteResult{}, err
		}
		return PromoteResult{
			Pending:   true,
			Commit:    head.Commit,
			Ledger:    head.Ledger,
			Candidate: pending,
		}, nil
	}
	accepted := Candidate{
		ReleaseID:          releaseID,
		PairDigest:         candidateDigest,
		BaselinePairDigest: tipPairDigest(head.Ledger),
	}
	if _, hasTip := head.Ledger.Tip(); !hasTip {
		accepted.MigrationSourceCommit = p.MigrationSourceCommit
		accepted.MigrationIndexSHA256 = p.MigrationIndexSHA256
	}
	return Promote(p.Ledger, PromoteOptions{ReleaseID: releaseID, Candidate: &accepted, Build: build})
}
