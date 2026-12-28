package releasepair

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type rewriteTransport struct {
	base *url.URL
	next http.RoundTripper
}

func (t rewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL.Scheme = t.base.Scheme
	clone.URL.Host = t.base.Host
	clone.Host = t.base.Host
	return t.next.RoundTrip(clone)
}

// ghcrClient makes the fake registry answer on the official https://ghcr.io
// base URL, so the publisher's repository checks run unchanged.
func (f *fakeRegistry) ghcrClient() *RegistryClient {
	parsed, _ := url.Parse(f.server.URL)
	return &RegistryClient{
		BaseURL:    "https://ghcr.io",
		HTTPClient: &http.Client{Transport: rewriteTransport{base: parsed, next: f.server.Client().Transport}},
		Username:   "push-user",
		Password:   "push-token",
	}
}

// anonymousGHCRClient serves the fake registry on the official ghcr.io base
// URL without carrying registry credentials, matching the credential-free
// reader path.
func (f *fakeRegistry) anonymousGHCRClient() *RegistryClient {
	parsed, _ := url.Parse(f.server.URL)
	return &RegistryClient{
		BaseURL:    "https://ghcr.io",
		HTTPClient: &http.Client{Transport: rewriteTransport{base: parsed, next: f.server.Client().Transport}},
	}
}

func addUniqueImageManifest(t *testing.T, repo *memoryRepository, osName, architecture, variant, label string) string {
	t.Helper()
	config := marshalDocument(t, map[string]any{"os": osName, "architecture": architecture, "variant": variant, "label": label})
	configDigest := repo.addBlob(config)
	raw := marshalDocument(t, map[string]any{
		"schemaVersion": 2,
		"mediaType":     OCIManifestMediaType,
		"config": map[string]any{
			"mediaType": OCIConfigMediaType, "digest": configDigest, "size": len(config),
		},
		"layers": []any{},
	})
	return repo.addManifest(OCIManifestMediaType, raw)
}

type controlPlaneFixture struct {
	reference    string
	targetDigest string
	evidence     CapabilityEvidence
}

// seedControlPlane stores a two-platform control-plane index in the fake
// registry and returns the reference plus full platform evidence.
func seedControlPlane(t *testing.T, registry *fakeRegistry, label string) controlPlaneFixture {
	t.Helper()
	return seedControlPlanePlatforms(t, registry, label, []Platform{linuxAMD64(), linuxARM64()})
}

// seedControlPlanePlatforms stores one control-plane image covering exactly
// the requested platforms and returns the fixed reference plus full evidence.
func seedControlPlanePlatforms(t *testing.T, registry *fakeRegistry, label string, platforms []Platform) controlPlaneFixture {
	t.Helper()
	repo := newMemoryRepository()
	children := make([]indexChild, 0, len(platforms))
	evidencePlatforms := make([]PlatformEvidence, 0, len(platforms))
	for _, platform := range platforms {
		variant := ""
		if platform == linuxARM64() {
			variant = "v8"
		}
		digest := addUniqueImageManifest(t, repo, platform.GOOS, platform.GOARCH, variant, label+"-"+platform.GOARCH)
		_, raw, err := repo.ReadManifest(digest)
		if err != nil {
			t.Fatalf("read %s manifest: %v", platform.GOARCH, err)
		}
		children = append(children, indexChild{
			Platform:        descriptorPlatform{OS: platform.GOOS, Architecture: platform.GOARCH, Variant: variant},
			ManifestDigest:  digest,
			ManifestSize:    int64(len(raw)),
			SkipRegistryAdd: true,
		})
		evidencePlatforms = append(evidencePlatforms, PlatformEvidence{
			GOOS: platform.GOOS, GOARCH: platform.GOARCH, ManifestDigest: digest,
			Positive: true, Negative: true,
		})
	}
	indexDigest := addImageIndex(repo, children, false)
	if registry.manifests["tsic404/kos-control-plane"] == nil {
		registry.manifests["tsic404/kos-control-plane"] = map[string]fakeStoredManifest{}
	}
	if registry.blobs["tsic404/kos-control-plane"] == nil {
		registry.blobs["tsic404/kos-control-plane"] = map[string][]byte{}
	}
	for digest, manifest := range repo.manifests {
		registry.manifests["tsic404/kos-control-plane"][digest] = fakeStoredManifest{mediaType: manifest.mediaType, raw: manifest.raw}
	}
	for digest, blob := range repo.blobs {
		registry.blobs["tsic404/kos-control-plane"][digest] = blob
	}
	return controlPlaneFixture{
		reference:    "ghcr.io/tsic404/kos-control-plane@" + indexDigest,
		targetDigest: indexDigest,
		evidence: CapabilityEvidence{
			Digest: indexDigest, Supported: true, Platforms: evidencePlatforms,
		},
	}
}

func fakeBuildCLI(_ string, index []byte, _ Platform, output string) error {
	return os.WriteFile(output, index, 0o700)
}

func fakeRunCLI(binaryPath string) ([]byte, error) {
	return os.ReadFile(binaryPath)
}

func newTestPublisher(t *testing.T, registry *fakeRegistry, store LedgerStore) *Publisher {
	t.Helper()
	return &Publisher{
		Registry:              registry.ghcrClient(),
		Ledger:                store,
		MigrationSourceCommit: strings.Repeat("1", 40),
		MigrationIndexSHA256:  sha256Hex([]byte("[]\n")),
		MigrationIndex:        []byte("[]\n"),
		LocalPlatform:         linuxAMD64(),
		CleanSource:           func(string) (string, error) { return "abc123", nil },
		BuildCLI:              fakeBuildCLI,
		RunCLI:                fakeRunCLI,
		ReadMigrationIndex:    func(string, string, string) ([]byte, error) { return []byte("[]\n"), nil },
		TempRoot:              t.TempDir(),
	}
}

