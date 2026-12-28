package releasepair

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// shellCLI returns a tiny executable whose capability-index output is the
// given raw index bytes. It lets the documented Python reader run a real
// binary without compiling a multi-megabyte Go executable per case.
func shellCLI(index []byte) []byte {
	script := "#!/bin/sh\nprintf '%s' '" + strings.ReplaceAll(string(index), "'", "'\\''") + "'\n"
	return []byte(script)
}

func readerPairManifest(t *testing.T, pairBytes []byte, cliBlobs map[string][]byte, layers []manifestDescriptor) []byte {
	t.Helper()
	raw, err := json.Marshal(manifestDocument{
		SchemaVersion: 2,
		MediaType:     PairManifestMedia,
		ArtifactType:  PairArtifactType,
		Config: manifestDescriptor{
			MediaType: EmptyConfigMediaType,
			Digest:    EmptyConfigDigest,
			Size:      int64(len(EmptyConfigBytes)),
		},
		Layers: layers,
	})
	if err != nil {
		t.Fatalf("marshal reader manifest: %v", err)
	}
	return raw
}

func readerPairLayers(pairBytes []byte, cliBlobs map[string][]byte) []manifestDescriptor {
	layers := []manifestDescriptor{{
		MediaType:   PairLayerMediaType,
		Digest:      sha256Digest(pairBytes),
		Size:        int64(len(pairBytes)),
		Annotations: map[string]string{TitleAnnotation: PairLayerName},
	}}
	for asset, blob := range cliBlobs {
		layers = append(layers, manifestDescriptor{
			MediaType:   CLILayerMediaType,
			Digest:      sha256Digest(blob),
			Size:        int64(len(blob)),
			Annotations: map[string]string{TitleAnnotation: asset},
		})
	}
	return layers
}

func registerReaderPair(t *testing.T, registry *fakeRegistry, pairBytes []byte, cliBlobs map[string][]byte, manifestBytes []byte) string {
	t.Helper()
	repository := "tsic404/kosadm"
	if registry.manifests[repository] == nil {
		registry.manifests[repository] = map[string]fakeStoredManifest{}
	}
	if registry.blobs[repository] == nil {
		registry.blobs[repository] = map[string][]byte{}
	}
	registry.blobs[repository][sha256Digest([]byte(EmptyConfigBytes))] = []byte(EmptyConfigBytes)
	registry.blobs[repository][sha256Digest(pairBytes)] = pairBytes
	for _, blob := range cliBlobs {
		registry.blobs[repository][sha256Digest(blob)] = blob
	}
	digest := sha256Digest(manifestBytes)
	registry.manifests[repository][digest] = fakeStoredManifest{mediaType: PairManifestMedia, raw: manifestBytes}
	return digest
}

type readerFixture struct {
	registry      *fakeRegistry
	control       controlPlaneFixture
	pairBytes     []byte
	cliBlobs      map[string][]byte
	manifestBytes []byte
	digest        string
	index         []byte
}

func newReaderFixture(t *testing.T) readerFixture {
	t.Helper()
	registry := newFakeRegistry(t)
	control := seedControlPlane(t, registry, "reader")
	index := mustEncodeIndex(t, CapabilityRecord{Digest: control.targetDigest, Supported: true})
	cliBytes := shellCLI(index)
	cliBlobs := map[string][]byte{
		AssetName("v0.1.0", linuxAMD64()): cliBytes,
		AssetName("v0.1.0", linuxARM64()): cliBytes,
	}
	pairBytes, err := json.Marshal(map[string]any{
		"schemaVersion":     1,
		"releaseId":         "v0.1.0",
		"controlPlaneImage": control.reference,
		"indexSha256":       sha256Hex(index),
		"cli": []any{
			map[string]any{"goos": "linux", "goarch": "amd64", "asset": AssetName("v0.1.0", linuxAMD64()), "sha256": sha256Hex(cliBytes)},
			map[string]any{"goos": "linux", "goarch": "arm64", "asset": AssetName("v0.1.0", linuxARM64()), "sha256": sha256Hex(cliBytes)},
		},
	})
	if err != nil {
		t.Fatalf("marshal reader pair: %v", err)
	}
	manifestBytes := readerPairManifest(t, pairBytes, cliBlobs, readerPairLayers(pairBytes, cliBlobs))
	digest := registerReaderPair(t, registry, pairBytes, cliBlobs, manifestBytes)
	return readerFixture{
		registry: registry, control: control, pairBytes: pairBytes,
		cliBlobs: cliBlobs, manifestBytes: manifestBytes, digest: digest, index: index,
	}
}

