package releasepair

import (
	"bytes"
	"fmt"
)

// VerifyPairRepository refuses any pair repository other than the fixed one
// named by ADM-C-74.
func VerifyPairRepository(repository string) error {
	if repository != PairRepository {
		return fmt.Errorf("pair repository %q is not the official %s", repository, PairRepository)
	}
	return nil
}

// VerifyControlPlaneImage reads the fixed control-plane image by digest and
// requires its actual platform set to equal the pair's CLI platform set.
func VerifyControlPlaneImage(pair Pair, repo ContentRepository) ([]PlatformImage, error) {
	images, err := ReadControlPlanePlatforms(pair.ControlPlaneImage, repo)
	if err != nil {
		return nil, err
	}
	actual := PlatformImagesFor(images)
	declared := pair.Platforms()
	if !EqualPlatforms(actual, declared) {
		return nil, fmt.Errorf("control-plane image covers platforms %v but the pair declares %v", actual, declared)
	}
	return images, nil
}

// VerifyLocalCLI finds the pair's entry for the local platform and requires
// the downloaded bytes to match its declared sha256 before execution.
func VerifyLocalCLI(pair Pair, local Platform, cliBytes []byte) (CLIEntry, error) {
	entry, found := pair.Platform(local.GOOS, local.GOARCH)
	if !found {
		return CLIEntry{}, fmt.Errorf("pair carries no CLI for local platform %s/%s", local.GOOS, local.GOARCH)
	}
	if got := sha256Hex(cliBytes); got != entry.SHA256 {
		return CLIEntry{}, fmt.Errorf("local CLI %q sha256 is %s, want %s", entry.Asset, got, entry.SHA256)
	}
	return entry, nil
}

// VerifyLedgerBinding requires the official ledger to bind the pair's
// releaseId to this fixed pair manifest digest.
func VerifyLedgerBinding(ledger Ledger, pair Pair, manifestDigest string) error {
	bound, found := ledger.Find(pair.ReleaseID)
	if !found {
		return fmt.Errorf("releaseId %q is not present in the official release ledger", pair.ReleaseID)
	}
	if bound != manifestDigest {
		return fmt.Errorf("releaseId %q is bound to %s, not to this pair manifest %s", pair.ReleaseID, bound, manifestDigest)
	}
	return nil
}

// FormalInput is everything one pair verification reads: the fixed OCI
// reference, the official ledger (nil for a pre-promotion candidate check) and
// the downloaded local CLI with its exported index bytes.
type FormalInput struct {
	Repository          string
	ManifestDigest      string
	ManifestBytes       []byte
	PairContent         ContentRepository
	ControlPlaneContent ContentRepository
	Ledger              *Ledger
	LocalPlatform       Platform
	LocalCLIBytes       []byte
	ExportedIndex       []byte
}

// FormalResult records what a verification checked. Formal is false for a
// candidate check where ID binding was deliberately skipped; such a check may
// never be reported as formal verification passed.
type FormalResult struct {
	Pair          *VerifiedPair
	Platforms     []PlatformImage
	LocalCLI      CLIEntry
	Formal        bool
	LedgerBinding string
	LedgerCommit  string
}

// VerifyFormalPair runs the ADM-C-74 verification over the fixed reference:
// repository, manifest and OCI format, ID binding, control-plane digest and
// platform set, the local CLI bytes and the index exported by that binary.
func VerifyFormalPair(input FormalInput) (FormalResult, error) {
	if err := VerifyPairRepository(input.Repository); err != nil {
		return FormalResult{}, err
	}
	verified, err := VerifyPairArtifact(input.ManifestDigest, input.ManifestBytes, input.PairContent)
	if err != nil {
		return FormalResult{}, err
	}
	result := FormalResult{Pair: verified}
	if input.Ledger != nil {
		if err := VerifyLedgerBinding(*input.Ledger, verified.Pair, verified.ManifestDigest); err != nil {
			return FormalResult{}, err
		}
		result.Formal = true
		result.LedgerBinding = verified.ManifestDigest
	}
	platforms, err := VerifyControlPlaneImage(verified.Pair, input.ControlPlaneContent)
	if err != nil {
		return FormalResult{}, err
	}
	result.Platforms = platforms
	localCLI, err := VerifyLocalCLI(verified.Pair, input.LocalPlatform, input.LocalCLIBytes)
	if err != nil {
		return FormalResult{}, err
	}
	result.LocalCLI = localCLI
	if err := VerifyExportedIndex(verified.Pair, input.ExportedIndex); err != nil {
		return FormalResult{}, err
	}
	return result, nil
}

// VerifiedCandidate is one candidate or baseline pair read back without
// requiring the local host platform to be covered. Every CLI layer is proven
// to embed the same exact index bytes; LocalCLI is set only when the pair
// covers the local platform.
type VerifiedCandidate struct {
	Pair      *VerifiedPair
	Platforms []PlatformImage
	Index     []byte
	LocalCLI  *CLIEntry
}

// VerifyCandidateReadback checks a complete pair read back from the registry
// for the publisher and for baseline inheritance. Unlike formal third-party
// verification it does not require the local host platform to be one of the
// pair's platforms: every CLI layer must embed the exact index identified by
// pair.indexSha256, and each pair's platform set must equal the control-plane
// image's actual platforms. When the local platform is covered, LocalCLI is
// returned so the caller can additionally execute the downloaded binary.
func VerifyCandidateReadback(repository, manifestDigest string, manifestBytes []byte, pairRepo, controlRepo ContentRepository, local Platform) (VerifiedCandidate, error) {
	if err := VerifyPairRepository(repository); err != nil {
		return VerifiedCandidate{}, err
	}
	verified, err := VerifyPairArtifact(manifestDigest, manifestBytes, pairRepo)
	if err != nil {
		return VerifiedCandidate{}, err
	}
	platforms, err := VerifyControlPlaneImage(verified.Pair, controlRepo)
	if err != nil {
		return VerifiedCandidate{}, err
	}
	var index []byte
	for _, entry := range verified.Pair.CLI {
		extracted, err := ExtractEmbeddedCapabilityIndex(verified.CLIs[entry.Asset], verified.Pair.IndexSHA256)
		if err != nil {
			return VerifiedCandidate{}, fmt.Errorf("CLI layer %q: %w", entry.Asset, err)
		}
		if index == nil {
			index = extracted
			continue
		}
		if !bytes.Equal(index, extracted) {
			return VerifiedCandidate{}, fmt.Errorf("CLI layer %q embeds a different capability index", entry.Asset)
		}
	}
	if err := VerifyExportedIndex(verified.Pair, index); err != nil {
		return VerifiedCandidate{}, fmt.Errorf("embedded capability index: %w", err)
	}
	result := VerifiedCandidate{Pair: verified, Platforms: platforms, Index: index}
	if entry, found := verified.Pair.Platform(local.GOOS, local.GOARCH); found {
		if _, err := VerifyLocalCLI(verified.Pair, local, verified.CLIs[entry.Asset]); err != nil {
			return VerifiedCandidate{}, err
		}
		result.LocalCLI = &entry
	}
	return result, nil
}