func pairIndexFromRegistry(t *testing.T, registry *fakeRegistry, digest string) (Pair, []CapabilityRecord) {
	t.Helper()
	repo := registry.ghcrClient().Repository("tsic404/kosadm")
	_, manifestBytes, err := repo.ReadManifest(digest)
	if err != nil {
		t.Fatalf("read pair manifest %s: %v", digest, err)
	}
	verified, err := VerifyPairArtifact(digest, manifestBytes, repo)
	if err != nil {
		t.Fatalf("verify pair %s: %v", digest, err)
	}
	entry, _ := verified.Pair.Platform(linuxAMD64().GOOS, linuxAMD64().GOARCH)
	indexRecords, err := ParseCapabilityRecords(verified.CLIs[entry.Asset])
	if err != nil {
		t.Fatalf("parse embedded index: %v", err)
	}
	return verified.Pair, indexRecords
}

func requireCapabilityRecords(t *testing.T, records []CapabilityRecord, want ...CapabilityRecord) {
	t.Helper()
	if len(records) != len(want) {
		t.Fatalf("capability index = %+v, want %+v", records, want)
	}
	for index := range want {
		if records[index] != want[index] {
			t.Fatalf("capability index[%d] = %+v, want %+v (all: %+v)", index, records[index], want[index], records)
		}
	}
}

func ledgerHasDigest(ledger Ledger, digest string) bool {
	for _, release := range ledger.Releases {
		if release.PairDigest == digest {
			return true
		}
	}
	return false
}

func TestPublisher__publishesVerifiesAndPromotesACandidate(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	github.seedBranch(t, string(ledgerBytes(t)))
	store := github.store()
	controlPlane := seedControlPlane(t, registry, "release-a")
	publisher := newTestPublisher(t, registry, store)
	evidence := EvidenceDocument{Target: controlPlane.evidence}

	candidate, err := publisher.Publish("v0.1.0", controlPlane.reference, evidence)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if candidate.PairDigest == "" || candidate.BaselinePairDigest != "" {
		t.Fatalf("candidate = %+v", candidate)
	}
	pair, records := pairIndexFromRegistry(t, registry, candidate.PairDigest)
	if pair.ReleaseID != "v0.1.0" || pair.ControlPlaneImage != controlPlane.reference || len(pair.CLI) != 2 {
		t.Fatalf("published pair = %+v", pair)
	}
	if len(records) != 1 || records[0].Digest != controlPlane.targetDigest || !records[0].Supported {
		t.Fatalf("published index = %+v", records)
	}
	if _, err := store.ReadHead(); err != nil {
		t.Fatalf("read ledger before promotion: %v", err)
	}
	if head := githubHead(t, store); len(head.Ledger.Releases) != 0 {
		t.Fatalf("Publish registered the candidate: %+v", head.Ledger.Releases)
	}

	result, err := publisher.PromoteCandidate("v0.1.0", controlPlane.reference, candidate.PairDigest, evidence)
	if err != nil {
		t.Fatalf("PromoteCandidate: %v", err)
	}
	if result.Idempotent || result.Candidate.PairDigest != candidate.PairDigest {
		t.Fatalf("promotion result = %+v", result)
	}
	head := githubHead(t, store)
	if bound, found := head.Ledger.Find("v0.1.0"); !found || bound != candidate.PairDigest {
		t.Fatalf("ledger binding = %q, %v", bound, found)
	}

	again, err := publisher.PromoteCandidate("v0.1.0", controlPlane.reference, candidate.PairDigest, evidence)
	if err != nil || !again.Idempotent || again.Commit != result.Commit {
		t.Fatalf("idempotent promotion = %+v, %v", again, err)
	}
	if head := githubHead(t, store); len(head.Ledger.Releases) != 1 {
		t.Fatalf("ledger grew on idempotent promotion: %+v", head.Ledger.Releases)
	}
	if _, err := publisher.Publish("v0.1.0", controlPlane.reference, evidence); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("publishing an already registered ID error = %v", err)
	}
	other := digestFilled("f")
	_, err = publisher.PromoteCandidate("v0.1.0", controlPlane.reference, other, evidence)
	var conflict ReleaseIDConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("promoting another digest error = %v", err)
	}
}

func githubHead(t *testing.T, store LedgerStore) LedgerHead {
	t.Helper()
	head, err := store.ReadHead()
	if err != nil {
		t.Fatalf("read ledger head: %v", err)
	}
	return head
}

func TestPublisher__extendsTheIndexFromTheRegisteredTipPair(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	github.seedBranch(t, string(ledgerBytes(t)))
	store := github.store()
	publisher := newTestPublisher(t, registry, store)
	first := seedControlPlane(t, registry, "release-a")
	firstCandidate, err := publisher.Publish("v0.1.0", first.reference, EvidenceDocument{Target: first.evidence})
	if err != nil {
		t.Fatalf("publish v0.1.0: %v", err)
	}
	if _, err := publisher.PromoteCandidate("v0.1.0", first.reference, firstCandidate.PairDigest, EvidenceDocument{Target: first.evidence}); err != nil {
		t.Fatalf("promote v0.1.0: %v", err)
	}
	second := seedControlPlane(t, registry, "release-b")
	secondCandidate, err := publisher.Publish("v0.2.0", second.reference, EvidenceDocument{Target: second.evidence})
	if err != nil {
		t.Fatalf("publish v0.2.0: %v", err)
	}
	if secondCandidate.BaselinePairDigest != firstCandidate.PairDigest {
		t.Fatalf("baseline = %q, want %q", secondCandidate.BaselinePairDigest, firstCandidate.PairDigest)
	}
	if _, err := publisher.PromoteCandidate("v0.2.0", second.reference, secondCandidate.PairDigest, EvidenceDocument{Target: second.evidence}); err != nil {
		t.Fatalf("promote v0.2.0: %v", err)
	}
	_, records := pairIndexFromRegistry(t, registry, secondCandidate.PairDigest)
	if len(records) != 2 || records[0] != (CapabilityRecord{Digest: first.targetDigest, Supported: true}) ||
		records[1] != (CapabilityRecord{Digest: second.targetDigest, Supported: true}) {
		t.Fatalf("second index = %+v, want both target digests", records)
	}
	head := githubHead(t, store)
	if len(head.Ledger.Releases) != 2 || head.Ledger.Releases[1].ReleaseID != "v0.2.0" {
		t.Fatalf("ledger = %+v", head.Ledger.Releases)
	}
}