const readerLedgerHeadPath = "/repos/tsic404/kos/git/ref/heads/release-pairs"

type readerRequestLog struct {
	mu    sync.Mutex
	paths []string
}

func (l *readerRequestLog) add(path string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.paths = append(l.paths, path)
}

func (l *readerRequestLog) has(path string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, requested := range l.paths {
		if requested == path {
			return true
		}
	}
	return false
}

func (l *readerRequestLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.paths...)
}

func runNamedReaderScript(t *testing.T, registry *fakeRegistry, manifestDigest string, ledgerHandler func(http.ResponseWriter, *http.Request) bool, extraArgs ...string) (int, string, *readerRequestLog) {
	t.Helper()
	requests := &readerRequestLog{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.add(r.URL.Path)
		if ledgerHandler != nil && ledgerHandler(w, r) {
			return
		}
		registry.serve(w, r)
	}))
	t.Cleanup(server.Close)
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "docs", "verify-release-pair.py"))
	if err != nil {
		t.Fatalf("resolve reader script: %v", err)
	}
	args := []string{
		scriptPath,
		"--manifest-digest", manifestDigest,
		"--registry-base", server.URL,
		"--raw-base", server.URL,
		"--api-base", server.URL,
	}
	args = append(args, extraArgs...)
	command := exec.Command("python3", args...)
	output, err := command.CombinedOutput()
	code := 0
	if err != nil {
		if exitError, ok := err.(*exec.ExitError); ok {
			code = exitError.ExitCode()
		} else {
			t.Fatalf("run reader script: %v: %s", err, output)
		}
	}
	return code, string(output), requests
}

func runReaderScript(t *testing.T, registry *fakeRegistry, ledgerCommit string, ledgerRaw []byte, manifestDigest string) (int, string) {
	t.Helper()
	rawPath := "/tsic404/kos/" + ledgerCommit + "/release-pairs.json"
	code, output, _ := runNamedReaderScript(t, registry, manifestDigest, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case readerLedgerHeadPath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ref":    "refs/heads/release-pairs",
				"object": map[string]any{"sha": ledgerCommit, "type": "commit"},
			})
			return true
		case rawPath:
			_, _ = w.Write(ledgerRaw)
			return true
		}
		return false
	})
	return code, output
}

func readerFixtureWithWrongCLIDigest(t *testing.T, fixture readerFixture) string {
	t.Helper()
	var pairObject map[string]any
	if err := json.Unmarshal(fixture.pairBytes, &pairObject); err != nil {
		t.Fatalf("decode pair: %v", err)
	}
	for _, rawEntry := range pairObject["cli"].([]any) {
		entry := rawEntry.(map[string]any)
		if entry["goos"] == "linux" && entry["goarch"] == "amd64" {
			entry["sha256"] = strings.Repeat("c", 64)
		}
	}
	pairBytes, err := json.Marshal(pairObject)
	if err != nil {
		t.Fatalf("marshal mismatched pair: %v", err)
	}
	manifestBytes := readerPairManifest(t, pairBytes, fixture.cliBlobs, readerPairLayers(pairBytes, fixture.cliBlobs))
	return registerReaderPair(t, fixture.registry, pairBytes, fixture.cliBlobs, manifestBytes)
}

