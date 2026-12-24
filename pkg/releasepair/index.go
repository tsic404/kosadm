package releasepair

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/tsic404/kosadm/pkg/install"
)

// CapabilityRecord is one entry of the embedded capability index.
type CapabilityRecord struct {
	Digest    string
	Supported bool
}

// ParseCapabilityRecords decodes an index document strictly: one UTF-8 JSON
// array whose entries carry exactly the digest and the capability boolean.
// Duplicate digests are returned as-is so callers can apply the ADM-C-74 rules
// (equal values fold, opposite values stop the publication).
func ParseCapabilityRecords(raw []byte) ([]CapabilityRecord, error) {
	document, err := decodeDocument(raw)
	if err != nil {
		return nil, fmt.Errorf("capability index: %w", err)
	}
	array, ok := document.([]any)
	if !ok {
		return nil, fmt.Errorf("capability index is not a JSON array")
	}
	records := make([]CapabilityRecord, 0, len(array))
	for _, rawRecord := range array {
		object, err := requireObject(rawRecord)
		if err != nil {
			return nil, fmt.Errorf("capability index record: %w", err)
		}
		if err := requireExactMembers(object, "digest", install.CapabilitySharedClassDelete); err != nil {
			return nil, fmt.Errorf("capability index record: %w", err)
		}
		digest, err := requireString(object, "digest")
		if err != nil {
			return nil, fmt.Errorf("capability index record: %w", err)
		}
		if !isDigestText(digest) {
			return nil, fmt.Errorf("capability index record digest %q is not sha256:<64 lowercase hex>", digest)
		}
		supported, ok := object[install.CapabilitySharedClassDelete].(bool)
		if !ok {
			return nil, fmt.Errorf("capability index record %q carries no boolean %s", digest, install.CapabilitySharedClassDelete)
		}
		records = append(records, CapabilityRecord{Digest: digest, Supported: supported})
	}
	return records, nil
}

// foldCapabilityRecords collapses repeated equal records and refuses opposite
// values for one digest.
func foldCapabilityRecords(records []CapabilityRecord) ([]CapabilityRecord, error) {
	folded := make([]CapabilityRecord, 0, len(records))
	position := map[string]int{}
	for _, record := range records {
		if existing, seen := position[record.Digest]; seen {
			if folded[existing].Supported != record.Supported {
				return nil, fmt.Errorf("capability index carries opposite values for digest %s", record.Digest)
			}
			continue
		}
		position[record.Digest] = len(folded)
		folded = append(folded, record)
	}
	return folded, nil
}

type indexRecordDocument struct {
	Digest    string `json:"digest"`
	Supported bool   `json:"shared-class-delete-approvals/v1"`
}

// encodeCapabilityIndex writes the canonical published index bytes. Run and
// export read these exact bytes, so the build input must be deterministic.
func encodeCapabilityIndex(records []CapabilityRecord) ([]byte, error) {
	documents := make([]indexRecordDocument, 0, len(records))
	seen := map[string]bool{}
	for _, record := range records {
		if !isDigestText(record.Digest) {
			return nil, fmt.Errorf("capability index digest %q is not sha256:<64 lowercase hex>", record.Digest)
		}
		if seen[record.Digest] {
			return nil, fmt.Errorf("capability index carries digest %s more than once", record.Digest)
		}
		seen[record.Digest] = true
		documents = append(documents, indexRecordDocument{Digest: record.Digest, Supported: record.Supported})
	}
	document, err := json.MarshalIndent(documents, "", "  ")
	if err != nil {
		return nil, err
	}
	document = append(document, '\n')
	if _, err := ParseCapabilityRecords(document); err != nil {
		return nil, err
	}
	return document, nil
}

// PlatformEvidence records what the maintainer observed for one platform of
// one digest: a valid non-empty approval was accepted (positive) and an
// invalid list was rejected (negative), both against that platform's manifest
// digest.
type PlatformEvidence struct {
	GOOS           string `json:"goos"`
	GOARCH         string `json:"goarch"`
	ManifestDigest string `json:"manifestDigest"`
	Positive       bool   `json:"positive"`
	Negative       bool   `json:"negative"`
}