func TestPublisher__staleCandidateReturnsPendingWithoutRegistering(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	github.seedBranch(t, string(ledgerBytes(t)))
	store := github.store()
	publisher := newTestPublisher(t, registry, store)
	first := seedControlPlane(t, registry, "release-a")
	firstCandidate, err := publisher.Publish("v0.1.0", first.reference, EvidenceDocument{Target: first.evidence})
	if err != nil {
		t.Fatalf("publish v0.1.0: %v", err)
	}
	if _, err := publisher.PromoteCandidate("v0.1.0", first.reference, firstCandidate.PairDigest, EvidenceDocument{Target: first.evidence}); err != nil {
		t.Fatalf("promote v0.1.0: %v", err)
	}
	// A competing release is built, accepted and registered while our next
	// candidate was built against v0.1.0.
	competing := seedControlPlane(t, registry, "release-b")
	competingCandidate, err := publisher.Publish("v0.1.5", competing.reference, EvidenceDocument{Target: competing.evidence})
	if err != nil {
		t.Fatalf("publish v0.1.5: %v", err)
	}
	next := seedControlPlane(t, registry, "release-c")
	nextCandidate, err := publisher.Publish("v0.2.0", next.reference, EvidenceDocument{Target: next.evidence})
	if err != nil {
		t.Fatalf("publish v0.2.0: %v", err)
	}
	head := githubHead(t, store)
	competingLedger := ledgerBytes(t,
		Release{ReleaseID: "v0.1.0", PairDigest: firstCandidate.PairDigest},
		Release{ReleaseID: "v0.1.5", PairDigest: competingCandidate.PairDigest},
	)
	if _, err := store.FastForward(head.Commit, competingLedger); err != nil {
		t.Fatalf("competing ledger append: %v", err)
	}
	result, err := publisher.PromoteCandidate("v0.2.0", next.reference, nextCandidate.PairDigest, EvidenceDocument{Target: next.evidence})
	if err != nil {
		t.Fatalf("PromoteCandidate: %v", err)
	}
	if !result.Pending || result.Idempotent {
		t.Fatalf("result = %+v, want a pending candidate", result)
	}
	if result.Candidate.PairDigest == nextCandidate.PairDigest {
		t.Fatal("stale candidate was reported as current without rebuilding")
	}
	_, records := pairIndexFromRegistry(t, registry, result.Candidate.PairDigest)
	requireCapabilityRecords(t, records,
		CapabilityRecord{Digest: first.targetDigest, Supported: true},
		CapabilityRecord{Digest: competing.targetDigest, Supported: true},
		CapabilityRecord{Digest: next.targetDigest, Supported: true},
	)
	head = githubHead(t, store)
	if len(head.Ledger.Releases) != 2 ||
		head.Ledger.Releases[0].ReleaseID != "v0.1.0" ||
		head.Ledger.Releases[1].ReleaseID != "v0.1.5" ||
		head.Ledger.Releases[0].PairDigest != firstCandidate.PairDigest ||
		head.Ledger.Releases[1].PairDigest != competingCandidate.PairDigest {
		t.Fatalf("pending candidate changed the ledger: %+v", head.Ledger.Releases)
	}
	if _, found := head.Ledger.Find("v0.2.0"); found || ledgerHasDigest(head.Ledger, nextCandidate.PairDigest) || ledgerHasDigest(head.Ledger, result.Candidate.PairDigest) {
		t.Fatalf("late candidate was registered before acceptance: %+v", head.Ledger.Releases)
	}
	// The rebuilt digest must pass pre-promotion acceptance before a later
	// promote registers it.
	accepted, err := publisher.PromoteCandidate("v0.2.0", next.reference, result.Candidate.PairDigest, EvidenceDocument{Target: next.evidence})
	if err != nil {
		t.Fatalf("PromoteCandidate accepted pending: %v", err)
	}
	if accepted.Pending || accepted.Candidate.PairDigest != result.Candidate.PairDigest {
		t.Fatalf("accepted result = %+v", accepted)
	}
	head = githubHead(t, store)
	if len(head.Ledger.Releases) != 3 ||
		head.Ledger.Releases[0].ReleaseID != "v0.1.0" ||
		head.Ledger.Releases[1].ReleaseID != "v0.1.5" ||
		head.Ledger.Releases[2].ReleaseID != "v0.2.0" ||
		head.Ledger.Releases[0].PairDigest != firstCandidate.PairDigest ||
		head.Ledger.Releases[1].PairDigest != competingCandidate.PairDigest ||
		head.Ledger.Releases[2].PairDigest != result.Candidate.PairDigest ||
		ledgerHasDigest(head.Ledger, nextCandidate.PairDigest) {
		t.Fatalf("ledger after accepting pending = %+v", head.Ledger.Releases)
	}
	readAccepted, err := store.Read(accepted.Commit)
	if err != nil || readAccepted.Commit != head.Commit || string(readAccepted.Raw) != string(head.Raw) ||
		len(readAccepted.Ledger.Releases) != 3 {
		t.Fatalf("accepted commit readback = %+v, %v; head = %+v", readAccepted, err, head)
	}
	_, acceptedRecords := pairIndexFromRegistry(t, registry, result.Candidate.PairDigest)
	requireCapabilityRecords(t, acceptedRecords,
		CapabilityRecord{Digest: first.targetDigest, Supported: true},
		CapabilityRecord{Digest: competing.targetDigest, Supported: true},
		CapabilityRecord{Digest: next.targetDigest, Supported: true},
	)
}