func TestVerifyReleasePairScript__passesTheFormalReaderCheck(t *testing.T) {
	fixture := newReaderFixture(t)
	commit := strings.Repeat("b", 40)
	ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: fixture.digest})
	code, output := runReaderScript(t, fixture.registry, commit, ledger, fixture.digest)
	if code != 0 {
		t.Fatalf("reader script failed (%d):\n%s", code, output)
	}
	for _, want := range []string{
		"verdict: formal pair verification passed",
		"ledgerRepository: github.com/tsic404/kos",
		"ledgerBranch: refs/heads/release-pairs",
		"ledgerCommit: " + commit,
		"controlPlanePlatforms: linux/amd64, linux/arm64",
		"indexSha256: " + sha256Hex(fixture.index),
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("reader output missing %q:\n%s", want, output)
		}
	}
}

// TestVerifyReleasePairScript__rejectsInvalidArtifactsAndLedgerBindings
// covers the ADM-TC-137 reader rejections: an extra layer, a wrong layer media
// type, a platform-set mismatch, an invalid or duplicate-key ledger, an
// unregistered candidate, a nonofficial control-plane repository and a
// duplicate-key release-pair.json.
func TestVerifyReleasePairScript__rejectsInvalidArtifactsAndLedgerBindings(t *testing.T) {
	commit := strings.Repeat("b", 40)
	t.Run("extra layer", func(t *testing.T) {
		fixture := newReaderFixture(t)
		manifest := requireJSONObjectTest(t, fixture.manifestBytes)
		extra := []byte("extra")
		fixture.registry.blobs["tsic404/kosadm"][sha256Digest(extra)] = extra
		layers := manifest["layers"].([]any)
		manifest["layers"] = append(layers, map[string]any{
			"mediaType": CLILayerMediaType, "digest": sha256Digest(extra), "size": int64(len(extra)),
			"annotations": map[string]any{TitleAnnotation: "extra-cli"},
		})
		raw, _ := json.Marshal(manifest)
		digest := registerReaderPair(t, fixture.registry, fixture.pairBytes, fixture.cliBlobs, raw)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digest})
		code, output := runReaderScript(t, fixture.registry, commit, ledger, digest)
		if code == 0 || !strings.Contains(output, "layers but release-pair.json declares") {
			t.Fatalf("extra layer code = %d, output:\n%s", code, output)
		}
	})
	t.Run("wrong layer media type", func(t *testing.T) {
		fixture := newReaderFixture(t)
		manifest := requireJSONObjectTest(t, fixture.manifestBytes)
		for _, rawLayer := range manifest["layers"].([]any) {
			layer := rawLayer.(map[string]any)
			if layer["annotations"].(map[string]any)[TitleAnnotation] != PairLayerName {
				layer["mediaType"] = "application/x-tar"
				break
			}
		}
		raw, _ := json.Marshal(manifest)
		digest := registerReaderPair(t, fixture.registry, fixture.pairBytes, fixture.cliBlobs, raw)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digest})
		code, output := runReaderScript(t, fixture.registry, commit, ledger, digest)
		if code == 0 || !strings.Contains(output, "CLI layer media type") {
			t.Fatalf("wrong media type code = %d, output:\n%s", code, output)
		}
	})
	t.Run("platform set mismatch", func(t *testing.T) {
		fixture := newReaderFixture(t)
		// Declare only amd64 while the fixed control plane covers both.
		var pairObject map[string]any
		if err := json.Unmarshal(fixture.pairBytes, &pairObject); err != nil {
			t.Fatalf("decode pair: %v", err)
		}
		cli := pairObject["cli"].([]any)
		pairObject["cli"] = cli[:1]
		pairBytes, _ := json.Marshal(pairObject)
		cliBlobs := map[string][]byte{AssetName("v0.1.0", linuxAMD64()): fixture.cliBlobs[AssetName("v0.1.0", linuxAMD64())]}
		manifestBytes := readerPairManifest(t, pairBytes, cliBlobs, readerPairLayers(pairBytes, cliBlobs))
		digest := registerReaderPair(t, fixture.registry, pairBytes, cliBlobs, manifestBytes)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digest})
		code, output := runReaderScript(t, fixture.registry, commit, ledger, digest)
		if code == 0 || !strings.Contains(output, "control-plane image covers platforms") {
			t.Fatalf("platform mismatch code = %d, output:\n%s", code, output)
		}
	})
	t.Run("invalid ledger binding", func(t *testing.T) {
		fixture := newReaderFixture(t)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("f")})
		code, output := runReaderScript(t, fixture.registry, commit, ledger, fixture.digest)
		if code == 0 || !strings.Contains(output, "not to this pair manifest") {
			t.Fatalf("bad ledger binding code = %d, output:\n%s", code, output)
		}
	})
	t.Run("ledger duplicate JSON key", func(t *testing.T) {
		fixture := newReaderFixture(t)
		ledger := []byte(`{"schemaVersion":1,"schemaVersion":1,"releases":[{"releaseId":"v0.1.0","pairDigest":"` + fixture.digest + `"}]}`)
		code, output := runReaderScript(t, fixture.registry, commit, ledger, fixture.digest)
		if code == 0 || !strings.Contains(output, "duplicate object member") {
			t.Fatalf("duplicate ledger key code = %d, output:\n%s", code, output)
		}
	})
	t.Run("unregistered candidate", func(t *testing.T) {
		fixture := newReaderFixture(t)
		ledger := ledgerBytes(t)
		code, output := runReaderScript(t, fixture.registry, commit, ledger, fixture.digest)
		if code == 0 || !strings.Contains(output, "0 times, want exactly once") {
			t.Fatalf("unregistered candidate code = %d, output:\n%s", code, output)
		}
	})
	t.Run("nonofficial control-plane repository", func(t *testing.T) {
		fixture := newReaderFixture(t)
		var pairObject map[string]any
		if err := json.Unmarshal(fixture.pairBytes, &pairObject); err != nil {
			t.Fatalf("decode pair: %v", err)
		}
		pairObject["controlPlaneImage"] = "ghcr.io/attacker/kos-control-plane@" + fixture.control.targetDigest
		pairBytes, _ := json.Marshal(pairObject)
		manifestBytes := readerPairManifest(t, pairBytes, fixture.cliBlobs, readerPairLayers(pairBytes, fixture.cliBlobs))
		digest := registerReaderPair(t, fixture.registry, pairBytes, fixture.cliBlobs, manifestBytes)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digest})
		code, output := runReaderScript(t, fixture.registry, commit, ledger, digest)
		if code == 0 || !strings.Contains(output, "official ghcr.io/tsic404/kos-control-plane") {
			t.Fatalf("nonofficial control-plane repo code = %d, output:\n%s", code, output)
		}
	})
	t.Run("duplicate JSON key in release-pair.json", func(t *testing.T) {
		fixture := newReaderFixture(t)
		duplicate := []byte(`{"schemaVersion":1,"schemaVersion":1,"releaseId":"v0.1.0","controlPlaneImage":"` + fixture.control.reference + `","indexSha256":"` + sha256Hex(fixture.index) + `","cli":[]}`)
		manifestBytes := readerPairManifest(t, duplicate, fixture.cliBlobs, readerPairLayers(duplicate, fixture.cliBlobs))
		digest := registerReaderPair(t, fixture.registry, duplicate, fixture.cliBlobs, manifestBytes)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digest})
		code, output := runReaderScript(t, fixture.registry, commit, ledger, digest)
		if code == 0 || !strings.Contains(output, "duplicate object member") {
			t.Fatalf("duplicate pair key code = %d, output:\n%s", code, output)
		}
	})
	t.Run("CLI layer digest disagrees with declared sha256", func(t *testing.T) {
		fixture := newReaderFixture(t)
		digest := readerFixtureWithWrongCLIDigest(t, fixture)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digest})
		code, output := runReaderScript(t, fixture.registry, commit, ledger, digest)
		if code == 0 || !strings.Contains(output, "descriptor digest disagrees with release-pair.json sha256") {
			t.Fatalf("CLI digest mismatch code = %d, output:\n%s", code, output)
		}
	})
}