// CapabilityEvidence is the per-digest evidence block: whether the digest is
// claimed supported and the observations behind that claim.
type CapabilityEvidence struct {
	Digest    string             `json:"digest"`
	Supported bool               `json:"supported"`
	Platforms []PlatformEvidence `json:"platforms"`
}

// EvidenceDocument is the build-input evidence file: evidence for the target
// digest and, when an empty ledger migrates the old embedded index, evidence
// for each migrated digest.
type EvidenceDocument struct {
	Target   CapabilityEvidence   `json:"target"`
	Migrated []CapabilityEvidence `json:"migrated,omitempty"`
}

// ParseEvidenceDocument decodes the evidence file strictly.
func ParseEvidenceDocument(raw []byte) (EvidenceDocument, error) {
	document, err := decodeDocument(raw)
	if err != nil {
		return EvidenceDocument{}, fmt.Errorf("evidence: %w", err)
	}
	object, err := requireObject(document)
	if err != nil {
		return EvidenceDocument{}, fmt.Errorf("evidence: %w", err)
	}
	if err := requireFields(object, []string{"target"}, []string{"migrated"}); err != nil {
		return EvidenceDocument{}, fmt.Errorf("evidence: %w", err)
	}
	target, err := parseCapabilityEvidence(object["target"])
	if err != nil {
		return EvidenceDocument{}, fmt.Errorf("evidence target: %w", err)
	}
	migrated := []CapabilityEvidence{}
	if rawMigrated, found := object["migrated"]; found {
		items, ok := rawMigrated.([]any)
		if !ok {
			return EvidenceDocument{}, fmt.Errorf("evidence migrated is not an array")
		}
		for _, item := range items {
			evidence, err := parseCapabilityEvidence(item)
			if err != nil {
				return EvidenceDocument{}, fmt.Errorf("evidence migrated: %w", err)
			}
			migrated = append(migrated, evidence)
		}
	}
	return EvidenceDocument{Target: target, Migrated: migrated}, nil
}

func parseCapabilityEvidence(value any) (CapabilityEvidence, error) {
	object, err := requireObject(value)
	if err != nil {
		return CapabilityEvidence{}, err
	}
	if err := requireExactMembers(object, "digest", "supported", "platforms"); err != nil {
		return CapabilityEvidence{}, err
	}
	digest, err := requireString(object, "digest")
	if err != nil {
		return CapabilityEvidence{}, err
	}
	if !isDigestText(digest) {
		return CapabilityEvidence{}, fmt.Errorf("digest %q is not sha256:<64 lowercase hex>", digest)
	}
	supported, ok := object["supported"].(bool)
	if !ok {
		return CapabilityEvidence{}, fmt.Errorf("supported is not a boolean")
	}
	rawPlatforms, ok := object["platforms"].([]any)
	if !ok || len(rawPlatforms) == 0 {
		return CapabilityEvidence{}, fmt.Errorf("platforms is not a non-empty array")
	}
	platforms := make([]PlatformEvidence, 0, len(rawPlatforms))
	seen := map[Platform]bool{}
	for _, rawPlatform := range rawPlatforms {
		platformObject, err := requireObject(rawPlatform)
		if err != nil {
			return CapabilityEvidence{}, err
		}
		if err := requireExactMembers(platformObject, "goos", "goarch", "manifestDigest", "positive", "negative"); err != nil {
			return CapabilityEvidence{}, err
		}
		goos, err := requireString(platformObject, "goos")
		if err != nil {
			return CapabilityEvidence{}, err
		}
		goarch, err := requireString(platformObject, "goarch")
		if err != nil {
			return CapabilityEvidence{}, err
		}
		platform, ok := CanonicalPlatform(goos, goarch, "")
		if !ok {
			return CapabilityEvidence{}, fmt.Errorf("platform %s/%s is not supported by release pair v1", goos, goarch)
		}
		if seen[platform] {
			return CapabilityEvidence{}, fmt.Errorf("platform %s/%s appears more than once", goos, goarch)
		}
		seen[platform] = true
		manifestDigest, err := requireString(platformObject, "manifestDigest")
		if err != nil {
			return CapabilityEvidence{}, err
		}
		if !isDigestText(manifestDigest) {
			return CapabilityEvidence{}, fmt.Errorf("platform manifestDigest %q is not sha256:<64 lowercase hex>", manifestDigest)
		}
		positive, ok := platformObject["positive"].(bool)
		if !ok {
			return CapabilityEvidence{}, fmt.Errorf("platform positive is not a boolean")
		}
		negative, ok := platformObject["negative"].(bool)
		if !ok {
			return CapabilityEvidence{}, fmt.Errorf("platform negative is not a boolean")
		}
		platforms = append(platforms, PlatformEvidence{
			GOOS: goos, GOARCH: goarch, ManifestDigest: manifestDigest, Positive: positive, Negative: negative,
		})
	}
	return CapabilityEvidence{Digest: digest, Supported: supported, Platforms: platforms}, nil
}