func TestPublisher__concurrentLedgerMoveReturnsPendingWithoutAppending(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	store := newMemoryLedgerStore(t, nil)
	publisher := newTestPublisher(t, registry, store)
	first := seedControlPlane(t, registry, "release-a")
	firstCandidate, err := publisher.Publish("v0.1.0", first.reference, EvidenceDocument{Target: first.evidence})
	if err != nil {
		t.Fatalf("publish v0.1.0: %v", err)
	}
	if _, err := publisher.PromoteCandidate("v0.1.0", first.reference, firstCandidate.PairDigest, EvidenceDocument{Target: first.evidence}); err != nil {
		t.Fatalf("promote v0.1.0: %v", err)
	}
	competing := seedControlPlane(t, registry, "release-b")
	competingCandidate, err := publisher.Publish("v0.1.5", competing.reference, EvidenceDocument{Target: competing.evidence})
	if err != nil {
		t.Fatalf("publish v0.1.5: %v", err)
	}
	next := seedControlPlane(t, registry, "release-c")
	nextCandidate, err := publisher.Publish("v0.2.0", next.reference, EvidenceDocument{Target: next.evidence})
	if err != nil {
		t.Fatalf("publish v0.2.0: %v", err)
	}
	store.onUpdate = func(s *memoryLedgerStore) {
		s.appendToBranch(t, "v0.1.5", competingCandidate.PairDigest)
	}
	result, err := publisher.PromoteCandidate("v0.2.0", next.reference, nextCandidate.PairDigest, EvidenceDocument{Target: next.evidence})
	if err != nil {
		t.Fatalf("PromoteCandidate: %v", err)
	}
	if !result.Pending {
		t.Fatalf("result = %+v, want a pending candidate", result)
	}
	if result.Candidate.PairDigest == nextCandidate.PairDigest {
		t.Fatal("write race returned the stale candidate as pending")
	}
	head := store.head(t)
	if len(head.Ledger.Releases) != 2 ||
		head.Ledger.Releases[0].ReleaseID != "v0.1.0" ||
		head.Ledger.Releases[1].ReleaseID != "v0.1.5" ||
		head.Ledger.Releases[0].PairDigest != firstCandidate.PairDigest ||
		head.Ledger.Releases[1].PairDigest != competingCandidate.PairDigest {
		t.Fatalf("write race appended an unaccepted digest: %+v", head.Ledger.Releases)
	}
	if _, found := head.Ledger.Find("v0.2.0"); found || ledgerHasDigest(head.Ledger, nextCandidate.PairDigest) || ledgerHasDigest(head.Ledger, result.Candidate.PairDigest) {
		t.Fatalf("late candidate was registered before acceptance: %+v", head.Ledger.Releases)
	}
	pendingHeadCommit := head.Commit
	if result.Candidate.BaselinePairDigest != competingCandidate.PairDigest {
		t.Fatalf("pending baseline = %q, want %q", result.Candidate.BaselinePairDigest, competingCandidate.PairDigest)
	}
	_, pendingRecords := pairIndexFromRegistry(t, registry, result.Candidate.PairDigest)
	requireCapabilityRecords(t, pendingRecords,
		CapabilityRecord{Digest: first.targetDigest, Supported: true},
		CapabilityRecord{Digest: competing.targetDigest, Supported: true},
		CapabilityRecord{Digest: next.targetDigest, Supported: true},
	)
	accepted, err := publisher.PromoteCandidate("v0.2.0", next.reference, result.Candidate.PairDigest, EvidenceDocument{Target: next.evidence})
	if err != nil {
		t.Fatalf("PromoteCandidate accepted pending: %v", err)
	}
	if accepted.Pending || accepted.Candidate.PairDigest != result.Candidate.PairDigest {
		t.Fatalf("accepted result = %+v", accepted)
	}
	head = store.head(t)
	if len(head.Ledger.Releases) != 3 ||
		head.Ledger.Releases[0] != (Release{ReleaseID: "v0.1.0", PairDigest: firstCandidate.PairDigest}) ||
		head.Ledger.Releases[1] != (Release{ReleaseID: "v0.1.5", PairDigest: competingCandidate.PairDigest}) ||
		head.Ledger.Releases[2] != (Release{ReleaseID: "v0.2.0", PairDigest: result.Candidate.PairDigest}) ||
		ledgerHasDigest(head.Ledger, nextCandidate.PairDigest) {
		t.Fatalf("ledger after accepting pending = %+v", head.Ledger.Releases)
	}
	readPending, err := store.Read(pendingHeadCommit)
	if err != nil || len(readPending.Ledger.Releases) != 2 ||
		readPending.Ledger.Releases[0].PairDigest != firstCandidate.PairDigest ||
		readPending.Ledger.Releases[1].PairDigest != competingCandidate.PairDigest {
		t.Fatalf("pending-head commit readback = %+v, %v", readPending, err)
	}
	readAccepted, err := store.Read(accepted.Commit)
	if err != nil || readAccepted.Commit != head.Commit || string(readAccepted.Raw) != string(head.Raw) ||
		len(readAccepted.Ledger.Releases) != 3 {
		t.Fatalf("accepted commit readback = %+v, %v; head = %+v", readAccepted, err, head)
	}
	_, finalRecords := pairIndexFromRegistry(t, registry, result.Candidate.PairDigest)
	requireCapabilityRecords(t, finalRecords,
		CapabilityRecord{Digest: first.targetDigest, Supported: true},
		CapabilityRecord{Digest: competing.targetDigest, Supported: true},
		CapabilityRecord{Digest: next.targetDigest, Supported: true},
	)
}