func TestVerifyReleasePairScript__candidateCheckPassesUnregisteredPair(t *testing.T) {
	fixture := newReaderFixture(t)
	commit := strings.Repeat("b", 40)
	ledger := ledgerBytes(t)
	formalCode, formalOutput := runReaderScript(t, fixture.registry, commit, ledger, fixture.digest)
	if formalCode == 0 || !strings.Contains(formalOutput, "0 times, want exactly once") {
		t.Fatalf("formal check of unregistered candidate code = %d, output:\n%s", formalCode, formalOutput)
	}
	outputDir := t.TempDir()
	code, output, requests := runNamedReaderScript(t, fixture.registry, fixture.digest, nil, "--candidate", "--output-dir", outputDir)
	if code != 0 {
		t.Fatalf("candidate check failed (%d):\n%s", code, output)
	}
	if strings.Contains(output, "formal pair verification passed") {
		t.Fatalf("candidate output reports a formal pass:\n%s", output)
	}
	for _, want := range []string{
		"verdict: candidate pair verification passed (not formal)",
		"ledgerBinding: skipped (pre-promotion candidate)",
		"outputDir: " + outputDir,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("candidate output missing %q:\n%s", want, output)
		}
	}
	for _, requested := range requests.snapshot() {
		if strings.HasPrefix(requested, "/repos/") || strings.HasPrefix(requested, "/tsic404/") {
			t.Fatalf("candidate check requested ledger endpoint %q", requested)
		}
	}
	pairBytes, err := os.ReadFile(filepath.Join(outputDir, PairLayerName))
	if err != nil || !bytes.Equal(pairBytes, fixture.pairBytes) {
		t.Fatalf("verified release-pair.json = %q, %v", pairBytes, err)
	}
	asset := AssetName("v0.1.0", linuxAMD64())
	cliBytes, err := os.ReadFile(filepath.Join(outputDir, asset))
	if err != nil || !bytes.Equal(cliBytes, fixture.cliBlobs[asset]) {
		t.Fatalf("verified CLI = %q, %v", cliBytes, err)
	}
	info, err := os.Stat(filepath.Join(outputDir, asset))
	if err != nil || info.Mode()&0o111 == 0 {
		t.Fatalf("verified CLI mode = %v, %v; want executable", info, err)
	}
}