// validateEvidencePlatforms checks evidence covers exactly the verified
// platforms of one fixed image, names each platform's verified manifest digest
// and carries the observations its claim requires (ADM-C-74).
func validateEvidencePlatforms(evidenceDigest string, image []PlatformImage, platforms []PlatformEvidence, supported bool) error {
	if len(image) == 0 {
		return fmt.Errorf("no verified platforms are known for %s", evidenceDigest)
	}
	expected := map[Platform]string{}
	for _, platformImage := range image {
		expected[platformImage.Platform] = platformImage.ManifestDigest
	}
	seen := map[Platform]bool{}
	for _, platform := range platforms {
		key := Platform{GOOS: platform.GOOS, GOARCH: platform.GOARCH}
		manifestDigest, covered := expected[key]
		if !covered {
			return fmt.Errorf("evidence names platform %s/%s the image %s does not cover", platform.GOOS, platform.GOARCH, evidenceDigest)
		}
		if seen[key] {
			return fmt.Errorf("evidence repeats platform %s/%s", platform.GOOS, platform.GOARCH)
		}
		seen[key] = true
		if platform.ManifestDigest != manifestDigest {
			return fmt.Errorf("evidence for %s/%s names manifest %s, want %s", platform.GOOS, platform.GOARCH, platform.ManifestDigest, manifestDigest)
		}
		if supported {
			if !platform.Positive || !platform.Negative {
				return fmt.Errorf("evidence for %s/%s lacks the positive or negative capability observation", platform.GOOS, platform.GOARCH)
			}
		} else {
			if platform.Positive {
				return fmt.Errorf("migrated evidence for %s on %s/%s contradicts the unsupported claim", evidenceDigest, platform.GOOS, platform.GOARCH)
			}
			if !platform.Negative {
				return fmt.Errorf("migrated evidence for %s on %s/%s lacks the rejection observation", evidenceDigest, platform.GOOS, platform.GOARCH)
			}
		}
	}
	for key := range expected {
		if !seen[key] {
			return fmt.Errorf("evidence covers no %s/%s observation for %s", key.GOOS, key.GOARCH, evidenceDigest)
		}
	}
	return nil
}

// validateTargetEvidence checks the target digest has positive and negative
// observations on every platform the fixed image actually covers, and that
// each observation names that platform's verified manifest digest (ADM-C-74).
func validateTargetEvidence(targetDigest string, image []PlatformImage, evidence CapabilityEvidence) error {
	if evidence.Digest != targetDigest {
		return fmt.Errorf("evidence digest %s does not name the target %s", evidence.Digest, targetDigest)
	}
	if !evidence.Supported {
		return fmt.Errorf("target digest %s is not proven supported", targetDigest)
	}
	return validateEvidencePlatforms(targetDigest, image, evidence.Platforms, true)
}

// validateMigratedEvidence checks a record migrated from the old embedded
// index against the platforms its old image actually covers: a supported
// digest needs both observations, an unsupported digest needs the rejection
// observation and no acceptance on every actual platform (ADM-C-74).
func validateMigratedEvidence(record CapabilityRecord, evidence CapabilityEvidence, image []PlatformImage) error {
	if evidence.Digest != record.Digest {
		return fmt.Errorf("migrated evidence digest %s does not match %s", evidence.Digest, record.Digest)
	}
	if evidence.Supported != record.Supported {
		return fmt.Errorf("migrated evidence for %s claims supported=%v but the old index says %v", record.Digest, evidence.Supported, record.Supported)
	}
	return validateEvidencePlatforms(record.Digest, image, evidence.Platforms, record.Supported)
}