func TestPublisher__refusesMismatchedInputsAndStaleCandidates(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	github.seedBranch(t, string(ledgerBytes(t)))
	store := github.store()
	controlPlane := seedControlPlane(t, registry, "release-a")
	otherControlPlane := seedControlPlane(t, registry, "release-b")
	publisher := newTestPublisher(t, registry, store)
	evidence := EvidenceDocument{Target: controlPlane.evidence}
	candidate, err := publisher.Publish("v0.1.0", controlPlane.reference, evidence)
	if err != nil {
		t.Fatalf("publish fixture candidate: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(p *Publisher, releaseID, reference, digest string) (string, string, string)
		want   string
	}{
		{"candidate release id mismatch", func(p *Publisher, releaseID, reference, digest string) (string, string, string) {
			return "v9.9.9", reference, digest
		}, "declares releaseId"},
		{"candidate target mismatch", func(p *Publisher, releaseID, reference, digest string) (string, string, string) {
			return releaseID, otherControlPlane.reference, digest
		}, "targets"},
		{"invalid candidate digest", func(p *Publisher, releaseID, reference, digest string) (string, string, string) {
			return releaseID, reference, "not-a-digest"
		}, "candidate digest"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			releaseID, reference, digest := testCase.mutate(publisher, "v0.1.0", controlPlane.reference, candidate.PairDigest)
			if _, err := publisher.PromoteCandidate(releaseID, reference, digest, evidence); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("PromoteCandidate error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}

	if _, err := (&Publisher{}).Publish("v1", controlPlane.reference, evidence); err == nil {
		t.Fatal("nil ledger accepted")
	}
	if _, err := publisher.Publish("v2", "ghcr.io/tsic404/kos-control-plane:v0.1.0", evidence); err == nil {
		t.Fatal("tag-pinned control-plane image accepted")
	}
	if _, err := publisher.Publish("v2", "docker.io/tsic404/kos-control-plane@sha256:"+hexFilled("a"), evidence); err == nil || !strings.Contains(err.Error(), "official control-plane repository") {
		t.Fatalf("foreign control-plane repository error = %v", err)
	}
	if _, err := publisher.Publish("v2", "ghcr.io/attacker/kos-control-plane@"+controlPlane.targetDigest, evidence); err == nil || !strings.Contains(err.Error(), "official control-plane repository") {
		t.Fatalf("same digest in another repository error = %v", err)
	}
	if _, err := publisher.Publish("v2", "ghcr.io/tsic404/kos-control-plane-other@"+controlPlane.targetDigest, evidence); err == nil || !strings.Contains(err.Error(), "official control-plane repository") {
		t.Fatalf("similarly named repository error = %v", err)
	}
	if _, err := publisher.Publish("v2", controlPlane.reference, EvidenceDocument{}); err == nil {
		t.Fatalf("missing evidence accepted: %v", err)
	}
	if _, err := publisher.Publish("v2", controlPlane.reference, EvidenceDocument{Target: CapabilityEvidence{Digest: controlPlane.targetDigest, Supported: true, Platforms: controlPlane.evidence.Platforms[:1]}}); err == nil {
		t.Fatal("partial platform evidence accepted")
	}
	uncoveredLocal := newTestPublisher(t, registry, store)
	uncoveredLocal.LocalPlatform = Platform{GOOS: "windows", GOARCH: "amd64"}
	uncoveredLocal.RunCLI = func(string) ([]byte, error) {
		return nil, errors.New("local CLI must not run when the target does not cover the local platform")
	}
	if _, err := uncoveredLocal.Publish("v2", controlPlane.reference, evidence); err != nil {
		t.Fatalf("local platform absent from the target should still publish: %v", err)
	}
	publisher.LocalPlatform = linuxARM64()
	publisher.LocalPlatform = Platform{GOOS: "linux", GOARCH: "arm64"}
	if _, err := publisher.Publish("v3", controlPlane.reference, EvidenceDocument{Target: controlPlane.evidence}); err != nil {
		t.Fatalf("arm64 host is covered and should publish: %v", err)
	}
}

func TestPublisher__refusesBuildFailuresAndWrongHostExports(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	github.seedBranch(t, string(ledgerBytes(t)))
	store := github.store()
	controlPlane := seedControlPlane(t, registry, "release-a")
	evidence := EvidenceDocument{Target: controlPlane.evidence}

	failing := newTestPublisher(t, registry, store)
	failing.BuildCLI = func(string, []byte, Platform, string) error { return os.ErrPermission }
	if _, err := failing.Publish("v0.1.0", controlPlane.reference, evidence); err == nil || !strings.Contains(err.Error(), "permission") {
		t.Fatalf("build failure error = %v", err)
	}

	wrongExport := newTestPublisher(t, registry, store)
	wrongExport.RunCLI = func(string) ([]byte, error) { return []byte("[]\n"), nil }
	if _, err := wrongExport.Publish("v0.1.0", controlPlane.reference, evidence); err == nil || !strings.Contains(err.Error(), "exports index") {
		t.Fatalf("wrong export error = %v", err)
	}

	noEmbed := newTestPublisher(t, registry, store)
	noEmbed.BuildCLI = func(_ string, index []byte, _ Platform, output string) error {
		return os.WriteFile(output, []byte("binary-without-index-"+sha256Hex(index)), 0o700)
	}
	if _, err := noEmbed.Publish("v0.1.0", controlPlane.reference, evidence); err == nil || !strings.Contains(err.Error(), "does not embed") {
		t.Fatalf("missing embedded index error = %v", err)
	}

	staleSource := newTestPublisher(t, registry, store)
	staleSource.SourceCommit = "expected-commit"
	staleSource.CleanSource = func(string) (string, error) { return "other-commit", nil }
	if _, err := staleSource.Publish("v0.1.0", controlPlane.reference, evidence); err == nil || !strings.Contains(err.Error(), "want the fixed commit") {
		t.Fatalf("source commit mismatch error = %v", err)
	}

	foreign := newTestPublisher(t, registry, store)
	foreign.Registry = &RegistryClient{BaseURL: "https://example.test", HTTPClient: registry.ghcrClient().HTTPClient}
	if _, err := foreign.Publish("v0.1.0", controlPlane.reference, evidence); err == nil || !strings.Contains(err.Error(), "does not serve") {
		t.Fatalf("foreign registry error = %v", err)
	}

	if _, err := (&Publisher{}).Publish("v1", controlPlane.reference, evidence); err == nil {
		t.Fatal("publisher without ledger accepted")
	}
	if _, err := (&Publisher{Ledger: store}).PromoteCandidate("v1", controlPlane.reference, digestFilled("a"), evidence); err == nil {
		t.Fatal("publisher without registry accepted")
	}
}

func TestPublisher__publishesAnARMOnlyPairOnAnAMD64HostWithoutExecutingIt(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	github.seedBranch(t, string(ledgerBytes(t)))
	controlPlane := seedControlPlanePlatforms(t, registry, "arm-only", []Platform{linuxARM64()})
	publisher := newTestPublisher(t, registry, github.store())
	runCalls := 0
	publisher.RunCLI = func(string) ([]byte, error) {
		runCalls++
		return nil, errors.New("an ARM-only pair must not execute its CLI on amd64")
	}
	candidate, err := publisher.Publish("v0.1.0", controlPlane.reference, EvidenceDocument{Target: controlPlane.evidence})
	if err != nil {
		t.Fatalf("Publish ARM-only: %v", err)
	}
	if runCalls != 0 {
		t.Fatalf("RunCLI calls = %d, want 0 for an ARM-only pair on amd64", runCalls)
	}
	pair, records := pairIndexFromRegistryForPlatform(t, registry, candidate.PairDigest, linuxARM64())
	if len(pair.CLI) != 1 || pair.CLI[0].GOARCH != "arm64" || len(records) != 1 || !records[0].Supported {
		t.Fatalf("ARM-only pair = %+v, index = %+v", pair, records)
	}
	promoted, err := publisher.PromoteCandidate("v0.1.0", controlPlane.reference, candidate.PairDigest, EvidenceDocument{Target: controlPlane.evidence})
	if err != nil {
		t.Fatalf("PromoteCandidate ARM-only: %v", err)
	}
	if promoted.Pending || runCalls != 0 {
		t.Fatalf("promoted = %+v, RunCLI calls = %d; want registration without executing an ARM-only CLI on amd64", promoted, runCalls)
	}
	if head := githubHead(t, github.store()); len(head.Ledger.Releases) != 1 || head.Ledger.Releases[0].PairDigest != candidate.PairDigest {
		t.Fatalf("ledger = %+v", head.Ledger.Releases)
	}
}

func pairIndexFromRegistryForPlatform(t *testing.T, registry *fakeRegistry, digest string, platform Platform) (Pair, []CapabilityRecord) {
	t.Helper()
	repo := registry.ghcrClient().Repository("tsic404/kosadm")
	_, manifestBytes, err := repo.ReadManifest(digest)
	if err != nil {
		t.Fatalf("read pair manifest %s: %v", digest, err)
	}
	verified, err := VerifyPairArtifact(digest, manifestBytes, repo)
	if err != nil {
		t.Fatalf("verify pair %s: %v", digest, err)
	}
	entry, found := verified.Pair.Platform(platform.GOOS, platform.GOARCH)
	if !found {
		t.Fatalf("pair %s has no %s/%s CLI", digest, platform.GOOS, platform.GOARCH)
	}
	records, err := ParseCapabilityRecords(verified.CLIs[entry.Asset])
	if err != nil {
		t.Fatalf("parse embedded index: %v", err)
	}
	return verified.Pair, records
}

func registerBaselinePair(t *testing.T, registry *fakeRegistry, control controlPlaneFixture, releaseID string, index []byte, platforms []Platform) string {
	t.Helper()
	clis := make([]cliFixture, 0, len(platforms))
	for _, platform := range platforms {
		clis = append(clis, cliFixture{
			Platform: platform,
			Asset:    AssetName(releaseID, platform),
			Bytes:    append([]byte(nil), index...),
		})
	}
	_, manifestBytes, manifestDigest, pairRepo := buildPairArtifact(t, releaseID, control.reference, index, clis)
	if registry.manifests["tsic404/kosadm"] == nil {
		registry.manifests["tsic404/kosadm"] = map[string]fakeStoredManifest{}
	}
	if registry.blobs["tsic404/kosadm"] == nil {
		registry.blobs["tsic404/kosadm"] = map[string][]byte{}
	}
	registry.manifests["tsic404/kosadm"][manifestDigest] = fakeStoredManifest{mediaType: PairManifestMedia, raw: manifestBytes}
	for digest, blob := range pairRepo.blobs {
		registry.blobs["tsic404/kosadm"][digest] = blob
	}
	return manifestDigest
}

func TestPublisher__inheritsTheBaselineIndexAcrossDifferentSinglePlatformPairs(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	baselineControl := seedControlPlanePlatforms(t, registry, "baseline-arm", []Platform{linuxARM64()})
	baselineIndex := mustEncodeIndex(t, CapabilityRecord{Digest: baselineControl.targetDigest, Supported: true})
	baselineDigest := registerBaselinePair(t, registry, baselineControl, "v0.1.0", baselineIndex, []Platform{linuxARM64()})
	github.seedBranch(t, string(ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: baselineDigest})))
	publisher := newTestPublisher(t, registry, github.store())
	nextControl := seedControlPlanePlatforms(t, registry, "next-amd64", []Platform{linuxAMD64()})
	candidate, err := publisher.Publish("v0.2.0", nextControl.reference, EvidenceDocument{Target: nextControl.evidence})
	if err != nil {
		t.Fatalf("Publish across single-platform pairs: %v", err)
	}
	if candidate.BaselinePairDigest != baselineDigest {
		t.Fatalf("baseline = %q, want %q", candidate.BaselinePairDigest, baselineDigest)
	}
	_, records := pairIndexFromRegistryForPlatform(t, registry, candidate.PairDigest, linuxAMD64())
	if len(records) != 2 || records[0].Digest != baselineControl.targetDigest || records[1].Digest != nextControl.targetDigest {
		t.Fatalf("inherited index = %+v, want old and new digests", records)
	}
	if _, err := publisher.PromoteCandidate("v0.2.0", nextControl.reference, candidate.PairDigest, EvidenceDocument{Target: nextControl.evidence}); err != nil {
		t.Fatalf("promote v0.2.0: %v", err)
	}
	reverseControl := seedControlPlanePlatforms(t, registry, "reverse-arm", []Platform{linuxARM64()})
	reverseCandidate, err := publisher.Publish("v0.2.1", reverseControl.reference, EvidenceDocument{Target: reverseControl.evidence})
	if err != nil {
		t.Fatalf("Publish amd64 baseline to arm64 target: %v", err)
	}
	_, reverseRecords := pairIndexFromRegistryForPlatform(t, registry, reverseCandidate.PairDigest, linuxARM64())
	if len(reverseRecords) != 3 {
		t.Fatalf("reverse inherited index = %+v, want all three digests", reverseRecords)
	}
	if _, err := publisher.PromoteCandidate("v0.2.1", reverseControl.reference, reverseCandidate.PairDigest, EvidenceDocument{Target: reverseControl.evidence}); err != nil {
		t.Fatalf("promote v0.2.1: %v", err)
	}
	if head := githubHead(t, github.store()); len(head.Ledger.Releases) != 3 || head.Ledger.Releases[2].ReleaseID != "v0.2.1" {
		t.Fatalf("ledger after single-platform conversions = %+v", head.Ledger.Releases)
	}
}

func TestPublisher__migrationBindsTheFixedOldCommitIndexAndActualPlatforms(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	github.seedBranch(t, string(ledgerBytes(t)))
	oldControl := seedControlPlane(t, registry, "old-release")
	target := seedControlPlane(t, registry, "new-release")
	oldIndex := []byte(`[
  {"digest":"` + oldControl.targetDigest + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + oldControl.targetDigest + `","shared-class-delete-approvals/v1":true}
]`)
	oldCommit := strings.Repeat("a", 40)
	oldHash := sha256Hex(oldIndex)
	evidence := EvidenceDocument{
		Target:   target.evidence,
		Migrated: []CapabilityEvidence{oldControl.evidence},
	}
	newPublisher := func() *Publisher {
		publisher := newTestPublisher(t, registry, github.store())
		publisher.MigrationSourceCommit = oldCommit
		publisher.MigrationIndexSHA256 = oldHash
		publisher.MigrationIndex = oldIndex
		publisher.ReadMigrationIndex = func(sourceDir, commit, sourceCommit string) ([]byte, error) {
			if commit != oldCommit {
				return nil, fmt.Errorf("read migration commit %q, want %q", commit, oldCommit)
			}
			return append([]byte(nil), oldIndex...), nil
		}
		return publisher
	}
	candidate, err := newPublisher().Publish("v0.1.0", target.reference, evidence)
	if err != nil {
		t.Fatalf("Publish migrating old index: %v", err)
	}
	if candidate.MigrationSourceCommit != oldCommit || candidate.MigrationIndexSHA256 != oldHash {
		t.Fatalf("candidate migration binding = %+v", candidate)
	}
	_, records := pairIndexFromRegistry(t, registry, candidate.PairDigest)
	if len(records) != 2 || records[0].Digest != oldControl.targetDigest || records[1].Digest != target.targetDigest {
		t.Fatalf("migrated index = %+v, want old (folded) and target", records)
	}

	missingPlatform := EvidenceDocument{
		Target: target.evidence,
		Migrated: []CapabilityEvidence{{
			Digest: oldControl.targetDigest, Supported: true,
			Platforms: append([]PlatformEvidence(nil), oldControl.evidence.Platforms[:1]...),
		}},
	}
	if _, err := newPublisher().Publish("v0.1.1", target.reference, missingPlatform); err == nil || !strings.Contains(err.Error(), "covers no linux/arm64") {
		t.Fatalf("partial migrated platforms error = %v", err)
	}
	wrongPlatforms := append([]PlatformEvidence(nil), oldControl.evidence.Platforms...)
	wrongPlatforms[1].ManifestDigest = digestFilled("8")
	wrongChild := EvidenceDocument{
		Target: target.evidence,
		Migrated: []CapabilityEvidence{{
			Digest: oldControl.targetDigest, Supported: true, Platforms: wrongPlatforms,
		}},
	}
	if _, err := newPublisher().Publish("v0.1.2", target.reference, wrongChild); err == nil || !strings.Contains(err.Error(), "names manifest") {
		t.Fatalf("wrong child manifest error = %v", err)
	}
	wrongHash := newPublisher()
	wrongHash.MigrationIndexSHA256 = sha256Hex([]byte("other"))
	if _, err := wrongHash.Publish("v0.1.3", target.reference, evidence); err == nil || !strings.Contains(err.Error(), "want the fixed") {
		t.Fatalf("wrong migration index hash error = %v", err)
	}
	wrongBaseline := newPublisher()
	wrongBaseline.MigrationIndex = []byte("[]\n")
	if _, err := wrongBaseline.Publish("v0.1.4", target.reference, evidence); err == nil || !strings.Contains(err.Error(), "does not match the index preserved") {
		t.Fatalf("different baseline bytes error = %v", err)
	}
	unfixed := newTestPublisher(t, registry, github.store())
	unfixed.MigrationSourceCommit = ""
	unfixed.MigrationIndexSHA256 = ""
	if _, err := unfixed.Publish("v0.1.5", target.reference, evidence); err == nil || !strings.Contains(err.Error(), "fixed old source commit") {
		t.Fatalf("unfixed migration error = %v", err)
	}
}

func TestReadMigrationIndexAtCommit__readsTheFixedAncestorCommit(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if _, err := runGit(directory, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	run("init")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.test")
	indexPath := filepath.Join(directory, "pkg", "install", "capability_index.json")
	if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	oldIndex := []byte(`[{"digest":"sha256:` + hexFilled("a") + `","shared-class-delete-approvals/v1":true}]`)
	if err := os.WriteFile(indexPath, oldIndex, 0o600); err != nil {
		t.Fatalf("write old index: %v", err)
	}
	run("add", "pkg/install/capability_index.json")
	run("commit", "-m", "old index")
	oldCommit, err := runGit(directory, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse old: %v", err)
	}
	oldCommit = strings.TrimSpace(oldCommit)
	if err := os.WriteFile(indexPath, []byte("[]\n"), 0o600); err != nil {
		t.Fatalf("write new index: %v", err)
	}
	run("commit", "-am", "new index")
	sourceCommit, err := runGit(directory, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse new: %v", err)
	}
	sourceCommit = strings.TrimSpace(sourceCommit)
	raw, err := ReadMigrationIndexAtCommit(directory, oldCommit, sourceCommit)
	if err != nil {
		t.Fatalf("ReadMigrationIndexAtCommit: %v", err)
	}
	if !bytes.Equal(raw, oldIndex) {
		t.Fatalf("migration index = %q, want %q", raw, oldIndex)
	}
	if _, err := ReadMigrationIndexAtCommit(directory, sourceCommit, oldCommit); err == nil || !strings.Contains(err.Error(), "not an ancestor") {
		t.Fatalf("non-ancestor migration commit error = %v", err)
	}
	if _, err := ReadMigrationIndexAtCommit(directory, "not-a-commit", sourceCommit); err == nil {
		t.Fatal("malformed migration commit accepted")
	}
}

func TestEnsureCleanSource__requiresACleanCheckout(t *testing.T) {
	directory := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if _, err := runGit(directory, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	run("init")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.test")
	if err := os.WriteFile(filepath.Join(directory, "file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	run("add", "file.txt")
	run("commit", "-m", "fixture")
	commit, err := EnsureCleanSource(directory)
	if err != nil || len(commit) != 40 {
		t.Fatalf("EnsureCleanSource = %q, %v", commit, err)
	}
	if err := os.WriteFile(filepath.Join(directory, "file.txt"), []byte("changed"), 0o600); err != nil {
		t.Fatalf("modify fixture: %v", err)
	}
	if _, err := EnsureCleanSource(directory); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("dirty checkout error = %v", err)
	}
	if _, err := EnsureCleanSource(filepath.Join(directory, "missing")); err == nil {
		t.Fatal("missing checkout accepted")
	}
}

func TestBuildKosadmCLI__embedsTheOverlayIndexWithoutTouchingTheSource(t *testing.T) {
	sourceDir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve source dir: %v", err)
	}
	embeddedPath := filepath.Join(sourceDir, "pkg", "install", "capability_index.json")
	before, err := os.ReadFile(embeddedPath)
	if err != nil {
		t.Fatalf("read embedded index: %v", err)
	}
	index := []byte("[\n  {\n    \"digest\": \"" + digestFilled("e") + "\",\n    \"shared-class-delete-approvals/v1\": true\n  }\n]\n")
	output := filepath.Join(t.TempDir(), "kosadm")
	platform := Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
	if err := BuildKosadmCLI(sourceDir, index, platform, output); err != nil {
		t.Fatalf("BuildKosadmCLI: %v", err)
	}
	built, err := os.ReadFile(output)
	if err != nil {
		t.Fatalf("read built CLI: %v", err)
	}
	extracted, err := ExtractEmbeddedCapabilityIndex(built, sha256Hex(index))
	if err != nil || !bytes.Equal(extracted, index) {
		t.Fatalf("ExtractEmbeddedCapabilityIndex = %q, %v; want the exact embedded index", extracted, err)
	}
	exported, err := RunCapabilityIndex(output)
	if err != nil {
		t.Fatalf("RunCapabilityIndex: %v", err)
	}
	if !bytes.Equal(exported, index) {
		t.Fatalf("built CLI exported %q, want the overlay index", exported)
	}
	after, err := os.ReadFile(embeddedPath)
	if err != nil {
		t.Fatalf("read embedded index after build: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the overlay build changed the source checkout's embedded index")
	}
	if err := BuildKosadmCLI(filepath.Join(t.TempDir(), "missing"), index, platform, output); err == nil {
		t.Fatal("missing source checkout accepted")
	}
	emptySource := t.TempDir()
	if err := BuildKosadmCLI(emptySource, index, platform, output); err == nil || !strings.Contains(err.Error(), "capability index") {
		t.Fatalf("source without embedded index error = %v", err)
	}
}