func TestVerifyReleasePairScript__candidateCheckRejectsInvalidArtifacts(t *testing.T) {
	t.Run("extra layer", func(t *testing.T) {
		fixture := newReaderFixture(t)
		manifest := requireJSONObjectTest(t, fixture.manifestBytes)
		extra := []byte("extra")
		fixture.registry.blobs["tsic404/kosadm"][sha256Digest(extra)] = extra
		layers := manifest["layers"].([]any)
		manifest["layers"] = append(layers, map[string]any{
			"mediaType": CLILayerMediaType, "digest": sha256Digest(extra), "size": int64(len(extra)),
			"annotations": map[string]any{TitleAnnotation: "extra-cli"},
		})
		raw, _ := json.Marshal(manifest)
		digest := registerReaderPair(t, fixture.registry, fixture.pairBytes, fixture.cliBlobs, raw)
		outputDir := filepath.Join(t.TempDir(), "out")
		code, output, _ := runNamedReaderScript(t, fixture.registry, digest, nil, "--candidate", "--output-dir", outputDir)
		if code == 0 || !strings.Contains(output, "layers but release-pair.json declares") {
			t.Fatalf("candidate extra layer code = %d, output:\n%s", code, output)
		}
		if _, err := os.Stat(outputDir); !os.IsNotExist(err) {
			t.Fatalf("failed candidate check wrote output directory: %v", err)
		}
	})
	t.Run("platform set mismatch", func(t *testing.T) {
		fixture := newReaderFixture(t)
		var pairObject map[string]any
		if err := json.Unmarshal(fixture.pairBytes, &pairObject); err != nil {
			t.Fatalf("decode pair: %v", err)
		}
		cli := pairObject["cli"].([]any)
		pairObject["cli"] = cli[:1]
		pairBytes, _ := json.Marshal(pairObject)
		cliBlobs := map[string][]byte{AssetName("v0.1.0", linuxAMD64()): fixture.cliBlobs[AssetName("v0.1.0", linuxAMD64())]}
		manifestBytes := readerPairManifest(t, pairBytes, cliBlobs, readerPairLayers(pairBytes, cliBlobs))
		digest := registerReaderPair(t, fixture.registry, pairBytes, cliBlobs, manifestBytes)
		code, output, _ := runNamedReaderScript(t, fixture.registry, digest, nil, "--candidate")
		if code == 0 || !strings.Contains(output, "control-plane image covers platforms") {
			t.Fatalf("candidate platform mismatch code = %d, output:\n%s", code, output)
		}
	})
	t.Run("CLI layer digest disagrees with declared sha256", func(t *testing.T) {
		fixture := newReaderFixture(t)
		digest := readerFixtureWithWrongCLIDigest(t, fixture)
		code, output, _ := runNamedReaderScript(t, fixture.registry, digest, nil, "--candidate")
		if code == 0 || !strings.Contains(output, "descriptor digest disagrees with release-pair.json sha256") {
			t.Fatalf("candidate CLI digest mismatch code = %d, output:\n%s", code, output)
		}
	})
	t.Run("wrong layer media type", func(t *testing.T) {
		fixture := newReaderFixture(t)
		manifest := requireJSONObjectTest(t, fixture.manifestBytes)
		for _, rawLayer := range manifest["layers"].([]any) {
			layer := rawLayer.(map[string]any)
			if layer["annotations"].(map[string]any)[TitleAnnotation] != PairLayerName {
				layer["mediaType"] = "application/x-tar"
				break
			}
		}
		raw, _ := json.Marshal(manifest)
		digest := registerReaderPair(t, fixture.registry, fixture.pairBytes, fixture.cliBlobs, raw)
		code, output, _ := runNamedReaderScript(t, fixture.registry, digest, nil, "--candidate")
		if code == 0 || !strings.Contains(output, "CLI layer media type") {
			t.Fatalf("candidate wrong media type code = %d, output:\n%s", code, output)
		}
	})
	t.Run("nonofficial control-plane repository", func(t *testing.T) {
		fixture := newReaderFixture(t)
		var pairObject map[string]any
		if err := json.Unmarshal(fixture.pairBytes, &pairObject); err != nil {
			t.Fatalf("decode pair: %v", err)
		}
		pairObject["controlPlaneImage"] = "ghcr.io/attacker/kos-control-plane@" + fixture.control.targetDigest
		pairBytes, _ := json.Marshal(pairObject)
		manifestBytes := readerPairManifest(t, pairBytes, fixture.cliBlobs, readerPairLayers(pairBytes, fixture.cliBlobs))
		digest := registerReaderPair(t, fixture.registry, pairBytes, fixture.cliBlobs, manifestBytes)
		code, output, _ := runNamedReaderScript(t, fixture.registry, digest, nil, "--candidate")
		if code == 0 || !strings.Contains(output, "official ghcr.io/tsic404/kos-control-plane") {
			t.Fatalf("candidate nonofficial repo code = %d, output:\n%s", code, output)
		}
	})
}

