package releasepair

import (
	"bytes"
	"fmt"
)

// maxPromotionAttempts bounds retries when an update error leaves the branch
// at the same commit. A moved baseline always ends the attempt with a pending
// candidate instead of rebuilding and appending in one step.
const maxPromotionAttempts = 5

// LedgerHead is the ledger at one complete commit on refs/heads/release-pairs.
type LedgerHead struct {
	Commit string
	Ledger Ledger
	Raw    []byte
}

// LedgerStore reads and updates the protected release-pairs branch.
// FastForward must refuse a parent that is no longer the branch tip (never
// force). Any error may leave the update uncertain; the caller reads the head
// back instead of treating it as success or failure.
type LedgerStore interface {
	ReadHead() (LedgerHead, error)
	Read(commit string) (LedgerHead, error)
	FastForward(parent string, content []byte) (string, error)
}

// Candidate is one built, uploaded and read-back pair. BaselinePairDigest
// names the ledger tip whose embedded index the candidate's index was built
// from; an empty string means the ledger was empty. MigrationSourceCommit and
// MigrationIndexSHA256 bind an initial-ledger migration to the fixed old
// source commit and its preserved index bytes (ADM-C-74).
type Candidate struct {
	ReleaseID             string
	PairDigest            string
	BaselinePairDigest    string
	MigrationSourceCommit string
	MigrationIndexSHA256  string
}

// CandidateBuilder builds and verifies a new pending candidate against the
// given ledger tip. Promotion never appends the result of this builder.
type CandidateBuilder func(head LedgerHead) (Candidate, error)

// PromoteOptions is one registration request for an accepted candidate.
// Build produces a pending candidate when the ledger baseline moved; that new
// digest is not registered without its own acceptance.
type PromoteOptions struct {
	ReleaseID string
	Candidate *Candidate
	Build     CandidateBuilder
}

// PromoteResult is the registered ledger state. Pending is true when the
// baseline moved and Candidate is a newly built candidate that still needs
// acceptance: no ledger entry was written for it.
type PromoteResult struct {
	Commit       string
	ParentCommit string
	Ledger       Ledger
	Candidate    Candidate
	Idempotent   bool
	Pending      bool
}

// Promote appends one release binding under ADM-C-74: fail closed on an
// unreadable ledger, treat a same-ID same-digest record as idempotent, refuse
// a same-ID different digest with ReleaseIdConflict, and when the baseline
// moved return a new pending candidate instead of registering a digest that
// has not passed acceptance.
func Promote(store LedgerStore, options PromoteOptions) (PromoteResult, error) {
	if !isReleaseIDText(options.ReleaseID) {
		return PromoteResult{}, fmt.Errorf("releaseId %q is not an allowed identifier", options.ReleaseID)
	}
	if options.Candidate == nil {
		return PromoteResult{}, fmt.Errorf("an accepted candidate is required to promote %s", options.ReleaseID)
	}
	if options.Candidate.ReleaseID != options.ReleaseID {
		return PromoteResult{}, fmt.Errorf("candidate releaseId %q does not match %q", options.Candidate.ReleaseID, options.ReleaseID)
	}
	if !isDigestText(options.Candidate.PairDigest) {
		return PromoteResult{}, fmt.Errorf("candidate digest %q is not sha256:<64 lowercase hex>", options.Candidate.PairDigest)
	}
	var lastErr error
	for attempt := 0; attempt < maxPromotionAttempts; attempt++ {
		head, err := store.ReadHead()
		if err != nil {
			return PromoteResult{}, fmt.Errorf("read %s: %w", LedgerBranch, err)
		}
		if existingDigest, found := head.Ledger.Find(options.ReleaseID); found {
			if existingDigest == options.Candidate.PairDigest {
				return PromoteResult{Commit: head.Commit, ParentCommit: head.Commit, Ledger: head.Ledger, Candidate: *options.Candidate, Idempotent: true}, nil
			}
			return PromoteResult{}, ReleaseIDConflictError{
				ReleaseID:      options.ReleaseID,
				ExistingDigest: existingDigest,
				NewDigest:      options.Candidate.PairDigest,
			}
		}
		tip := tipPairDigest(head.Ledger)
		if options.Candidate.BaselinePairDigest != tip {
			return buildPendingResult(head, options, fmt.Sprintf("candidate %s was built from baseline %q but the ledger tip is %q", options.Candidate.PairDigest, options.Candidate.BaselinePairDigest, tip))
		}
		nextLedger, _, err := AppendRelease(head.Ledger, options.ReleaseID, options.Candidate.PairDigest)
		if err != nil {
			return PromoteResult{}, err
		}
		content, err := MarshalLedger(nextLedger)
		if err != nil {
			return PromoteResult{}, err
		}
		commit, updateErr := store.FastForward(head.Commit, content)
		if updateErr == nil {
			readBack, err := store.Read(commit)
			if err != nil {
				return PromoteResult{}, fmt.Errorf("update applied at %s but the readback failed: %w", commit, err)
			}
			if err := verifyAppendReadback(head.Ledger, readBack.Ledger, options.ReleaseID, options.Candidate.PairDigest); err != nil {
				return PromoteResult{}, fmt.Errorf("readback at %s: %w", commit, err)
			}
			bound, found := readBack.Ledger.Find(options.ReleaseID)
			if !found {
				return PromoteResult{}, fmt.Errorf("readback at %s does not contain releaseId %q", commit, options.ReleaseID)
			}
			if bound != options.Candidate.PairDigest {
				return PromoteResult{}, ReleaseIDConflictError{
					ReleaseID:      options.ReleaseID,
					ExistingDigest: bound,
					NewDigest:      options.Candidate.PairDigest,
				}
			}
			branchHead, err := store.ReadHead()
			if err != nil {
				return PromoteResult{}, fmt.Errorf("update applied at %s but the branch head readback failed: %w", commit, err)
			}
			if branchHead.Commit == commit {
				if err := verifyAppendReadback(head.Ledger, branchHead.Ledger, options.ReleaseID, options.Candidate.PairDigest); err != nil {
					return PromoteResult{}, fmt.Errorf("branch head %s readback: %w", commit, err)
				}
			} else if branchBound, branchFound := branchHead.Ledger.Find(options.ReleaseID); !branchFound || branchBound != options.Candidate.PairDigest {
				return PromoteResult{}, fmt.Errorf("update applied at %s but branch head %s does not confirm releaseId %q", commit, branchHead.Commit, options.ReleaseID)
			}
			return PromoteResult{Commit: branchHead.Commit, ParentCommit: head.Commit, Ledger: branchHead.Ledger, Candidate: *options.Candidate}, nil
		}
		// A rejected or interrupted update is resolved only by reading the
		// branch back: never announce success on an unreadable branch.
		lastErr = updateErr
		current, readErr := store.ReadHead()
		if readErr != nil {
			return PromoteResult{}, fmt.Errorf("update failed (%v) and the readback failed too: %w", updateErr, readErr)
		}
		if existingDigest, found := current.Ledger.Find(options.ReleaseID); found {
			if existingDigest == options.Candidate.PairDigest {
				return PromoteResult{Commit: current.Commit, ParentCommit: current.Commit, Ledger: current.Ledger, Candidate: *options.Candidate, Idempotent: true}, nil
			}
			return PromoteResult{}, ReleaseIDConflictError{
				ReleaseID:      options.ReleaseID,
				ExistingDigest: existingDigest,
				NewDigest:      options.Candidate.PairDigest,
			}
		}
		if current.Commit != head.Commit {
			return buildPendingResult(current, options, fmt.Sprintf("the ledger moved from %s to %s while registering %s", head.Commit, current.Commit, options.ReleaseID))
		}
	}
	return PromoteResult{}, fmt.Errorf("could not append %s after %d attempts: %w", options.ReleaseID, maxPromotionAttempts, lastErr)
}

