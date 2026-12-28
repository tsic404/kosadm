package releasepair

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

func digestFilled(character string) string {
	return "sha256:" + hexFilled(character)
}

func hexFilled(character string) string {
	text := ""
	for index := 0; index < 64; index++ {
		text += character
	}
	return text
}

type storedManifest struct {
	mediaType string
	raw       []byte
}

// memoryRepository is a content-addressed repository over two maps. It models
// only the read surface the pair checks use.
type memoryRepository struct {
	manifests map[string]storedManifest
	blobs     map[string][]byte
}

func newMemoryRepository() *memoryRepository {
	return &memoryRepository{manifests: map[string]storedManifest{}, blobs: map[string][]byte{}}
}

func (r *memoryRepository) ReadManifest(reference string) (string, []byte, error) {
	manifest, found := r.manifests[reference]
	if !found {
		return "", nil, fmt.Errorf("manifest %s not found", reference)
	}
	return manifest.mediaType, append([]byte(nil), manifest.raw...), nil
}

func (r *memoryRepository) ReadBlob(digest string) ([]byte, error) {
	blob, found := r.blobs[digest]
	if !found {
		return nil, fmt.Errorf("blob %s not found", digest)
	}
	return append([]byte(nil), blob...), nil
}

func (r *memoryRepository) addBlob(data []byte) string {
	digest := sha256Digest(data)
	r.blobs[digest] = append([]byte(nil), data...)
	return digest
}

func (r *memoryRepository) addManifest(mediaType string, raw []byte) string {
	digest := sha256Digest(raw)
	r.manifests[digest] = storedManifest{mediaType: mediaType, raw: append([]byte(nil), raw...)}
	return digest
}

func imageConfigBytes(osName, architecture, variant string) []byte {
	object := map[string]any{"os": osName, "architecture": architecture}
	if variant != "" {
		object["variant"] = variant
	}
	raw, err := json.Marshal(object)
	if err != nil {
		panic(err)
	}
	return raw
}

// addImageManifest stores one single-image manifest whose config names the
// given platform and returns its manifest digest.
func addImageManifest(repo *memoryRepository, osName, architecture, variant string) string {
	config := imageConfigBytes(osName, architecture, variant)
	configDigest := repo.addBlob(config)
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     OCIManifestMediaType,
		"config": map[string]any{
			"mediaType": OCIConfigMediaType,
			"digest":    configDigest,
			"size":      len(config),
		},
		"layers": []any{},
	})
	if err != nil {
		panic(err)
	}
	return repo.addManifest(OCIManifestMediaType, raw)
}

type indexChild struct {
	Platform        descriptorPlatform
	ManifestDigest  string
	ManifestSize    int64
	MediaType       string
	ConfigOS        string
	ConfigArch      string
	ConfigVariant   string
	SkipRegistryAdd bool
}

// addImageIndex builds an index over the given children, optionally adding an
// attestation descriptor, and returns the index manifest digest.
func addImageIndex(repo *memoryRepository, children []indexChild, withAttestation bool) string {
	descriptors := make([]any, 0, len(children)+1)
	for _, child := range children {
		manifestDigest := child.ManifestDigest
		manifestSize := child.ManifestSize
		mediaType := child.MediaType
		if mediaType == "" {
			mediaType = OCIManifestMediaType
		}
		configOS, configArch, configVariant := child.ConfigOS, child.ConfigArch, child.ConfigVariant
		if configOS == "" {
			configOS, configArch = child.Platform.OS, child.Platform.Architecture
		}
		if !child.SkipRegistryAdd {
			config := imageConfigBytes(configOS, configArch, configVariant)
			configDigest := repo.addBlob(config)
			raw, err := json.Marshal(map[string]any{
				"schemaVersion": 2,
				"mediaType":     OCIManifestMediaType,
				"config": map[string]any{
					"mediaType": OCIConfigMediaType,
					"digest":    configDigest,
					"size":      len(config),
				},
				"layers": []any{},
			})
			if err != nil {
				panic(err)
			}
			manifestDigest = repo.addManifest(OCIManifestMediaType, raw)
			manifestSize = int64(len(raw))
		}
		descriptors = append(descriptors, map[string]any{
			"mediaType": mediaType,
			"digest":    manifestDigest,
			"size":      manifestSize,
			"platform": map[string]any{
				"os":           child.Platform.OS,
				"architecture": child.Platform.Architecture,
				"variant":      child.Platform.Variant,
			},
		})
	}
	if withAttestation {
		descriptors = append(descriptors, map[string]any{
			"mediaType": OCIManifestMediaType,
			"digest":    digestFilled("f"),
			"size":      int64(2),
			"platform": map[string]any{
				"os":           "unknown",
				"architecture": "unknown",
				"variant":      "",
			},
			"annotations": map[string]any{AttestationAnnotation: AttestationManifest},
		})
	}
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     OCIIndexMediaType,
		"manifests":     descriptors,
	})
	if err != nil {
		panic(err)
	}
	return repo.addManifest(OCIIndexMediaType, raw)
}

type cliFixture struct {
	Platform Platform
	Asset    string
	Bytes    []byte
}

func linuxAMD64() Platform { return Platform{GOOS: "linux", GOARCH: "amd64"} }
func linuxARM64() Platform { return Platform{GOOS: "linux", GOARCH: "arm64"} }

