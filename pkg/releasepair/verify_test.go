package releasepair

import (
	"strings"
	"testing"
)

type formalFixture struct {
	input          FormalInput
	manifestDigest string
	targetDigest   string
	index          []byte
	cliBytes       []byte
	ledger         Ledger
	pairRepo       *memoryRepository
	controlRepo    *memoryRepository
}

func newFormalFixture(t *testing.T) formalFixture {
	t.Helper()
	controlRepo := newMemoryRepository()
	controlManifest := addImageManifest(controlRepo, "linux", "amd64", "")
	target := controlManifest
	controlPlaneImage := "ghcr.io/tsic404/kos-control-plane@" + target
	index := mustEncodeIndex(t,
		CapabilityRecord{Digest: target, Supported: true},
		CapabilityRecord{Digest: digestFilled("c"), Supported: true},
	)
	cliBytes := []byte("amd64-cli-bytes")
	clis := []cliFixture{{Platform: linuxAMD64(), Asset: "kosadm-v0.1.0-linux-amd64", Bytes: cliBytes}}
	_, manifestBytes, manifestDigest, pairRepo := buildPairArtifact(t, "v0.1.0", controlPlaneImage, index, clis)
	ledger, err := ParseLedger(ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: manifestDigest}))
	if err != nil {
		t.Fatalf("parse ledger: %v", err)
	}
	return formalFixture{
		input: FormalInput{
			Repository:          PairRepository,
			ManifestDigest:      manifestDigest,
			ManifestBytes:       manifestBytes,
			PairContent:         pairRepo,
			ControlPlaneContent: controlRepo,
			Ledger:              &ledger,
			LocalPlatform:       linuxAMD64(),
			LocalCLIBytes:       cliBytes,
			ExportedIndex:       index,
		},
		manifestDigest: manifestDigest,
		targetDigest:   target,
		index:          index,
		cliBytes:       cliBytes,
		ledger:         ledger,
		pairRepo:       pairRepo,
		controlRepo:    controlRepo,
	}
}

func TestVerifyFormalPair__acceptsACompleteFixedPair(t *testing.T) {
	fixture := newFormalFixture(t)
	result, err := VerifyFormalPair(fixture.input)
	if err != nil {
		t.Fatalf("VerifyFormalPair: %v", err)
	}
	if !result.Formal || result.LedgerBinding != fixture.manifestDigest {
		t.Fatalf("formal result = %+v", result)
	}
	if result.Pair.Pair.ReleaseID != "v0.1.0" || result.Pair.ManifestDigest != fixture.manifestDigest {
		t.Fatalf("result pair = %+v", result.Pair)
	}
	if len(result.Platforms) != 1 || result.Platforms[0].Platform != linuxAMD64() || result.Platforms[0].ManifestDigest != fixture.targetDigest {
		t.Fatalf("result platforms = %+v", result.Platforms)
	}
	if result.LocalCLI.Asset != "kosadm-v0.1.0-linux-amd64" {
		t.Fatalf("local CLI = %+v", result.LocalCLI)
	}
}

func TestVerifyFormalPair__candidateCheckSkipsOnlyTheIDBinding(t *testing.T) {
	fixture := newFormalFixture(t)
	candidate := fixture.input
	candidate.Ledger = nil
	result, err := VerifyFormalPair(candidate)
	if err != nil {
		t.Fatalf("VerifyFormalPair candidate: %v", err)
	}
	if result.Formal || result.LedgerBinding != "" {
		t.Fatalf("candidate check claimed formal verification: %+v", result)
	}
	if result.Pair.Pair.ReleaseID != "v0.1.0" {
		t.Fatalf("candidate pair = %+v", result.Pair)
	}
}