// buildPendingResult builds a fresh candidate against the moved baseline and
// returns it without touching the ledger. Its digest must pass acceptance
// before a later promote may register it.
func buildPendingResult(head LedgerHead, options PromoteOptions, reason string) (PromoteResult, error) {
	if options.Build == nil {
		return PromoteResult{}, fmt.Errorf("%s; no candidate builder was supplied to produce a pending candidate", reason)
	}
	built, err := options.Build(head)
	if err != nil {
		return PromoteResult{}, fmt.Errorf("build pending candidate against %s: %w", head.Commit, err)
	}
	if built.ReleaseID != options.ReleaseID {
		return PromoteResult{}, fmt.Errorf("pending candidate releaseId %q does not match %q", built.ReleaseID, options.ReleaseID)
	}
	if built.BaselinePairDigest != tipPairDigest(head.Ledger) {
		return PromoteResult{}, fmt.Errorf("pending candidate was built from %q but the ledger tip is %q", built.BaselinePairDigest, tipPairDigest(head.Ledger))
	}
	if !isDigestText(built.PairDigest) {
		return PromoteResult{}, fmt.Errorf("pending candidate digest %q is not sha256:<64 lowercase hex>", built.PairDigest)
	}
	return PromoteResult{Pending: true, Commit: head.Commit, ParentCommit: head.Commit, Ledger: head.Ledger, Candidate: built}, nil
}

func tipPairDigest(ledger Ledger) string {
	tip, found := ledger.Tip()
	if !found {
		return ""
	}
	return tip.PairDigest
}

// verifyAppendReadback proves the update only appended one binding: every
// earlier release keeps its value, order and serialized bytes, and the new
// entry binds the accepted digest (ADM-C-74, ADM-TC-139).
func verifyAppendReadback(previous, current Ledger, releaseID, pairDigest string) error {
	if len(current.Releases) != len(previous.Releases)+1 {
		return fmt.Errorf("carries %d releases, want %d", len(current.Releases), len(previous.Releases)+1)
	}
	for index, release := range previous.Releases {
		if current.Releases[index] != release {
			return fmt.Errorf("rewrote existing release %q", release.ReleaseID)
		}
		if index < len(previous.rawReleases) && index < len(current.rawReleases) &&
			!bytes.Equal(previous.rawReleases[index], current.rawReleases[index]) {
			return fmt.Errorf("rewrote serialized bytes of existing release %q", release.ReleaseID)
		}
	}
	if current.Releases[len(previous.Releases)] != (Release{ReleaseID: releaseID, PairDigest: pairDigest}) {
		return fmt.Errorf("new release %q does not bind %s", releaseID, pairDigest)
	}
	return nil
}