// buildPairArtifact builds and stores one complete pair artifact. It returns
// the release-pair.json bytes, the manifest bytes, the fixed manifest digest
// and the repository holding the config and every layer.
func buildPairArtifact(t *testing.T, releaseID, controlPlaneImage string, indexBytes []byte, clis []cliFixture) ([]byte, []byte, string, *memoryRepository) {
	t.Helper()
	if indexBytes == nil {
		indexBytes = []byte("[]\n")
	}
	repo := newMemoryRepository()
	entries := make([]CLIEntry, 0, len(clis))
	for _, cli := range clis {
		entries = append(entries, CLIEntry{
			GOOS:   cli.Platform.GOOS,
			GOARCH: cli.Platform.GOARCH,
			Asset:  cli.Asset,
			SHA256: sha256Hex(cli.Bytes),
		})
	}
	pairBytes, err := json.Marshal(map[string]any{
		"schemaVersion":     1,
		"releaseId":         releaseID,
		"controlPlaneImage": controlPlaneImage,
		"indexSha256":       sha256Hex(indexBytes),
		"cli":               entries,
	})
	if err != nil {
		t.Fatalf("marshal pair: %v", err)
	}
	if _, err := ParsePair(pairBytes); err != nil {
		t.Fatalf("fixture pair is invalid: %v", err)
	}
	cliBlobs := map[string][]byte{}
	for _, cli := range clis {
		cliBlobs[cli.Asset] = cli.Bytes
	}
	manifestBytes, err := BuildPairManifest(pairBytes, cliBlobs)
	if err != nil {
		t.Fatalf("build pair manifest: %v", err)
	}
	repo.addBlob([]byte(EmptyConfigBytes))
	repo.addBlob(pairBytes)
	for _, cli := range clis {
		repo.addBlob(cli.Bytes)
	}
	manifestDigest := repo.addManifest(PairManifestMedia, manifestBytes)
	return pairBytes, manifestBytes, manifestDigest, repo
}

func ledgerBytes(t *testing.T, releases ...Release) []byte {
	t.Helper()
	raw, err := MarshalLedger(Ledger{SchemaVersion: 1, Releases: releases})
	if err != nil {
		t.Fatalf("marshal ledger: %v", err)
	}
	return raw
}

// memoryLedgerStore models refs/heads/release-pairs as a non-force fast-forward
// branch with injectable failures.
type memoryLedgerStore struct {
	mu           sync.Mutex
	commits      map[string]string
	parents      map[string]string
	current      string
	counter      int
	failBefore   int
	failAfter    int
	readErr      error
	failReadback bool
	onUpdate     func(store *memoryLedgerStore)
	updates      int
}

func newMemoryLedgerStore(t *testing.T, initial []byte) *memoryLedgerStore {
	t.Helper()
	if initial == nil {
		initial = ledgerBytes(t)
	}
	store := &memoryLedgerStore{commits: map[string]string{}, parents: map[string]string{}}
	commit := store.put("", string(initial))
	store.current = commit
	return store
}

func (s *memoryLedgerStore) put(parent, content string) string {
	s.counter++
	commit := fmt.Sprintf("commit-%d", s.counter)
	s.commits[commit] = content
	s.parents[commit] = parent
	return commit
}

func (s *memoryLedgerStore) head(t *testing.T) LedgerHead {
	t.Helper()
	head, err := s.ReadHead()
	if err != nil {
		t.Fatalf("read memory ledger head: %v", err)
	}
	return head
}

func (s *memoryLedgerStore) ReadHead() (LedgerHead, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readCurrent()
}

func (s *memoryLedgerStore) readCurrent() (LedgerHead, error) {
	if s.readErr != nil {
		return LedgerHead{}, s.readErr
	}
	return s.readAt(s.current)
}

func (s *memoryLedgerStore) Read(commit string) (LedgerHead, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readAt(commit)
}

func (s *memoryLedgerStore) readAt(commit string) (LedgerHead, error) {
	if s.readErr != nil {
		return LedgerHead{}, s.readErr
	}
	if s.failReadback {
		return LedgerHead{}, fmt.Errorf("readback failed")
	}
	content, found := s.commits[commit]
	if !found {
		return LedgerHead{}, fmt.Errorf("commit %s not found", commit)
	}
	ledger, err := ParseLedger([]byte(content))
	if err != nil {
		return LedgerHead{}, err
	}
	return LedgerHead{Commit: commit, Ledger: ledger, Raw: []byte(content)}, nil
}

func (s *memoryLedgerStore) FastForward(parent string, content []byte) (string, error) {
	s.mu.Lock()
	s.updates++
	hook := s.onUpdate
	s.onUpdate = nil
	s.mu.Unlock()
	if hook != nil {
		hook(s)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failBefore > 0 {
		s.failBefore--
		return "", fmt.Errorf("write interrupted before commit")
	}
	if parent != s.current {
		return "", fmt.Errorf("non-fast-forward: parent %s is not head %s", parent, s.current)
	}
	commit := s.put(parent, string(content))
	s.current = commit
	if s.failAfter > 0 {
		s.failAfter--
		return "", fmt.Errorf("response lost after commit")
	}
	return commit, nil
}

// appendToBranch simulates another publisher appending to the branch between a
// read and our update.
func (s *memoryLedgerStore) appendToBranch(t *testing.T, releaseID, pairDigest string) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	head, err := s.readCurrent()
	if err != nil {
		t.Fatalf("read head for competing append: %v", err)
	}
	next, _, err := AppendRelease(head.Ledger, releaseID, pairDigest)
	if err != nil {
		t.Fatalf("competing append: %v", err)
	}
	content, err := MarshalLedger(next)
	if err != nil {
		t.Fatalf("marshal competing ledger: %v", err)
	}
	commit := s.put(head.Commit, string(content))
	s.current = commit
	return commit
}