func TestVerifyReleasePairScript__readsTheLedgerHeadByCommitWithoutFallback(t *testing.T) {
	commit := strings.Repeat("b", 40)
	otherCommit := strings.Repeat("c", 40)
	headResponse := func(w http.ResponseWriter, ref, sha, objectType string) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ref":    ref,
			"object": map[string]any{"sha": sha, "type": objectType},
		})
	}
	t.Run("branch head unreadable without kosadm fallback", func(t *testing.T) {
		fixture := newReaderFixture(t)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: fixture.digest})
		fallbackPath := "/tsic404/kosadm/" + commit + "/release-pairs.json"
		code, output, requests := runNamedReaderScript(t, fixture.registry, fixture.digest, func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case readerLedgerHeadPath:
				http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return true
			case fallbackPath:
				_, _ = w.Write(ledger)
				return true
			}
			return false
		})
		if code == 0 || !strings.Contains(output, "status 404") {
			t.Fatalf("branch head failure code = %d, output:\n%s", code, output)
		}
		if requests.has(fallbackPath) {
			t.Fatalf("reader script fell back to kosadm: %v", requests.snapshot())
		}
	})
	t.Run("record at the branch head unreadable without fallback", func(t *testing.T) {
		fixture := newReaderFixture(t)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: fixture.digest})
		kosRaw := "/tsic404/kos/" + commit + "/release-pairs.json"
		olderKosRaw := "/tsic404/kos/" + otherCommit + "/release-pairs.json"
		kosadmRaw := "/tsic404/kosadm/" + commit + "/release-pairs.json"
		code, output, requests := runNamedReaderScript(t, fixture.registry, fixture.digest, func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case readerLedgerHeadPath:
				headResponse(w, "refs/heads/release-pairs", commit, "commit")
				return true
			case kosRaw:
				http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return true
			case olderKosRaw, kosadmRaw:
				_, _ = w.Write(ledger)
				return true
			}
			return false
		})
		if code == 0 || !strings.Contains(output, kosRaw) {
			t.Fatalf("record read failure code = %d, output:\n%s", code, output)
		}
		if requests.has(olderKosRaw) || requests.has(kosadmRaw) {
			t.Fatalf("reader script fell back to another commit or kosadm: %v", requests.snapshot())
		}
	})
	t.Run("unexpected branch ref is refused", func(t *testing.T) {
		fixture := newReaderFixture(t)
		ledger := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: fixture.digest})
		code, output, requests := runNamedReaderScript(t, fixture.registry, fixture.digest, func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case readerLedgerHeadPath:
				headResponse(w, "refs/heads/main", commit, "commit")
				return true
			case "/tsic404/kos/" + commit + "/release-pairs.json":
				_, _ = w.Write(ledger)
				return true
			}
			return false
		})
		if code == 0 || !strings.Contains(output, "want refs/heads/release-pairs") {
			t.Fatalf("wrong ref code = %d, output:\n%s", code, output)
		}
		if requests.has("/tsic404/kos/" + commit + "/release-pairs.json") {
			t.Fatalf("reader script read a record from an unexpected ref: %v", requests.snapshot())
		}
	})
	t.Run("non-commit branch head is refused", func(t *testing.T) {
		fixture := newReaderFixture(t)
		code, output, _ := runNamedReaderScript(t, fixture.registry, fixture.digest, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == readerLedgerHeadPath {
				headResponse(w, "refs/heads/release-pairs", commit, "tag")
				return true
			}
			return false
		})
		if code == 0 || !strings.Contains(output, "is not a commit") {
			t.Fatalf("non-commit head code = %d, output:\n%s", code, output)
		}
	})
}

func requireJSONObjectTest(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	document, err := decodeDocument(raw)
	if err != nil {
		t.Fatalf("decode fixture manifest: %v", err)
	}
	object, err := requireObject(document)
	if err != nil {
		t.Fatalf("fixture manifest object: %v", err)
	}
	return object
}
