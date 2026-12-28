package releasepair

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tsic404/kosadm/pkg/install"
)

// CLIEntry names one platform's CLI asset in release-pair.json.
type CLIEntry struct {
	GOOS   string `json:"goos"`
	GOARCH string `json:"goarch"`
	Asset  string `json:"asset"`
	SHA256 string `json:"sha256"`
}

// Pair is release-pair.json: the pair's identity, target control-plane image,
// embedded index digest and the exact set of platform CLI assets (ADM-C-74).
type Pair struct {
	SchemaVersion     int
	ReleaseID         string
	ControlPlaneImage string
	IndexSHA256       string
	CLI               []CLIEntry
}

// ParsePair decodes release-pair.json strictly: exact members, no duplicate
// keys, supported platform set, unique assets and digests.
func ParsePair(data []byte) (Pair, error) {
	document, err := decodeDocument(data)
	if err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	object, err := requireObject(document)
	if err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	if err := requireExactMembers(object, "schemaVersion", "releaseId", "controlPlaneImage", "indexSha256", "cli"); err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	if err := requireIntegerOne(object, "schemaVersion"); err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	releaseID, err := requireString(object, "releaseId")
	if err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	if !isReleaseIDText(releaseID) {
		return Pair{}, fmt.Errorf("release-pair.json: releaseId %q is not a non-empty ASCII identifier of letters, digits, '.', '_' or '-'", releaseID)
	}
	controlPlaneImage, err := requireString(object, "controlPlaneImage")
	if err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	if _, err := ControlPlaneDigest(controlPlaneImage); err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	indexSHA256, err := requireString(object, "indexSha256")
	if err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	if !isLowerHex64(indexSHA256) {
		return Pair{}, fmt.Errorf("release-pair.json: indexSha256 is not 64 lowercase hexadecimal characters")
	}
	entries, err := parseCLIEntries(object["cli"])
	if err != nil {
		return Pair{}, fmt.Errorf("release-pair.json: %w", err)
	}
	return Pair{
		SchemaVersion:     1,
		ReleaseID:         releaseID,
		ControlPlaneImage: controlPlaneImage,
		IndexSHA256:       indexSHA256,
		CLI:               entries,
	}, nil
}

func parseCLIEntries(value any) ([]CLIEntry, error) {
	rawEntries, ok := value.([]any)
	if !ok || len(rawEntries) == 0 {
		return nil, fmt.Errorf("cli is not a non-empty array")
	}
	entries := make([]CLIEntry, 0, len(rawEntries))
	seenPlatforms := map[Platform]bool{}
	seenAssets := map[string]bool{}
	for _, rawEntry := range rawEntries {
		object, err := requireObject(rawEntry)
		if err != nil {
			return nil, fmt.Errorf("cli entry: %w", err)
		}
		if err := requireExactMembers(object, "goos", "goarch", "asset", "sha256"); err != nil {
			return nil, fmt.Errorf("cli entry: %w", err)
		}
		goos, err := requireString(object, "goos")
		if err != nil {
			return nil, fmt.Errorf("cli entry: %w", err)
		}
		goarch, err := requireString(object, "goarch")
		if err != nil {
			return nil, fmt.Errorf("cli entry: %w", err)
		}
		platform, supported := CanonicalPlatform(goos, goarch, "")
		if !supported {
			return nil, fmt.Errorf("cli entry platform %s/%s is not supported by release pair v1", goos, goarch)
		}
		if seenPlatforms[platform] {
			return nil, fmt.Errorf("cli entry duplicates platform %s/%s", goos, goarch)
		}
		seenPlatforms[platform] = true
		asset, err := requireString(object, "asset")
		if err != nil {
			return nil, fmt.Errorf("cli entry: %w", err)
		}
		if !isAssetText(asset) {
			return nil, fmt.Errorf("cli entry asset %q is not an allowed unique file name", asset)
		}
		if seenAssets[asset] {
			return nil, fmt.Errorf("cli entry duplicates asset %q", asset)
		}
		seenAssets[asset] = true
		sha256, err := requireString(object, "sha256")
		if err != nil {
			return nil, fmt.Errorf("cli entry: %w", err)
		}
		if !isLowerHex64(sha256) {
			return nil, fmt.Errorf("cli entry %q sha256 is not 64 lowercase hexadecimal characters", asset)
		}
		entries = append(entries, CLIEntry{GOOS: goos, GOARCH: goarch, Asset: asset, SHA256: sha256})
	}
	return entries, nil
}

// MarshalPair encodes release-pair.json deterministically from a validated
// pair.
func MarshalPair(pair Pair) ([]byte, error) {
	document, err := json.Marshal(pairDocument{
		SchemaVersion:     1,
		ReleaseID:         pair.ReleaseID,
		ControlPlaneImage: pair.ControlPlaneImage,
		IndexSHA256:       pair.IndexSHA256,
		CLI:               pair.CLI,
	})
	if err != nil {
		return nil, err
	}
	if _, err := ParsePair(document); err != nil {
		return nil, err
	}
	return document, nil
}

type pairDocument struct {
	SchemaVersion     int        `json:"schemaVersion"`
	ReleaseID         string     `json:"releaseId"`
	ControlPlaneImage string     `json:"controlPlaneImage"`
	IndexSHA256       string     `json:"indexSha256"`
	CLI               []CLIEntry `json:"cli"`
}

// ControlPlaneDigest requires the official control-plane repository with a
// tagless sha256 digest pin and returns its digest. A digest in another
// repository, even one named kos-control-plane, is refused (ADM-C-74).
func ControlPlaneDigest(reference string) (string, error) {
	if strings.Count(reference, "@") != 1 {
		return "", fmt.Errorf("controlPlaneImage %q is not a single repository@sha256:<digest> reference", reference)
	}
	at := strings.IndexByte(reference, '@')
	name, digest := reference[:at], reference[at+1:]
	lastSlash := strings.LastIndexByte(name, '/')
	if strings.Contains(name[lastSlash+1:], ":") {
		return "", fmt.Errorf("controlPlaneImage %q must not carry a tag", reference)
	}
	if name != ControlPlaneRepository {
		return "", fmt.Errorf("controlPlaneImage %q is not the official control-plane repository %s", reference, ControlPlaneRepository)
	}
	if !isDigestText(digest) {
		return "", fmt.Errorf("controlPlaneImage %q does not pin a sha256:<64 lowercase hex> digest", reference)
	}
	if kind, classified := install.ClassifyImageReference(reference); kind != install.ImageReferencePinned {
		return "", fmt.Errorf("controlPlaneImage %q is not a valid Distribution reference", reference)
	} else if classified != digest {
		return "", fmt.Errorf("controlPlaneImage %q digest did not round-trip", reference)
	}
	return digest, nil
}

// Platform identifies one Go platform of a pair.
func (p Pair) Platform(goos, goarch string) (CLIEntry, bool) {
	for _, entry := range p.CLI {
		if entry.GOOS == goos && entry.GOARCH == goarch {
			return entry, true
		}
	}
	return CLIEntry{}, false
}

// Platforms returns the pair's CLI platforms in canonical order.
func (p Pair) Platforms() []Platform {
	platforms := make([]Platform, 0, len(p.CLI))
	for _, entry := range p.CLI {
		platforms = append(platforms, Platform{GOOS: entry.GOOS, GOARCH: entry.GOARCH})
	}
	sortPlatforms(platforms)
	return platforms
}
