package releasepair

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// The release ledger lives on one dedicated metadata branch; neither main nor
// a registry tag is an authoritative record (ADM-C-74).
const (
	// LedgerRepository is the only repository that holds the authoritative
	// release-pairs ledger; kosadm repositories and publish artifacts are not
	// registration sources (ADM-C-74).
	LedgerRepository = "tsic404/kos"
	LedgerBranch     = "release-pairs"
	LedgerPath       = "release-pairs.json"
)

// VerifyLedgerRepository refuses any ledger repository other than the fixed
// official one; kosadm repositories, branches and publish artifacts are not
// registration sources (ADM-C-74).
func VerifyLedgerRepository(repository string) error {
	if repository != LedgerRepository {
		return fmt.Errorf("ledger repository %q is not the official %s", repository, LedgerRepository)
	}
	return nil
}

// Release is one append-only ledger entry.
type Release struct {
	ReleaseID  string `json:"releaseId"`
	PairDigest string `json:"pairDigest"`
}

// Ledger is release-pairs.json: only schemaVersion 1 and the releases array,
// ordered by promotion.
type Ledger struct {
	SchemaVersion int
	Releases      []Release
	rawReleases   [][]byte
}

// ReleaseIDConflictError is returned when a ledger already binds a releaseId
// to a different pair manifest digest.
type ReleaseIDConflictError struct {
	ReleaseID      string
	ExistingDigest string
	NewDigest      string
}

func (e ReleaseIDConflictError) Error() string {
	return fmt.Sprintf("ReleaseIdConflict: releaseId %q is already bound to %s, refusing %s", e.ReleaseID, e.ExistingDigest, e.NewDigest)
}

// ParseLedger decodes release-pairs.json strictly. Missing or unknown members,
// duplicate keys, an unsupported schema version, duplicate release IDs and
// malformed digests all refuse the record rather than shrinking it.
func ParseLedger(data []byte) (Ledger, error) {
	document, err := decodeDocument(data)
	if err != nil {
		return Ledger{}, fmt.Errorf("release-pairs.json: %w", err)
	}
	object, err := requireObject(document)
	if err != nil {
		return Ledger{}, fmt.Errorf("release-pairs.json: %w", err)
	}
	if err := requireExactMembers(object, "schemaVersion", "releases"); err != nil {
		return Ledger{}, fmt.Errorf("release-pairs.json: %w", err)
	}
	if err := requireIntegerOne(object, "schemaVersion"); err != nil {
		return Ledger{}, fmt.Errorf("release-pairs.json: %w", err)
	}
	rawReleases, ok := object["releases"].([]any)
	if !ok {
		return Ledger{}, fmt.Errorf("release-pairs.json: releases is not an array")
	}
	releases := make([]Release, 0, len(rawReleases))
	seen := map[string]bool{}
	for _, rawRelease := range rawReleases {
		releaseObject, err := requireObject(rawRelease)
		if err != nil {
			return Ledger{}, fmt.Errorf("release-pairs.json: release entry: %w", err)
		}
		if err := requireExactMembers(releaseObject, "releaseId", "pairDigest"); err != nil {
			return Ledger{}, fmt.Errorf("release-pairs.json: release entry: %w", err)
		}
		releaseID, err := requireString(releaseObject, "releaseId")
		if err != nil {
			return Ledger{}, fmt.Errorf("release-pairs.json: release entry: %w", err)
		}
		if !isReleaseIDText(releaseID) {
			return Ledger{}, fmt.Errorf("release-pairs.json: releaseId %q is not an allowed identifier", releaseID)
		}
		if seen[releaseID] {
			return Ledger{}, fmt.Errorf("release-pairs.json: releaseId %q appears more than once", releaseID)
		}
		seen[releaseID] = true
		pairDigest, err := requireString(releaseObject, "pairDigest")
		if err != nil {
			return Ledger{}, fmt.Errorf("release-pairs.json: release entry: %w", err)
		}
		if !isDigestText(pairDigest) {
			return Ledger{}, fmt.Errorf("release-pairs.json: pairDigest %q is not sha256:<64 lowercase hex>", pairDigest)
		}
		releases = append(releases, Release{ReleaseID: releaseID, PairDigest: pairDigest})
	}
	rawEntries, err := extractRawReleases(data, len(releases))
	if err != nil {
		return Ledger{}, fmt.Errorf("release-pairs.json: %w", err)
	}
	return Ledger{SchemaVersion: 1, Releases: releases, rawReleases: rawEntries}, nil
}

