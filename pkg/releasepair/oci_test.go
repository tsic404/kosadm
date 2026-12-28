package releasepair

import (
	"encoding/json"
	"strings"
	"testing"
)

func fixtureCLIs() []cliFixture {
	return []cliFixture{
		{Platform: linuxAMD64(), Asset: "kosadm-v0.1.0-linux-amd64", Bytes: []byte("amd64-binary-bytes")},
		{Platform: linuxARM64(), Asset: "kosadm-v0.1.0-linux-arm64", Bytes: []byte("arm64-binary-bytes")},
	}
}

func fixturePair(t *testing.T, clis []cliFixture) ([]byte, []byte, string, *memoryRepository) {
	t.Helper()
	index := []byte(`[
  {
    "digest": "` + digestFilled("a") + `",
    "shared-class-delete-approvals/v1": true
  }
]
`)
	return buildPairArtifact(t, "v0.1.0", "ghcr.io/tsic404/kos-control-plane@"+digestFilled("a"), index, clis)
}

func TestBuildPairManifest__producesOneManifestWithBareBlobLayers(t *testing.T) {
	if got := sha256Digest([]byte(EmptyConfigBytes)); got != EmptyConfigDigest {
		t.Fatalf("EmptyConfigDigest = %s, want %s", EmptyConfigDigest, got)
	}
	clis := fixtureCLIs()
	pairBytes, manifestBytes, _, repo := fixturePair(t, clis)
	manifest, err := ParsePairManifest(manifestBytes)
	if err != nil {
		t.Fatalf("ParsePairManifest: %v", err)
	}
	if manifest.MediaType != PairManifestMedia || manifest.ArtifactType != PairArtifactType {
		t.Fatalf("manifest header = %+v", manifest)
	}
	if manifest.Config.Digest != EmptyConfigDigest || manifest.Config.MediaType != EmptyConfigMediaType || manifest.Config.Size != 2 {
		t.Fatalf("config descriptor = %+v", manifest.Config)
	}
	if len(manifest.Layers) != 3 {
		t.Fatalf("layers = %d, want release-pair.json plus two CLIs", len(manifest.Layers))
	}
	titles := map[string]descriptor{}
	for _, layer := range manifest.Layers {
		titles[layer.Title] = layer
		if err := verifyContentDigest(layer.Digest, mustReadBlob(t, repo, layer.Digest)); err != nil {
			t.Fatalf("layer %q digest: %v", layer.Title, err)
		}
	}
	pairLayer, found := titles[PairLayerName]
	if !found || pairLayer.MediaType != PairLayerMediaType || pairLayer.Digest != sha256Digest(pairBytes) {
		t.Fatalf("pair layer = %+v", pairLayer)
	}
	for _, cli := range clis {
		layer, found := titles[cli.Asset]
		if !found || layer.MediaType != CLILayerMediaType || layer.Title != cli.Asset {
			t.Fatalf("CLI layer %q = %+v", cli.Asset, layer)
		}
		if layer.Digest != sha256Digest(cli.Bytes) || layer.Size != int64(len(cli.Bytes)) {
			t.Fatalf("CLI layer %q descriptor = %+v", cli.Asset, layer)
		}
	}
}

func mustReadBlob(t *testing.T, repo *memoryRepository, digest string) []byte {
	t.Helper()
	blob, err := repo.ReadBlob(digest)
	if err != nil {
		t.Fatalf("read blob %s: %v", digest, err)
	}
	return blob
}

func TestBuildPairManifest__refusesMissingExtraOrMismatchedCLIs(t *testing.T) {
	pairBytes, _, _, _ := fixturePair(t, fixtureCLIs())
	first := fixtureCLIs()[0]
	second := fixtureCLIs()[1]
	if _, err := BuildPairManifest(pairBytes, map[string][]byte{first.Asset: first.Bytes}); err == nil || !strings.Contains(err.Error(), "supplied") {
		t.Fatalf("missing CLI error = %v", err)
	}
	if _, err := BuildPairManifest(pairBytes, map[string][]byte{
		first.Asset: first.Bytes, second.Asset: second.Bytes, "extra": []byte("x"),
	}); err == nil || !strings.Contains(err.Error(), "supplied") {
		t.Fatalf("extra CLI error = %v", err)
	}
	if _, err := BuildPairManifest(pairBytes, map[string][]byte{
		first.Asset: []byte("altered"), second.Asset: second.Bytes,
	}); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("mismatched CLI error = %v", err)
	}
	if _, err := BuildPairManifest([]byte("not json"), nil); err == nil {
		t.Fatal("invalid pair document accepted")
	}
}

