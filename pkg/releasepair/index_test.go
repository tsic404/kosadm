package releasepair

import (
	"fmt"
	"strings"
	"testing"
)

func testImage() []PlatformImage {
	return []PlatformImage{
		{Platform: linuxAMD64(), ManifestDigest: digestFilled("1")},
		{Platform: linuxARM64(), ManifestDigest: digestFilled("2")},
	}
}

func targetEvidence(digest string, image []PlatformImage) CapabilityEvidence {
	platforms := make([]PlatformEvidence, 0, len(image))
	for _, platformImage := range image {
		platforms = append(platforms, PlatformEvidence{
			GOOS:           platformImage.Platform.GOOS,
			GOARCH:         platformImage.Platform.GOARCH,
			ManifestDigest: platformImage.ManifestDigest,
			Positive:       true,
			Negative:       true,
		})
	}
	return CapabilityEvidence{Digest: digest, Supported: true, Platforms: platforms}
}

func migratedEvidence(digest string, supported bool) CapabilityEvidence {
	return CapabilityEvidence{
		Digest:    digest,
		Supported: supported,
		Platforms: []PlatformEvidence{{
			GOOS:           "linux",
			GOARCH:         "amd64",
			ManifestDigest: digestFilled("9"),
			Positive:       supported,
			Negative:       true,
		}},
	}
}

func migratedImagesFor(digests ...string) func(string) ([]PlatformImage, error) {
	return func(digest string) ([]PlatformImage, error) {
		for _, candidate := range digests {
			if candidate == digest {
				return []PlatformImage{{Platform: linuxAMD64(), ManifestDigest: digestFilled("9")}}, nil
			}
		}
		return nil, fmt.Errorf("no image fixture for %s", digest)
	}
}

func mustEncodeIndex(t *testing.T, records ...CapabilityRecord) []byte {
	t.Helper()
	raw, err := encodeCapabilityIndex(records)
	if err != nil {
		t.Fatalf("encode capability index: %v", err)
	}
	return raw
}