// BuildInitialIndex produces the build-input index when the ledger is still
// empty: the old embedded index entries are kept only with per-digest
// observations verified against each old image's real platform set, and the
// target is appended as true with full platform evidence (ADM-C-74).
func BuildInitialIndex(sourceIndex []byte, targetDigest string, image []PlatformImage, evidence EvidenceDocument, migratedImages func(string) ([]PlatformImage, error)) ([]byte, error) {
	if !isDigestText(targetDigest) {
		return nil, fmt.Errorf("target digest %q is not sha256:<64 lowercase hex>", targetDigest)
	}
	if err := validateTargetEvidence(targetDigest, image, evidence.Target); err != nil {
		return nil, err
	}
	records, err := ParseCapabilityRecords(sourceIndex)
	if err != nil {
		return nil, err
	}
	folded, err := foldCapabilityRecords(records)
	if err != nil {
		return nil, err
	}
	migrated := map[string]CapabilityEvidence{}
	for _, item := range evidence.Migrated {
		if _, duplicate := migrated[item.Digest]; duplicate {
			return nil, fmt.Errorf("migrated evidence names digest %s more than once", item.Digest)
		}
		migrated[item.Digest] = item
	}
	result := make([]CapabilityRecord, 0, len(folded)+1)
	targetRecorded := false
	for _, record := range folded {
		if record.Digest == targetDigest {
			if !record.Supported {
				return nil, fmt.Errorf("the old index marks target %s unsupported", targetDigest)
			}
			targetRecorded = true
			result = append(result, record)
			continue
		}
		block, found := migrated[record.Digest]
		if !found {
			return nil, fmt.Errorf("no platform evidence was supplied for migrated digest %s", record.Digest)
		}
		if migratedImages == nil {
			return nil, fmt.Errorf("no image platform reader was supplied for migrated digest %s", record.Digest)
		}
		oldImages, err := migratedImages(record.Digest)
		if err != nil {
			return nil, fmt.Errorf("read platforms for migrated digest %s: %w", record.Digest, err)
		}
		if err := validateMigratedEvidence(record, block, oldImages); err != nil {
			return nil, err
		}
		result = append(result, record)
	}
	if !targetRecorded {
		result = append(result, CapabilityRecord{Digest: targetDigest, Supported: true})
	}
	return encodeCapabilityIndex(result)
}

// ExtendIndex produces the build-input index from the last registered pair's
// verified embedded index: every existing entry is retained, the target may
// not already be unsupported, and the target is registered true with evidence.
func ExtendIndex(baseline []byte, targetDigest string, image []PlatformImage, evidence CapabilityEvidence) ([]byte, error) {
	if !isDigestText(targetDigest) {
		return nil, fmt.Errorf("target digest %q is not sha256:<64 lowercase hex>", targetDigest)
	}
	if err := validateTargetEvidence(targetDigest, image, evidence); err != nil {
		return nil, err
	}
	records, err := ParseCapabilityRecords(baseline)
	if err != nil {
		return nil, err
	}
	folded, err := foldCapabilityRecords(records)
	if err != nil {
		return nil, err
	}
	result := make([]CapabilityRecord, 0, len(folded)+1)
	targetRecorded := false
	for _, record := range folded {
		if record.Digest == targetDigest {
			if !record.Supported {
				return nil, fmt.Errorf("the baseline index marks target %s unsupported", targetDigest)
			}
			targetRecorded = true
		}
		result = append(result, record)
	}
	if !targetRecorded {
		result = append(result, CapabilityRecord{Digest: targetDigest, Supported: true})
	}
	return encodeCapabilityIndex(result)
}