func TestVerifyPairArtifact__readsTheCompletePairBack(t *testing.T) {
	pairBytes, manifestBytes, manifestDigest, repo := fixturePair(t, fixtureCLIs())
	verified, err := VerifyPairArtifact(manifestDigest, manifestBytes, repo)
	if err != nil {
		t.Fatalf("VerifyPairArtifact: %v", err)
	}
	if verified.ManifestDigest != manifestDigest || !strings.EqualFold(sha256Hex(verified.PairBytes), sha256Hex(pairBytes)) {
		t.Fatalf("verified = %+v", verified)
	}
	if verified.Pair.ReleaseID != "v0.1.0" || len(verified.CLIs) != 2 {
		t.Fatalf("verified pair = %+v", verified.Pair)
	}
	if string(verified.CLIs["kosadm-v0.1.0-linux-amd64"]) != "amd64-binary-bytes" {
		t.Fatalf("local CLI bytes = %q", verified.CLIs["kosadm-v0.1.0-linux-amd64"])
	}
	if _, err := VerifyPairArtifact(digestFilled("f"), manifestBytes, repo); err == nil || !strings.Contains(err.Error(), "content digest") {
		t.Fatalf("manifest digest mismatch error = %v", err)
	}
	missing := newMemoryRepository()
	if _, err := VerifyPairArtifact(manifestDigest, manifestBytes, missing); err == nil || !strings.Contains(err.Error(), "read pair config") {
		t.Fatalf("missing config error = %v", err)
	}
}

func decodeManifestMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	return document
}

func manifestLayerByTitle(t *testing.T, document map[string]any, title string) map[string]any {
	t.Helper()
	layers, ok := document["layers"].([]any)
	if !ok {
		t.Fatalf("manifest has no layers array")
	}
	for _, rawLayer := range layers {
		layer := rawLayer.(map[string]any)
		annotations, _ := layer["annotations"].(map[string]any)
		if annotations[TitleAnnotation] == title {
			return layer
		}
	}
	t.Fatalf("manifest has no layer %q", title)
	return nil
}