func TestParseCapabilityRecords__acceptsPublishedShapeAndRefusesMalformed(t *testing.T) {
	raw := []byte(`[
  {"digest":"` + digestFilled("a") + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + digestFilled("a") + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + digestFilled("b") + `","shared-class-delete-approvals/v1":false}
]`)
	records, err := ParseCapabilityRecords(raw)
	if err != nil {
		t.Fatalf("ParseCapabilityRecords: %v", err)
	}
	if len(records) != 3 || records[0].Digest != digestFilled("a") || records[2].Supported {
		t.Fatalf("records = %+v", records)
	}
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"object root", `{"digest":"` + digestFilled("a") + `"}`, "not a JSON array"},
		{"entry not object", `["x"]`, "object"},
		{"missing digest", `[{"shared-class-delete-approvals/v1":true}]`, "missing member"},
		{"missing capability", `[{"digest":"` + digestFilled("a") + `"}]`, "missing member"},
		{"extra member", `[{"digest":"` + digestFilled("a") + `","shared-class-delete-approvals/v1":true,"x":1}]`, "unexpected member"},
		{"bad digest", `[{"digest":"sha256:abc","shared-class-delete-approvals/v1":true}]`, "digest"},
		{"non-bool value", `[{"digest":"` + digestFilled("a") + `","shared-class-delete-approvals/v1":"true"}]`, "boolean"},
		{"duplicate key", `[{"digest":"` + digestFilled("a") + `","digest":"` + digestFilled("b") + `","shared-class-delete-approvals/v1":true}]`, "duplicate"},
		{"trailing content", `[] []`, "trailing"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := ParseCapabilityRecords([]byte(testCase.raw)); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("ParseCapabilityRecords error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
	if _, err := ParseCapabilityRecords([]byte{0xff}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("non-UTF8 error = %v", err)
	}
}

func TestBuildInitialIndex__keepsEvidencedOldEntriesAndAppendsTargetTrue(t *testing.T) {
	image := testImage()
	target := digestFilled("b")
	oldSupported := digestFilled("a")
	oldUnsupported := digestFilled("c")
	source := []byte(`[
  {"digest":"` + oldSupported + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + oldSupported + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + oldUnsupported + `","shared-class-delete-approvals/v1":false}
]`)
	evidence := EvidenceDocument{
		Target: targetEvidence(target, image),
		Migrated: []CapabilityEvidence{
			migratedEvidence(oldSupported, true),
			migratedEvidence(oldUnsupported, false),
		},
	}
	built, err := BuildInitialIndex(source, target, image, evidence, migratedImagesFor(oldSupported, oldUnsupported))
	if err != nil {
		t.Fatalf("BuildInitialIndex: %v", err)
	}
	records, err := ParseCapabilityRecords(built)
	if err != nil {
		t.Fatalf("parse built index: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("records = %+v, want A, L and B", records)
	}
	if records[0] != (CapabilityRecord{Digest: oldSupported, Supported: true}) ||
		records[1] != (CapabilityRecord{Digest: oldUnsupported, Supported: false}) ||
		records[2] != (CapabilityRecord{Digest: target, Supported: true}) {
		t.Fatalf("records = %+v", records)
	}
	expected := fmt.Sprintf(`[
  {
    "digest": "%s",
    "shared-class-delete-approvals/v1": true
  },
  {
    "digest": "%s",
    "shared-class-delete-approvals/v1": false
  },
  {
    "digest": "%s",
    "shared-class-delete-approvals/v1": true
  }
]
`, oldSupported, oldUnsupported, target)
	if string(built) != expected {
		t.Fatalf("built index bytes:\n got %q\nwant %q", built, expected)
	}

	// Empty old index plus evidenced target is also a valid initial build.
	emptyBuilt, err := BuildInitialIndex([]byte("[]"), target, image, EvidenceDocument{Target: targetEvidence(target, image)}, nil)
	if err != nil {
		t.Fatalf("BuildInitialIndex from empty baseline: %v", err)
	}
	emptyRecords, err := ParseCapabilityRecords(emptyBuilt)
	if err != nil || len(emptyRecords) != 1 || emptyRecords[0].Digest != target || !emptyRecords[0].Supported {
		t.Fatalf("empty build = %+v, %v", emptyRecords, err)
	}

	// A source index that already records the target keeps exactly one entry.
	already := mustEncodeIndex(t, CapabilityRecord{Digest: target, Supported: true})
	alreadyBuilt, err := BuildInitialIndex(already, target, image, EvidenceDocument{Target: targetEvidence(target, image)}, nil)
	if err != nil {
		t.Fatalf("BuildInitialIndex with target already present: %v", err)
	}
	alreadyRecords, err := ParseCapabilityRecords(alreadyBuilt)
	if err != nil || len(alreadyRecords) != 1 {
		t.Fatalf("already-built records = %+v, %v", alreadyRecords, err)
	}
}

func TestBuildInitialIndex__refusesMissingOrContradictoryEvidence(t *testing.T) {
	image := testImage()
	target := digestFilled("b")
	old := digestFilled("a")
	source := mustEncodeIndex(t, CapabilityRecord{Digest: old, Supported: true})
	validTarget := targetEvidence(target, image)
	migrated := upgradedMigrated(old, true)

	cases := []struct {
		name     string
		source   []byte
		target   string
		evidence EvidenceDocument
		want     string
	}{
		{"bad target digest", source, "sha256:bad", EvidenceDocument{Target: validTarget, Migrated: []CapabilityEvidence{migrated}}, "target digest"},
		{"missing migrated evidence", source, target, EvidenceDocument{Target: validTarget}, "no platform evidence"},
		{"duplicate migrated evidence", source, target, EvidenceDocument{Target: validTarget, Migrated: []CapabilityEvidence{migrated, migrated}}, "more than once"},
		{"migrated supported mismatch", source, target, EvidenceDocument{Target: validTarget, Migrated: []CapabilityEvidence{upgradedMigrated(old, false)}}, "claims supported"},
		{"migrated missing acceptance", source, target, EvidenceDocument{Target: validTarget, Migrated: []CapabilityEvidence{withoutPositive(upgradedMigrated(old, true))}}, "positive or negative"},
		{"migrated missing rejection", source, target, EvidenceDocument{Target: validTarget, Migrated: []CapabilityEvidence{withoutNegative(upgradedMigrated(old, true))}}, "positive or negative"},
		{"unsupported migrated with acceptance", mustEncodeIndex(t, CapabilityRecord{Digest: old, Supported: false}), target, EvidenceDocument{
			Target: validTarget,
			Migrated: []CapabilityEvidence{{Digest: old, Supported: false, Platforms: []PlatformEvidence{{
				GOOS: "linux", GOARCH: "amd64", ManifestDigest: digestFilled("9"), Positive: true, Negative: true,
			}}}},
		}, "contradicts"},
		{"target unsupported in old index", mustEncodeIndex(t, CapabilityRecord{Digest: target, Supported: false}), target, EvidenceDocument{Target: validTarget}, "marks target"},
		{"opposite values in old index", []byte(`[
  {"digest":"` + old + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + old + `","shared-class-delete-approvals/v1":false}
]`), target, EvidenceDocument{Target: validTarget, Migrated: []CapabilityEvidence{upgradedMigrated(old, true)}}, "opposite values"},
		{"malformed old index", []byte(`{"digest":"` + old + `"}`), target, EvidenceDocument{Target: validTarget}, "not a JSON array"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := BuildInitialIndex(testCase.source, testCase.target, image, testCase.evidence, migratedImagesFor(old))
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("BuildInitialIndex error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestBuildInitialIndex__validatesMigratedEvidenceAgainstTheOldImagePlatforms(t *testing.T) {
	target := digestFilled("b")
	old := digestFilled("a")
	source := []byte(`[
  {"digest":"` + old + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + old + `","shared-class-delete-approvals/v1":true}
]`)
	validTarget := targetEvidence(target, testImage())
	oldImages := testImage()
	validMigrated := targetEvidence(old, oldImages)
	validMigrated.Supported = true

	built, err := BuildInitialIndex(source, target, testImage(), EvidenceDocument{
		Target:   validTarget,
		Migrated: []CapabilityEvidence{validMigrated},
	}, func(string) ([]PlatformImage, error) { return oldImages, nil })
	if err != nil {
		t.Fatalf("BuildInitialIndex: %v", err)
	}
	records, err := ParseCapabilityRecords(built)
	if err != nil || len(records) != 2 {
		t.Fatalf("migrated index = %+v, %v (duplicate equal entries must fold)", records, err)
	}

	cases := []struct {
		name     string
		evidence CapabilityEvidence
		reader   func(string) ([]PlatformImage, error)
		want     string
	}{
		{
			name:     "missing one actual platform",
			evidence: CapabilityEvidence{Digest: old, Supported: true, Platforms: validMigrated.Platforms[:1]},
			reader:   func(string) ([]PlatformImage, error) { return oldImages, nil },
			want:     "covers no linux/arm64",
		},
		{
			name: "wrong child manifest digest",
			evidence: CapabilityEvidence{Digest: old, Supported: true, Platforms: []PlatformEvidence{
				{GOOS: "linux", GOARCH: "amd64", ManifestDigest: digestFilled("9"), Positive: true, Negative: true},
				{GOOS: "linux", GOARCH: "arm64", ManifestDigest: digestFilled("8"), Positive: true, Negative: true},
			}},
			reader: func(string) ([]PlatformImage, error) { return oldImages, nil },
			want:   "names manifest",
		},
		{
			name:     "platform reader refuses the old digest",
			evidence: validMigrated,
			reader:   func(string) ([]PlatformImage, error) { return nil, fmt.Errorf("manifest unavailable") },
			want:     "manifest unavailable",
		},
		{
			name:     "no platform reader supplied",
			evidence: validMigrated,
			reader:   nil,
			want:     "no image platform reader",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := BuildInitialIndex(source, target, testImage(), EvidenceDocument{
				Target:   validTarget,
				Migrated: []CapabilityEvidence{testCase.evidence},
			}, testCase.reader)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("BuildInitialIndex error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func upgradedMigrated(digest string, supported bool) CapabilityEvidence {
	return CapabilityEvidence{
		Digest:    digest,
		Supported: supported,
		Platforms: []PlatformEvidence{{
			GOOS: "linux", GOARCH: "amd64", ManifestDigest: digestFilled("9"), Positive: supported, Negative: true,
		}},
	}
}

func withoutPositive(evidence CapabilityEvidence) CapabilityEvidence {
	evidence.Platforms[0].Positive = false
	return evidence
}

func withoutNegative(evidence CapabilityEvidence) CapabilityEvidence {
	evidence.Platforms[0].Negative = false
	return evidence
}

func TestValidateTargetEvidence__requiresEveryPlatformObservation(t *testing.T) {
	image := testImage()
	target := digestFilled("b")
	base := targetEvidence(target, image)
	if err := validateTargetEvidence(target, image, base); err != nil {
		t.Fatalf("valid evidence refused: %v", err)
	}
	mutations := []struct {
		name   string
		mutate func(evidence *CapabilityEvidence)
		want   string
	}{
		{"digest mismatch", func(e *CapabilityEvidence) { e.Digest = digestFilled("c") }, "does not name the target"},
		{"not supported", func(e *CapabilityEvidence) { e.Supported = false }, "not proven supported"},
		{"missing platform", func(e *CapabilityEvidence) { e.Platforms = e.Platforms[:1] }, "covers no"},
		{"wrong manifest digest", func(e *CapabilityEvidence) { e.Platforms[0].ManifestDigest = digestFilled("9") }, "names manifest"},
		{"missing positive", func(e *CapabilityEvidence) { e.Platforms[0].Positive = false }, "positive or negative"},
		{"missing negative", func(e *CapabilityEvidence) { e.Platforms[1].Negative = false }, "positive or negative"},
	}
	for _, testCase := range mutations {
		t.Run(testCase.name, func(t *testing.T) {
			evidence := targetEvidence(target, image)
			testCase.mutate(&evidence)
			if err := validateTargetEvidence(target, image, evidence); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("validateTargetEvidence error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
	// A platform repeated in the evidence map is caught before set comparison.
	repeated := targetEvidence(target, image)
	repeated.Platforms = append(repeated.Platforms, repeated.Platforms[0])
	if err := validateTargetEvidence(target, image, repeated); err == nil || !strings.Contains(err.Error(), "repeats platform") {
		t.Fatalf("repeated platform error = %v", err)
	}
	// A supported platform the image does not cover is refused.
	single := []PlatformImage{{Platform: linuxAMD64(), ManifestDigest: digestFilled("1")}}
	wide := targetEvidence(target, single)
	wide.Platforms = append(wide.Platforms, PlatformEvidence{GOOS: "linux", GOARCH: "arm64", ManifestDigest: digestFilled("2"), Positive: true, Negative: true})
	if err := validateTargetEvidence(target, single, wide); err == nil || !strings.Contains(err.Error(), "does not cover") {
		t.Fatalf("extra platform error = %v", err)
	}
}

func TestExtendIndex__retainsBaselineAndRefusesUnsupportedTarget(t *testing.T) {
	image := testImage()
	target := digestFilled("b")
	old := digestFilled("a")
	baseline := mustEncodeIndex(t,
		CapabilityRecord{Digest: old, Supported: true},
		CapabilityRecord{Digest: digestFilled("c"), Supported: false},
	)
	built, err := ExtendIndex(baseline, target, image, targetEvidence(target, image))
	if err != nil {
		t.Fatalf("ExtendIndex: %v", err)
	}
	records, err := ParseCapabilityRecords(built)
	if err != nil || len(records) != 3 {
		t.Fatalf("extended records = %+v, %v", records, err)
	}
	if records[0].Digest != old || records[1].Digest != digestFilled("c") || records[2].Digest != target || !records[2].Supported {
		t.Fatalf("extended records = %+v", records)
	}

	already := mustEncodeIndex(t, CapabilityRecord{Digest: target, Supported: true})
	again, err := ExtendIndex(already, target, image, targetEvidence(target, image))
	if err != nil {
		t.Fatalf("ExtendIndex on existing target: %v", err)
	}
	if records, _ := ParseCapabilityRecords(again); len(records) != 1 {
		t.Fatalf("existing target duplicated: %+v", records)
	}

	unsupported := mustEncodeIndex(t, CapabilityRecord{Digest: target, Supported: false})
	if _, err := ExtendIndex(unsupported, target, image, targetEvidence(target, image)); err == nil || !strings.Contains(err.Error(), "marks target") {
		t.Fatalf("unsupported baseline error = %v", err)
	}
	if _, err := ExtendIndex(baseline, target, image, CapabilityEvidence{}); err == nil || !strings.Contains(err.Error(), "does not name the target") {
		t.Fatalf("missing evidence error = %v", err)
	}
	conflict := []byte(`[
  {"digest":"` + old + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + old + `","shared-class-delete-approvals/v1":false}
]`)
	if _, err := ExtendIndex(conflict, target, image, targetEvidence(target, image)); err == nil || !strings.Contains(err.Error(), "opposite values") {
		t.Fatalf("conflicting baseline error = %v", err)
	}
	if _, err := ExtendIndex(baseline, target, image, targetEvidence(target, image)); err != nil {
		t.Fatalf("valid extend refused after negatives: %v", err)
	}
}

func TestVerifyExportedIndex__requiresExactlyOneTrueTargetRecord(t *testing.T) {
	target := digestFilled("a")
	controlPlane := "ghcr.io/tsic404/kos-control-plane@" + target
	index := mustEncodeIndex(t,
		CapabilityRecord{Digest: target, Supported: true},
		CapabilityRecord{Digest: digestFilled("c"), Supported: true},
	)
	pair, err := ParsePair(marshalDocument(t, map[string]any{
		"schemaVersion": 1, "releaseId": "v0.1.0", "controlPlaneImage": controlPlane,
		"indexSha256": sha256Hex(index),
		"cli":         []any{map[string]any{"goos": "linux", "goarch": "amd64", "asset": "kosadm", "sha256": sha256Hex([]byte("bin"))}},
	}))
	if err != nil {
		t.Fatalf("parse pair: %v", err)
	}
	if err := VerifyExportedIndex(pair, index); err != nil {
		t.Fatalf("valid exported index refused: %v", err)
	}

	missingTarget := mustEncodeIndex(t, CapabilityRecord{Digest: digestFilled("c"), Supported: true})
	pairFor := func(raw []byte) Pair {
		copy_ := pair
		copy_.IndexSHA256 = sha256Hex(raw)
		return copy_
	}
	if err := VerifyExportedIndex(pairFor(missingTarget), missingTarget); err == nil || !strings.Contains(err.Error(), "0 times") {
		t.Fatalf("missing target error = %v", err)
	}
	falseTarget := mustEncodeIndex(t, CapabilityRecord{Digest: target, Supported: false})
	if err := VerifyExportedIndex(pairFor(falseTarget), falseTarget); err == nil || !strings.Contains(err.Error(), "false") {
		t.Fatalf("false target error = %v", err)
	}
	duplicateTarget := []byte(`[
  {"digest":"` + target + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + target + `","shared-class-delete-approvals/v1":true}
]`)
	if err := VerifyExportedIndex(pairFor(duplicateTarget), duplicateTarget); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("duplicate target error = %v", err)
	}
	duplicateOther := []byte(`[
  {"digest":"` + target + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + digestFilled("c") + `","shared-class-delete-approvals/v1":true},
  {"digest":"` + digestFilled("c") + `","shared-class-delete-approvals/v1":true}
]`)
	if err := VerifyExportedIndex(pairFor(duplicateOther), duplicateOther); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("duplicate other error = %v", err)
	}
	if err := VerifyExportedIndex(pair, []byte("[]")); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("index sha mismatch error = %v", err)
	}
	pairBadIndex := pairFor([]byte("[{"))
	if err := VerifyExportedIndex(pairBadIndex, []byte("[{")); err == nil {
		t.Fatal("malformed exported index accepted")
	}
}

func TestExtractEmbeddedCapabilityIndex__findsTheExactIndexBytesWithoutExecuting(t *testing.T) {
	target := digestFilled("a")
	index := mustEncodeIndex(t,
		CapabilityRecord{Digest: digestFilled("1"), Supported: true},
		CapabilityRecord{Digest: target, Supported: true},
	)
	binary := append([]byte("\x7fELF arbitrary binary prefix [not-json]\x00"), index...)
	binary = append(binary, []byte("trailing code {not json}")...)
	extracted, err := ExtractEmbeddedCapabilityIndex(binary, sha256Hex(index))
	if err != nil {
		t.Fatalf("ExtractEmbeddedCapabilityIndex: %v", err)
	}
	if string(extracted) != string(index) {
		t.Fatalf("extracted index = %q, want %q", extracted, index)
	}
	// The same exact index appearing twice is one content match, not ambiguous.
	repeated := append(append([]byte(nil), binary...), index...)
	if again, err := ExtractEmbeddedCapabilityIndex(repeated, sha256Hex(index)); err != nil || string(again) != string(index) {
		t.Fatalf("repeated index extraction = %q, %v", again, err)
	}
	if _, err := ExtractEmbeddedCapabilityIndex(binary, sha256Hex([]byte("other"))); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("missing index error = %v", err)
	}
	if _, err := ExtractEmbeddedCapabilityIndex(binary, "not-a-sha"); err == nil || !strings.Contains(err.Error(), "64 lowercase") {
		t.Fatalf("invalid hash error = %v", err)
	}
	// Bytes that hash to the requested value but are not a valid capability
	// index must still be refused.
	invalidIndex := []byte(`[{"digest":"short","shared-class-delete-approvals/v1":true}]`)
	if _, err := ExtractEmbeddedCapabilityIndex(invalidIndex, sha256Hex(invalidIndex)); err == nil {
		t.Fatal("invalid capability index bytes accepted")
	}
	empty := []byte("[]\n")
	if extracted, err := ExtractEmbeddedCapabilityIndex(append([]byte("xx"), empty...), sha256Hex(empty)); err != nil || string(extracted) != string(empty) {
		t.Fatalf("empty index extraction = %q, %v", extracted, err)
	}
}

func evidenceDocumentMap() map[string]any {
	return map[string]any{
		"target": map[string]any{
			"digest":    digestFilled("a"),
			"supported": true,
			"platforms": []any{map[string]any{
				"goos": "linux", "goarch": "amd64", "manifestDigest": digestFilled("1"),
				"positive": true, "negative": true,
			}},
		},
	}
}

func TestParseEvidenceDocument__acceptsAndRefusesEvidenceFiles(t *testing.T) {
	document := evidenceDocumentMap()
	document["migrated"] = []any{upgradedMigrated(digestFilled("b"), true)}
	parsed, err := ParseEvidenceDocument(marshalDocument(t, document))
	if err != nil {
		t.Fatalf("ParseEvidenceDocument: %v", err)
	}
	if parsed.Target.Digest != digestFilled("a") || len(parsed.Target.Platforms) != 1 || len(parsed.Migrated) != 1 {
		t.Fatalf("parsed evidence = %+v", parsed)
	}

	mutations := []struct {
		name   string
		mutate func(document map[string]any)
		want   string
	}{
		{"missing target", func(d map[string]any) { delete(d, "target") }, "missing member"},
		{"extra member", func(d map[string]any) { d["extra"] = true }, "unexpected member"},
		{"target not object", func(d map[string]any) { d["target"] = "x" }, "object"},
		{"migrated not array", func(d map[string]any) { d["migrated"] = "x" }, "not an array"},
		{"target missing platforms", func(d map[string]any) { delete(d["target"].(map[string]any), "platforms") }, "missing member"},
		{"target empty platforms", func(d map[string]any) { d["target"].(map[string]any)["platforms"] = []any{} }, "non-empty"},
		{"target bad digest", func(d map[string]any) { d["target"].(map[string]any)["digest"] = "sha256:bad" }, "digest"},
		{"target supported not bool", func(d map[string]any) { d["target"].(map[string]any)["supported"] = "true" }, "boolean"},
		{"platform unsupported", func(d map[string]any) {
			d["target"].(map[string]any)["platforms"].([]any)[0].(map[string]any)["goos"] = "windows"
		}, "not supported"},
		{"platform missing manifest digest", func(d map[string]any) {
			delete(d["target"].(map[string]any)["platforms"].([]any)[0].(map[string]any), "manifestDigest")
		}, "missing member"},
		{"platform bad manifest digest", func(d map[string]any) {
			d["target"].(map[string]any)["platforms"].([]any)[0].(map[string]any)["manifestDigest"] = "x"
		}, "manifestDigest"},
		{"platform positive not bool", func(d map[string]any) {
			d["target"].(map[string]any)["platforms"].([]any)[0].(map[string]any)["positive"] = 1
		}, "boolean"},
		{"platform negative not bool", func(d map[string]any) {
			d["target"].(map[string]any)["platforms"].([]any)[0].(map[string]any)["negative"] = 1
		}, "boolean"},
	}
	for _, testCase := range mutations {
		t.Run(testCase.name, func(t *testing.T) {
			document := evidenceDocumentMap()
			testCase.mutate(document)
			if _, err := ParseEvidenceDocument(marshalDocument(t, document)); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("ParseEvidenceDocument error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
	duplicate := evidenceDocumentMap()
	duplicate["target"].(map[string]any)["platforms"] = []any{
		map[string]any{"goos": "linux", "goarch": "amd64", "manifestDigest": digestFilled("1"), "positive": true, "negative": true},
		map[string]any{"goos": "linux", "goarch": "amd64", "manifestDigest": digestFilled("2"), "positive": true, "negative": true},
	}
	if _, err := ParseEvidenceDocument(marshalDocument(t, duplicate)); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("duplicate platform error = %v", err)
	}
	if _, err := ParseEvidenceDocument([]byte("{")); err == nil {
		t.Fatal("malformed evidence accepted")
	}
}