func TestVerifyFormalPair__refusesWrongRepositoryBindingOrArtifacts(t *testing.T) {
	fixture := newFormalFixture(t)
	cases := []struct {
		name   string
		mutate func(input *FormalInput, fixture *formalFixture)
		want   string
	}{
		{"wrong repository", func(input *FormalInput, _ *formalFixture) {
			input.Repository = "ghcr.io/attacker/kosadm"
		}, "official"},
		{"missing ledger binding", func(input *FormalInput, fixture *formalFixture) {
			empty := Ledger{SchemaVersion: 1}
			input.Ledger = &empty
		}, "not present"},
		{"ledger bound to another pair", func(input *FormalInput, _ *formalFixture) {
			wrong := Ledger{SchemaVersion: 1, Releases: []Release{{ReleaseID: "v0.1.0", PairDigest: digestFilled("f")}}}
			input.Ledger = &wrong
		}, "bound to"},
		{"local platform missing", func(input *FormalInput, _ *formalFixture) {
			input.LocalPlatform = linuxARM64()
		}, "no CLI for local platform"},
		{"local CLI bytes wrong", func(input *FormalInput, _ *formalFixture) {
			input.LocalCLIBytes = []byte("tampered")
		}, "sha256"},
		{"exported index wrong sha", func(input *FormalInput, fixture *formalFixture) {
			input.ExportedIndex = mustEncodeIndex(t, CapabilityRecord{Digest: fixture.targetDigest, Supported: false})
		}, "sha256"},
		{"exported index target false", func(input *FormalInput, fixture *formalFixture) {
			raw := mustEncodeIndex(t, CapabilityRecord{Digest: fixture.targetDigest, Supported: false})
			input.ExportedIndex = raw
			// Rebuild the pair so indexSha256 matches the false index; the
			// manifest digest changes, so update the ledger too.
			_, manifestBytes, manifestDigest, repo := buildPairArtifact(t, "v0.1.0", "ghcr.io/tsic404/kos-control-plane@"+fixture.targetDigest, raw, []cliFixture{
				{Platform: linuxAMD64(), Asset: "kosadm-v0.1.0-linux-amd64", Bytes: fixture.cliBytes},
			})
			input.ManifestBytes = manifestBytes
			input.ManifestDigest = manifestDigest
			input.PairContent = repo
			ledger := Ledger{SchemaVersion: 1, Releases: []Release{{ReleaseID: "v0.1.0", PairDigest: manifestDigest}}}
			input.Ledger = &ledger
		}, "false"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			input := fixture.input
			testCase.mutate(&input, &fixture)
			if _, err := VerifyFormalPair(input); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("VerifyFormalPair error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestVerifyControlPlaneImage__requiresTheExactPlatformSet(t *testing.T) {
	repo := newMemoryRepository()
	indexDigest := addImageIndex(repo, []indexChild{
		{Platform: descriptorPlatform{OS: "linux", Architecture: "amd64"}},
		{Platform: descriptorPlatform{OS: "linux", Architecture: "arm64"}},
	}, false)
	controlPlaneImage := "ghcr.io/tsic404/kos-control-plane@" + indexDigest
	index := mustEncodeIndex(t, CapabilityRecord{Digest: indexDigest, Supported: true})
	pairBytes, _, _, _ := buildPairArtifact(t, "v0.1.0", controlPlaneImage, index, []cliFixture{
		{Platform: linuxAMD64(), Asset: "kosadm-v0.1.0-linux-amd64", Bytes: []byte("only-amd64")},
	})
	pair, err := ParsePair(pairBytes)
	if err != nil {
		t.Fatalf("parse pair: %v", err)
	}
	if _, err := VerifyControlPlaneImage(pair, repo); err == nil || !strings.Contains(err.Error(), "covers platforms") {
		t.Fatalf("missing platform cover error = %v", err)
	}
	// A pair declaring both platforms matches the dual-platform index.
	pairBytes, _, _, _ = buildPairArtifact(t, "v0.1.0", controlPlaneImage, index, []cliFixture{
		{Platform: linuxAMD64(), Asset: "kosadm-v0.1.0-linux-amd64", Bytes: []byte("amd64-bytes")},
		{Platform: linuxARM64(), Asset: "kosadm-v0.1.0-linux-arm64", Bytes: []byte("arm64-bytes")},
	})
	pair, err = ParsePair(pairBytes)
	if err != nil {
		t.Fatalf("parse pair: %v", err)
	}
	images, err := VerifyControlPlaneImage(pair, repo)
	if err != nil || len(images) != 2 {
		t.Fatalf("VerifyControlPlaneImage = %+v, %v", images, err)
	}
}

func TestVerifyPairRepository__acceptsOnlyTheOfficialRepository(t *testing.T) {
	if err := VerifyPairRepository(PairRepository); err != nil {
		t.Fatalf("official repository refused: %v", err)
	}
	if err := VerifyPairRepository("ghcr.io/tsic404/kosadm-other"); err == nil {
		t.Fatal("unofficial repository accepted")
	}
}

func TestVerifyLocalCLI__matchesThePairEntryForTheLocalPlatform(t *testing.T) {
	fixture := newFormalFixture(t)
	pair := fixture.input.PairContent.(*memoryRepository)
	verified, err := VerifyPairArtifact(fixture.manifestDigest, fixture.input.ManifestBytes, pair)
	if err != nil {
		t.Fatalf("verify fixture pair: %v", err)
	}
	entry, err := VerifyLocalCLI(verified.Pair, linuxAMD64(), fixture.cliBytes)
	if err != nil || entry.Asset != "kosadm-v0.1.0-linux-amd64" {
		t.Fatalf("VerifyLocalCLI = %+v, %v", entry, err)
	}
	if _, err := VerifyLocalCLI(verified.Pair, linuxARM64(), fixture.cliBytes); err == nil {
		t.Fatal("missing local platform accepted")
	}
	if _, err := VerifyLocalCLI(verified.Pair, linuxAMD64(), []byte("other")); err == nil {
		t.Fatal("wrong local CLI bytes accepted")
	}
}

func TestVerifyCandidateReadback__doesNotRequireTheLocalPlatformButVerifiesTheEmbeddedIndex(t *testing.T) {
	controlRepo := newMemoryRepository()
	target := addImageIndex(controlRepo, []indexChild{
		{Platform: descriptorPlatform{OS: "linux", Architecture: "arm64"}},
	}, false)
	controlPlaneImage := "ghcr.io/tsic404/kos-control-plane@" + target
	index := mustEncodeIndex(t, CapabilityRecord{Digest: target, Supported: true})
	_, manifestBytes, manifestDigest, pairRepo := buildPairArtifact(t, "v0.1.0", controlPlaneImage, index, []cliFixture{
		{Platform: linuxARM64(), Asset: "kosadm-v0.1.0-linux-arm64", Bytes: index},
	})
	verified, err := VerifyCandidateReadback(PairRepository, manifestDigest, manifestBytes, pairRepo, controlRepo, linuxAMD64())
	if err != nil {
		t.Fatalf("VerifyCandidateReadback: %v", err)
	}
	if verified.LocalCLI != nil {
		t.Fatalf("LocalCLI = %+v, want nil when the pair carries only arm64", verified.LocalCLI)
	}
	if string(verified.Index) != string(index) {
		t.Fatalf("verified index = %q, want %q", verified.Index, index)
	}

	// A CLI layer that does not embed the declared index bytes is refused even
	// though the manifest digests and sizes all match.
	_, badManifest, badDigest, badRepo := buildPairArtifact(t, "v0.1.0", controlPlaneImage, index, []cliFixture{
		{Platform: linuxARM64(), Asset: "kosadm-v0.1.0-linux-arm64", Bytes: []byte("not-the-index")},
	})
	if _, err := VerifyCandidateReadback(PairRepository, badDigest, badManifest, badRepo, controlRepo, linuxAMD64()); err == nil || !strings.Contains(err.Error(), "embedded capability index") {
		t.Fatalf("missing embedded index error = %v", err)
	}
	if _, err := VerifyCandidateReadback("ghcr.io/other/kosadm", manifestDigest, manifestBytes, pairRepo, controlRepo, linuxAMD64()); err == nil || !strings.Contains(err.Error(), "official") {
		t.Fatalf("unofficial pair repository error = %v", err)
	}
}