func TestVerifyPairArtifact__refusesMismatchedOrMissingLayers(t *testing.T) {
	_, manifestBytes, _, repo := fixturePair(t, fixtureCLIs())

	reverify := func(t *testing.T, mutate func(document map[string]any)) error {
		t.Helper()
		document := decodeManifestMap(t, manifestBytes)
		mutate(document)
		raw := marshalDocument(t, document)
		digest := repo.addManifest(PairManifestMedia, raw)
		_, err := VerifyPairArtifact(digest, raw, repo)
		return err
	}

	cases := []struct {
		name   string
		mutate func(document map[string]any)
		want   string
	}{
		{"artifact type", func(d map[string]any) { d["artifactType"] = "application/vnd.other" }, "artifactType"},
		{"schema version", func(d map[string]any) { d["schemaVersion"] = 1 }, "schemaVersion"},
		{"manifest media type", func(d map[string]any) { d["mediaType"] = OCIIndexMediaType }, "mediaType"},
		{"unexpected top-level member", func(d map[string]any) { d["extra"] = true }, "unexpected member"},
		{"config media type", func(d map[string]any) {
			d["config"].(map[string]any)["mediaType"] = "application/json"
		}, "empty OCI config"},
		{"config digest", func(d map[string]any) {
			d["config"].(map[string]any)["digest"] = digestFilled("f")
		}, "empty OCI config"},
		{"config size", func(d map[string]any) {
			d["config"].(map[string]any)["size"] = 3
		}, "empty OCI config"},
		{"layer external url", func(d map[string]any) {
			manifestLayerByTitle(t, d, PairLayerName)["urls"] = []any{"https://example.test/blob"}
		}, "unexpected member"},
		{"layer missing title", func(d map[string]any) {
			delete(manifestLayerByTitle(t, d, PairLayerName), "annotations")
		}, "title"},
		{"layer extra annotation", func(d map[string]any) {
			manifestLayerByTitle(t, d, PairLayerName)["annotations"].(map[string]any)["extra"] = "x"
		}, "unexpected member"},
		{"duplicate title", func(d map[string]any) {
			layers := d["layers"].([]any)
			duplicate := decodeManifestMap(t, marshalDocument(t, manifestLayerByTitle(t, d, PairLayerName)))
			d["layers"] = append(layers, duplicate)
		}, "more than once"},
		{"missing pair layer", func(d map[string]any) {
			layers := d["layers"].([]any)
			kept := []any{}
			for _, rawLayer := range layers {
				layer := rawLayer.(map[string]any)
				if layer["annotations"].(map[string]any)[TitleAnnotation] != PairLayerName {
					kept = append(kept, layer)
				}
			}
			d["layers"] = kept
		}, "no \"release-pair.json\" layer"},
		{"empty layer size", func(d map[string]any) {
			manifestLayerByTitle(t, d, PairLayerName)["size"] = 0
		}, "empty"},
		{"negative layer size", func(d map[string]any) {
			manifestLayerByTitle(t, d, PairLayerName)["size"] = -1
		}, "non-negative"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if err := reverify(t, testCase.mutate); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("VerifyPairArtifact error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestVerifyPairArtifact__refusesLayerTypeAndContentMismatches(t *testing.T) {
	_, manifestBytes, _, repo := fixturePair(t, fixtureCLIs())
	reverify := func(t *testing.T, mutate func(document map[string]any)) error {
		t.Helper()
		document := decodeManifestMap(t, manifestBytes)
		mutate(document)
		raw := marshalDocument(t, document)
		digest := repo.addManifest(PairManifestMedia, raw)
		_, err := VerifyPairArtifact(digest, raw, repo)
		return err
	}
	if err := reverify(t, func(d map[string]any) {
		manifestLayerByTitle(t, d, PairLayerName)["mediaType"] = CLILayerMediaType
	}); err == nil || !strings.Contains(err.Error(), "media type") {
		t.Fatalf("pair layer media type error = %v", err)
	}
	if err := reverify(t, func(d map[string]any) {
		manifestLayerByTitle(t, d, "kosadm-v0.1.0-linux-amd64")["mediaType"] = PairLayerMediaType
	}); err == nil || !strings.Contains(err.Error(), "media type") {
		t.Fatalf("CLI layer media type error = %v", err)
	}
	if err := reverify(t, func(d map[string]any) {
		layers := d["layers"].([]any)
		extraDigest := repo.addBlob([]byte("extra"))
		d["layers"] = append(layers, map[string]any{
			"mediaType":   CLILayerMediaType,
			"digest":      extraDigest,
			"size":        5,
			"annotations": map[string]any{TitleAnnotation: "extra-cli"},
		})
	}); err == nil || !strings.Contains(err.Error(), "carries 3 CLI layers") {
		t.Fatalf("extra CLI layer error = %v", err)
	}
	if err := reverify(t, func(d map[string]any) {
		layer := manifestLayerByTitle(t, d, PairLayerName)
		layer["digest"] = digestFilled("e")
	}); err == nil || !strings.Contains(err.Error(), "read pair layer") {
		t.Fatalf("missing pair blob error = %v", err)
	}
	if err := reverify(t, func(d map[string]any) {
		layer := manifestLayerByTitle(t, d, PairLayerName)
		layer["size"] = 1
	}); err == nil || !strings.Contains(err.Error(), "disagrees") {
		t.Fatalf("layer size mismatch error = %v", err)
	}

	// A tampered CLI blob stored under its advertised digest must be refused.
	cliLayer := manifestLayerByTitle(t, decodeManifestMap(t, manifestBytes), "kosadm-v0.1.0-linux-amd64")
	digest := cliLayer["digest"].(string)
	original := repo.blobs[digest]
	tampered := append([]byte(nil), original...)
	tampered[len(tampered)-1] ^= 0xff
	repo.blobs[digest] = tampered
	defer func() { repo.blobs[digest] = original }()
	if _, err := VerifyPairArtifact(sha256Digest(manifestBytes), manifestBytes, repo); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered CLI blob error = %v", err)
	}
}

func TestVerifyPairArtifact__refusesPairJSONThatDisagreesWithLayers(t *testing.T) {
	clis := fixtureCLIs()
	_, baseManifest, _, repo := fixturePair(t, clis)
	// Replace release-pair.json's amd64 sha256, store the new pair layer and
	// rebuild the manifest so only the JSON/layer relationship disagrees.
	pairDocument := validPairDocument()
	pairDocument["cli"] = []any{
		map[string]any{"goos": "linux", "goarch": "amd64", "asset": clis[0].Asset, "sha256": hexFilled("e")},
		map[string]any{"goos": "linux", "goarch": "arm64", "asset": clis[1].Asset, "sha256": sha256Hex(clis[1].Bytes)},
	}
	tamperedPair := marshalDocument(t, pairDocument)
	pairLayerDigest := repo.addBlob(tamperedPair)
	document := decodeManifestMap(t, baseManifest)
	pairLayer := manifestLayerByTitle(t, document, PairLayerName)
	pairLayer["digest"] = pairLayerDigest
	pairLayer["size"] = len(tamperedPair)
	raw := marshalDocument(t, document)
	digest := repo.addManifest(PairManifestMedia, raw)
	if _, err := VerifyPairArtifact(digest, raw, repo); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("pair JSON / layer mismatch error = %v", err)
	}
}

func TestParsePairManifest__refusesDuplicateKeysAndMalformedJSON(t *testing.T) {
	raw := []byte(`{"schemaVersion":2,"schemaVersion":2,"artifactType":"` + PairArtifactType + `","config":{},"layers":[]}`)
	if _, err := ParsePairManifest(raw); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate key error = %v", err)
	}
	if _, err := ParsePairManifest([]byte("{")); err == nil {
		t.Fatal("malformed manifest accepted")
	}
	if _, err := ParsePairManifest([]byte(`[]`)); err == nil || !strings.Contains(err.Error(), "object") {
		t.Fatalf("array manifest error = %v", err)
	}
}