// extractRawReleases keeps each releases item's serialized bytes so a later
// append cannot rewrite the entries already on the branch (ADM-C-74).
func extractRawReleases(data []byte, count int) ([][]byte, error) {
	var document struct {
		Releases []json.RawMessage `json:"releases"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	if len(document.Releases) != count {
		return nil, fmt.Errorf("releases item count changed while parsing")
	}
	rawEntries := make([][]byte, 0, len(document.Releases))
	for _, item := range document.Releases {
		rawEntries = append(rawEntries, append([]byte(nil), item...))
	}
	return rawEntries, nil
}

// MarshalLedger writes the deterministic record for a closed branch update.
func MarshalLedger(ledger Ledger) ([]byte, error) {
	releases := ledger.Releases
	if releases == nil {
		releases = []Release{}
	}
	var document []byte
	if len(ledger.rawReleases) == len(releases) {
		var buffer bytes.Buffer
		buffer.WriteString(`{"schemaVersion":1,"releases":[`)
		for index, release := range releases {
			if index > 0 {
				buffer.WriteByte(',')
			}
			if index < len(ledger.rawReleases) && matchesRawRelease(ledger.rawReleases[index], release) {
				buffer.Write(ledger.rawReleases[index])
				continue
			}
			encoded, err := json.Marshal(release)
			if err != nil {
				return nil, err
			}
			buffer.Write(encoded)
		}
		buffer.WriteString(`]}`)
		document = buffer.Bytes()
	} else {
		var err error
		document, err = json.Marshal(ledgerDocument{SchemaVersion: 1, Releases: releases})
		if err != nil {
			return nil, err
		}
	}
	if _, err := ParseLedger(document); err != nil {
		return nil, err
	}
	return document, nil
}

func matchesRawRelease(raw []byte, release Release) bool {
	if len(raw) == 0 {
		return false
	}
	document, err := decodeDocument(raw)
	if err != nil {
		return false
	}
	object, err := requireObject(document)
	if err != nil {
		return false
	}
	releaseID, err := requireString(object, "releaseId")
	if err != nil || releaseID != release.ReleaseID {
		return false
	}
	pairDigest, err := requireString(object, "pairDigest")
	if err != nil || pairDigest != release.PairDigest {
		return false
	}
	return true
}

type ledgerDocument struct {
	SchemaVersion int       `json:"schemaVersion"`
	Releases      []Release `json:"releases"`
}

// Find returns the pair digest bound to releaseID, if any.
func (l Ledger) Find(releaseID string) (string, bool) {
	for _, release := range l.Releases {
		if release.ReleaseID == releaseID {
			return release.PairDigest, true
		}
	}
	return "", false
}

// Tip returns the most recently promoted release, if any.
func (l Ledger) Tip() (Release, bool) {
	if len(l.Releases) == 0 {
		return Release{}, false
	}
	return l.Releases[len(l.Releases)-1], true
}

// AppendRelease appends one binding without touching earlier entries. A same
// ID with the same digest is idempotent; a same ID with another digest is
// ReleaseIdConflict (ADM-C-74).
func AppendRelease(ledger Ledger, releaseID, pairDigest string) (Ledger, bool, error) {
	if !isReleaseIDText(releaseID) {
		return Ledger{}, false, fmt.Errorf("releaseId %q is not an allowed identifier", releaseID)
	}
	if !isDigestText(pairDigest) {
		return Ledger{}, false, fmt.Errorf("pairDigest %q is not sha256:<64 lowercase hex>", pairDigest)
	}
	if existing, found := ledger.Find(releaseID); found {
		if existing == pairDigest {
			return ledger, false, nil
		}
		return Ledger{}, false, ReleaseIDConflictError{ReleaseID: releaseID, ExistingDigest: existing, NewDigest: pairDigest}
	}
	releases := make([]Release, 0, len(ledger.Releases)+1)
	releases = append(releases, ledger.Releases...)
	appended := Release{ReleaseID: releaseID, PairDigest: pairDigest}
	releases = append(releases, appended)
	rawReleases := [][]byte(nil)
	if len(ledger.rawReleases) == len(ledger.Releases) {
		rawReleases = make([][]byte, 0, len(releases))
		for _, raw := range ledger.rawReleases {
			rawReleases = append(rawReleases, append([]byte(nil), raw...))
		}
		encoded, err := json.Marshal(appended)
		if err != nil {
			return Ledger{}, false, err
		}
		rawReleases = append(rawReleases, encoded)
	}
	return Ledger{SchemaVersion: 1, Releases: releases, rawReleases: rawReleases}, true, nil
}