// VerifyExportedIndex checks the raw bytes exported by the downloaded CLI:
// they must match the pair's indexSha256, parse completely, publish no
// duplicate digest and carry the target digest exactly once as true (ADM-C-74).
func VerifyExportedIndex(pair Pair, rawIndex []byte) error {
	if sha256Hex(rawIndex) != pair.IndexSHA256 {
		return fmt.Errorf("exported index sha256 is %s, want %s", sha256Hex(rawIndex), pair.IndexSHA256)
	}
	records, err := ParseCapabilityRecords(rawIndex)
	if err != nil {
		return err
	}
	targetDigest, err := ControlPlaneDigest(pair.ControlPlaneImage)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	targetCount := 0
	targetSupported := false
	for _, record := range records {
		if seen[record.Digest] {
			return fmt.Errorf("exported index carries digest %s more than once", record.Digest)
		}
		seen[record.Digest] = true
		if record.Digest == targetDigest {
			targetCount++
			targetSupported = record.Supported
		}
	}
	if targetCount != 1 {
		return fmt.Errorf("exported index carries the target digest %s %d times, want exactly once", targetDigest, targetCount)
	}
	if !targetSupported {
		return fmt.Errorf("exported index marks the target digest %s false", targetDigest)
	}
	return nil
}

// ExtractEmbeddedCapabilityIndex finds the exact embedded capability index
// bytes in one built CLI and checks they hash to indexSHA256. Every platform's
// CLI can therefore be verified without executing it, so a host that is not
// covered by the pair (for example an ARM-only pair built on amd64) still
// proves each delivered binary carries the build input (ADM-C-74).
func ExtractEmbeddedCapabilityIndex(binary []byte, indexSHA256 string) ([]byte, error) {
	if !isLowerHex64(indexSHA256) {
		return nil, fmt.Errorf("index sha256 %q is not 64 lowercase hex characters", indexSHA256)
	}
	var matches [][]byte
	for start := 0; start < len(binary); start++ {
		if binary[start] != '[' || !looksLikeCapabilityIndexStart(binary, start) {
			continue
		}
		end, closed := matchJSONArray(binary, start)
		if !closed {
			continue
		}
		for extra := 0; extra <= 2; extra++ {
			stop := end + 1 + extra
			if stop > len(binary) {
				break
			}
			if !jsonWhitespaceOnly(binary[end+1 : stop]) {
				continue
			}
			segment := binary[start:stop]
			if sha256Hex(segment) != indexSHA256 {
				continue
			}
			if _, err := ParseCapabilityRecords(segment); err != nil {
				continue
			}
			duplicate := false
			for _, existing := range matches {
				if bytes.Equal(existing, segment) {
					duplicate = true
					break
				}
			}
			if !duplicate {
				matches = append(matches, append([]byte(nil), segment...))
			}
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("embedded capability index with sha256 %s was not found in the CLI bytes", indexSHA256)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("embedded capability index with sha256 %s matched %d different regions of the CLI bytes", indexSHA256, len(matches))
	}
	return matches[0], nil
}

func looksLikeCapabilityIndexStart(binary []byte, start int) bool {
	cursor := start + 1
	for cursor < len(binary) && isJSONSpace(binary[cursor]) {
		cursor++
	}
	if cursor >= len(binary) {
		return false
	}
	if binary[cursor] == ']' {
		return true
	}
	if binary[cursor] != '{' {
		return false
	}
	cursor++
	for cursor < len(binary) && isJSONSpace(binary[cursor]) {
		cursor++
	}
	return bytes.HasPrefix(binary[cursor:], []byte(`"digest"`))
}

func matchJSONArray(binary []byte, start int) (int, bool) {
	depth := 0
	inString := false
	escaped := false
	for index := start; index < len(binary); index++ {
		character := binary[index]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch character {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch character {
		case '"':
			inString = true
		case '[':
			depth++
			if depth > 8 {
				return 0, false
			}
		case ']':
			depth--
			if depth == 0 {
				return index, true
			}
		case '\n', '\r', '\t', ' ', '{', '}', ':', ',', '-', '.', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		default:
			if character < 0x20 {
				return 0, false
			}
		}
	}
	return 0, false
}

func isJSONSpace(character byte) bool {
	return character == ' ' || character == '\t' || character == '\n' || character == '\r'
}

func jsonWhitespaceOnly(segment []byte) bool {
	for _, character := range segment {
		if !isJSONSpace(character) {
			return false
		}
	}
	return true
}
