package releasepair

import (
	"errors"
	"strings"
	"testing"
)

func candidateFor(releaseID, pairDigest, baseline string) *Candidate {
	return &Candidate{ReleaseID: releaseID, PairDigest: pairDigest, BaselinePairDigest: baseline}
}

func TestPromote__appendsAgainstAnEmptyLedger(t *testing.T) {
	store := newMemoryLedgerStore(t, nil)
	candidate := candidateFor("v0.1.0", digestFilled("a"), "")
	result, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidate})
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if result.Idempotent || result.Commit == "" || result.Candidate.PairDigest != digestFilled("a") {
		t.Fatalf("result = %+v", result)
	}
	head := store.head(t)
	if len(head.Ledger.Releases) != 1 || head.Ledger.Releases[0] != (Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")}) {
		t.Fatalf("ledger = %+v", head.Ledger.Releases)
	}
	if head.Commit != result.Commit {
		t.Fatalf("result commit %s differs from branch head %s", result.Commit, head.Commit)
	}
}

func TestPromote__isIdempotentForTheSameIDAndDigest(t *testing.T) {
	store := newMemoryLedgerStore(t, nil)
	candidate := candidateFor("v0.1.0", digestFilled("a"), "")
	first, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidate})
	if err != nil {
		t.Fatalf("first Promote: %v", err)
	}
	updates := store.updates
	second, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidate})
	if err != nil {
		t.Fatalf("second Promote: %v", err)
	}
	if !second.Idempotent || second.Commit != first.Commit {
		t.Fatalf("second result = %+v", second)
	}
	if store.updates != updates {
		t.Fatalf("idempotent promotion wrote the branch again: updates %d -> %d", updates, store.updates)
	}
	if head := store.head(t); len(head.Ledger.Releases) != 1 {
		t.Fatalf("ledger grew on idempotent promotion: %+v", head.Ledger.Releases)
	}
}

func TestPromote__refusesASameIDWithAnotherDigest(t *testing.T) {
	store := newMemoryLedgerStore(t, nil)
	if _, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidateFor("v0.1.0", digestFilled("a"), "")}); err != nil {
		t.Fatalf("first Promote: %v", err)
	}
	_, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidateFor("v0.1.0", digestFilled("b"), digestFilled("a"))})
	var conflict ReleaseIDConflictError
	if !errors.As(err, &conflict) || conflict.ExistingDigest != digestFilled("a") || conflict.NewDigest != digestFilled("b") {
		t.Fatalf("conflict error = %v", err)
	}
	if head := store.head(t); len(head.Ledger.Releases) != 1 || head.Ledger.Releases[0].PairDigest != digestFilled("a") {
		t.Fatalf("ledger changed on conflict: %+v", head.Ledger.Releases)
	}
}

func TestPromote__movedBaselineReturnsPendingCandidateWithoutAppending(t *testing.T) {
	store := newMemoryLedgerStore(t, nil)
	store.onUpdate = func(s *memoryLedgerStore) {
		s.appendToBranch(t, "v0.1.0", digestFilled("a"))
	}
	buildCalls := 0
	build := func(head LedgerHead) (Candidate, error) {
		buildCalls++
		if got := tipPairDigest(head.Ledger); got != digestFilled("a") {
			return Candidate{}, errors.New("expected the competing tip")
		}
		return Candidate{ReleaseID: "v0.2.0", PairDigest: digestFilled("c"), BaselinePairDigest: digestFilled("a")}, nil
	}
	options := PromoteOptions{
		ReleaseID: "v0.2.0",
		Candidate: candidateFor("v0.2.0", digestFilled("b"), ""),
		Build:     build,
	}
	result, err := Promote(store, options)
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if buildCalls != 1 {
		t.Fatalf("builder calls = %d, want 1", buildCalls)
	}
	if !result.Pending || result.Idempotent {
		t.Fatalf("result = %+v, want a pending candidate", result)
	}
	if result.Candidate.PairDigest != digestFilled("c") || result.Candidate.BaselinePairDigest != digestFilled("a") {
		t.Fatalf("result candidate = %+v", result.Candidate)
	}
	head := store.head(t)
	if len(head.Ledger.Releases) != 1 || head.Ledger.Releases[0] != (Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")}) {
		t.Fatalf("ledger changed while returning a pending candidate: %+v", head.Ledger.Releases)
	}
	accepted, err := Promote(store, PromoteOptions{ReleaseID: "v0.2.0", Candidate: &result.Candidate})
	if err != nil {
		t.Fatalf("Promote accepted pending candidate: %v", err)
	}
	if accepted.Pending || accepted.Candidate.PairDigest != digestFilled("c") {
		t.Fatalf("accepted result = %+v", accepted)
	}
	head = store.head(t)
	if len(head.Ledger.Releases) != 2 ||
		head.Ledger.Releases[0] != (Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")}) ||
		head.Ledger.Releases[1] != (Release{ReleaseID: "v0.2.0", PairDigest: digestFilled("c")}) {
		t.Fatalf("ledger after accepting pending candidate = %+v", head.Ledger.Releases)
	}
}

func TestPromote__preDispatchBaselineMismatchReturnsPendingWithoutAppending(t *testing.T) {
	store := newMemoryLedgerStore(t, ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")}))
	updates := store.updates
	buildCalls := 0
	build := func(head LedgerHead) (Candidate, error) {
		buildCalls++
		if got := tipPairDigest(head.Ledger); got != digestFilled("a") {
			return Candidate{}, errors.New("expected the current tip")
		}
		return Candidate{ReleaseID: "v0.2.0", PairDigest: digestFilled("c"), BaselinePairDigest: digestFilled("a")}, nil
	}
	result, err := Promote(store, PromoteOptions{
		ReleaseID: "v0.2.0",
		Candidate: candidateFor("v0.2.0", digestFilled("b"), ""),
		Build:     build,
	})
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if !result.Pending || buildCalls != 1 || store.updates != updates {
		t.Fatalf("result = %+v, buildCalls = %d, updates = %d -> %d", result, buildCalls, updates, store.updates)
	}
	if result.Candidate.PairDigest != digestFilled("c") || result.Candidate.BaselinePairDigest != digestFilled("a") {
		t.Fatalf("pending candidate = %+v", result.Candidate)
	}
	if head := store.head(t); len(head.Ledger.Releases) != 1 {
		t.Fatalf("ledger changed on pending result: %+v", head.Ledger.Releases)
	}
}

func TestPromote__concurrentRegistrationsBothLandWithoutLosingEntries(t *testing.T) {
	store := newMemoryLedgerStore(t, nil)
	build := func(releaseID, digest string) CandidateBuilder {
		return func(head LedgerHead) (Candidate, error) {
			return Candidate{ReleaseID: releaseID, PairDigest: digest, BaselinePairDigest: tipPairDigest(head.Ledger)}, nil
		}
	}
	type outcome struct {
		result PromoteResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	go func() {
		result, err := Promote(store, PromoteOptions{
			ReleaseID: "v0.1.0",
			Candidate: candidateFor("v0.1.0", digestFilled("a"), ""),
			Build:     build("v0.1.0", digestFilled("a")),
		})
		outcomes <- outcome{result: result, err: err}
	}()
	go func() {
		result, err := Promote(store, PromoteOptions{
			ReleaseID: "v0.2.0",
			Candidate: candidateFor("v0.2.0", digestFilled("b"), ""),
			Build:     build("v0.2.0", digestFilled("b")),
		})
		outcomes <- outcome{result: result, err: err}
	}()
	var pending []PromoteResult
	for index := 0; index < 2; index++ {
		got := <-outcomes
		if got.err != nil {
			t.Fatalf("concurrent Promote error: %v", got.err)
		}
		if got.result.Pending {
			pending = append(pending, got.result)
		}
	}
	if len(pending) != 1 {
		t.Fatalf("pending results = %d, want exactly one losing registration to return a pending candidate", len(pending))
	}
	if head := store.head(t); len(head.Ledger.Releases) != 1 {
		t.Fatalf("pending candidate was registered without acceptance: %+v", head.Ledger.Releases)
	}
	if _, err := Promote(store, PromoteOptions{ReleaseID: pending[0].Candidate.ReleaseID, Candidate: &pending[0].Candidate}); err != nil {
		t.Fatalf("accept pending concurrent candidate: %v", err)
	}
	head := store.head(t)
	if len(head.Ledger.Releases) != 2 {
		t.Fatalf("ledger = %+v, want both registrations", head.Ledger.Releases)
	}
	first, foundFirst := head.Ledger.Find("v0.1.0")
	second, foundSecond := head.Ledger.Find("v0.2.0")
	if !foundFirst || !foundSecond || first != digestFilled("a") || second != digestFilled("b") {
		t.Fatalf("registrations = %q, %q", first, second)
	}
}

func TestPromote__concurrentSameIDDifferentDigestConflicts(t *testing.T) {
	store := newMemoryLedgerStore(t, nil)
	type outcome struct {
		result PromoteResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	go func() {
		result, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidateFor("v0.1.0", digestFilled("a"), "")})
		outcomes <- outcome{result: result, err: err}
	}()
	go func() {
		result, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidateFor("v0.1.0", digestFilled("b"), "")})
		outcomes <- outcome{result: result, err: err}
	}()
	successes, conflicts := 0, 0
	for index := 0; index < 2; index++ {
		got := <-outcomes
		switch {
		case got.err == nil:
			successes++
		default:
			var conflict ReleaseIDConflictError
			if !errors.As(got.err, &conflict) {
				t.Fatalf("concurrent error = %v, want ReleaseIdConflict", got.err)
			}
			conflicts++
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes = %d, conflicts = %d", successes, conflicts)
	}
	if head := store.head(t); len(head.Ledger.Releases) != 1 {
		t.Fatalf("ledger = %+v", head.Ledger.Releases)
	}
}

func TestPromote__resolvesInterruptedAndLostUpdatesByReadingBack(t *testing.T) {
	t.Run("interrupted before commit retries without duplicating", func(t *testing.T) {
		store := newMemoryLedgerStore(t, nil)
		store.failBefore = 1
		candidate := candidateFor("v0.1.0", digestFilled("a"), "")
		result, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidate})
		if err != nil {
			t.Fatalf("Promote: %v", err)
		}
		if result.Idempotent || store.updates != 2 {
			t.Fatalf("result = %+v, updates = %d, want a retry", result, store.updates)
		}
		if head := store.head(t); len(head.Ledger.Releases) != 1 {
			t.Fatalf("ledger = %+v", head.Ledger.Releases)
		}
		if got, want := store.commits[store.current], string(ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")})); got != want {
			t.Fatalf("retried ledger bytes = %s, want %s", got, want)
		}
	})
	t.Run("response lost after commit reports the existing binding", func(t *testing.T) {
		store := newMemoryLedgerStore(t, nil)
		store.failAfter = 1
		candidate := candidateFor("v0.1.0", digestFilled("a"), "")
		result, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidate})
		if err != nil {
			t.Fatalf("Promote: %v", err)
		}
		if !result.Idempotent || store.updates != 1 {
			t.Fatalf("result = %+v, updates = %d, want one committed write", result, store.updates)
		}
		if head := store.head(t); len(head.Ledger.Releases) != 1 {
			t.Fatalf("ledger = %+v", head.Ledger.Releases)
		}
		if got, want := store.commits[store.current], string(ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")})); got != want {
			t.Fatalf("committed ledger bytes = %s, want %s", got, want)
		}
	})
}

func TestPromote__failsClosedOnUnreadableOrUnconfirmedUpdates(t *testing.T) {
	t.Run("unreadable ledger", func(t *testing.T) {
		store := newMemoryLedgerStore(t, nil)
		store.readErr = errors.New("branch unreachable")
		_, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidateFor("v0.1.0", digestFilled("a"), "")})
		if err == nil || !strings.Contains(err.Error(), "branch unreachable") || store.updates != 0 {
			t.Fatalf("error = %v, updates = %d", err, store.updates)
		}
	})
	t.Run("readback failure after applied update", func(t *testing.T) {
		store := newMemoryLedgerStore(t, nil)
		store.failReadback = true
		_, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidateFor("v0.1.0", digestFilled("a"), "")})
		if err == nil || !strings.Contains(err.Error(), "readback failed") {
			t.Fatalf("error = %v, want readback failure", err)
		}
	})
	t.Run("update failure and readback failure", func(t *testing.T) {
		store := newMemoryLedgerStore(t, nil)
		store.failBefore = 1
		store.onUpdate = func(s *memoryLedgerStore) {
			s.mu.Lock()
			s.readErr = errors.New("branch unreachable")
			s.mu.Unlock()
		}
		_, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidateFor("v0.1.0", digestFilled("a"), "")})
		if err == nil || !strings.Contains(err.Error(), "readback failed too") {
			t.Fatalf("error = %v, want an unconfirmed update error", err)
		}
	})
	t.Run("branch never advances", func(t *testing.T) {
		store := newMemoryLedgerStore(t, nil)
		store.failBefore = 100
		_, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: candidateFor("v0.1.0", digestFilled("a"), "")})
		if err == nil || !strings.Contains(err.Error(), "could not append") {
			t.Fatalf("error = %v, want exhausted attempts", err)
		}
		if store.updates != maxPromotionAttempts {
			t.Fatalf("updates = %d, want %d", store.updates, maxPromotionAttempts)
		}
	})
}

func TestPromote__validatesOptionsAndExistingBindings(t *testing.T) {
	store := newMemoryLedgerStore(t, nil)
	if _, err := Promote(store, PromoteOptions{ReleaseID: "bad id", Candidate: candidateFor("bad id", digestFilled("a"), "")}); err == nil {
		t.Fatal("invalid releaseId accepted")
	}
	if _, err := Promote(store, PromoteOptions{ReleaseID: "v1", Candidate: candidateFor("v2", digestFilled("a"), "")}); err == nil {
		t.Fatal("mismatched candidate releaseId accepted")
	}
	if _, err := Promote(store, PromoteOptions{ReleaseID: "v1"}); err == nil || !strings.Contains(err.Error(), "accepted candidate is required") {
		t.Fatalf("missing candidate error = %v", err)
	}
	if _, err := Promote(store, PromoteOptions{ReleaseID: "v1", Candidate: candidateFor("v1", "not-a-digest", "")}); err == nil || !strings.Contains(err.Error(), "candidate digest") {
		t.Fatalf("invalid candidate digest error = %v", err)
	}
	if _, err := Promote(store, PromoteOptions{ReleaseID: "v1", Candidate: candidateFor("v1", digestFilled("a"), "baseline-mismatch")}); err == nil || !strings.Contains(err.Error(), "no candidate builder") {
		t.Fatalf("missing builder error = %v", err)
	}
	_, err := Promote(store, PromoteOptions{
		ReleaseID: "v1",
		Candidate: candidateFor("v1", digestFilled("a"), ""),
		Build: func(LedgerHead) (Candidate, error) {
			return Candidate{ReleaseID: "v1", PairDigest: digestFilled("a")}, nil
		},
	})
	// Candidate baseline matched the empty head, so the builder was not
	// needed; the append succeeds.
	if err != nil {
		t.Fatalf("Promote with matching baseline: %v", err)
	}

	store = newMemoryLedgerStore(t, nil)
	_, err = Promote(store, PromoteOptions{
		ReleaseID: "v1",
		Candidate: candidateFor("v1", digestFilled("a"), "stale"),
		Build: func(LedgerHead) (Candidate, error) {
			return Candidate{ReleaseID: "v1", PairDigest: digestFilled("a"), BaselinePairDigest: "still-wrong"}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "was built from") {
		t.Fatalf("builder baseline mismatch error = %v", err)
	}

	store = newMemoryLedgerStore(t, ledgerBytes(t, Release{ReleaseID: "v1", PairDigest: digestFilled("a")}))
	if _, err := Promote(store, PromoteOptions{ReleaseID: "v1", Candidate: candidateFor("v1", digestFilled("a"), digestFilled("a"))}); err != nil {
		t.Fatalf("existing same digest error = %v", err)
	}
	result, err := Promote(store, PromoteOptions{ReleaseID: "v1", Candidate: candidateFor("v1", digestFilled("a"), "")})
	if err != nil || !result.Idempotent {
		t.Fatalf("existing ID same digest = %+v, %v", result, err)
	}
	_, err = Promote(store, PromoteOptions{ReleaseID: "v1", Candidate: candidateFor("v1", digestFilled("b"), digestFilled("a"))})
	var conflict ReleaseIDConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("existing ID different digest error = %v", err)
	}
}

type rewritingReadbackStore struct {
	automation *memoryLedgerStore
	rewrite    func([]byte) []byte
}

func (s *rewritingReadbackStore) ReadHead() (LedgerHead, error) {
	return s.automation.ReadHead()
}

func (s *rewritingReadbackStore) Read(commit string) (LedgerHead, error) {
	head, err := s.automation.Read(commit)
	if err != nil || s.rewrite == nil {
		return head, err
	}
	raw := s.rewrite(head.Raw)
	ledger, err := ParseLedger(raw)
	if err != nil {
		return LedgerHead{}, err
	}
	return LedgerHead{Commit: head.Commit, Ledger: ledger, Raw: raw}, nil
}

func (s *rewritingReadbackStore) FastForward(parent string, content []byte) (string, error) {
	return s.automation.FastForward(parent, content)
}

func TestPromote__refusesReadbackThatRewritesExistingRecordBytesOrOrder(t *testing.T) {
	initial := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")})
	candidate := candidateFor("v0.2.0", digestFilled("b"), digestFilled("a"))
	cases := []struct {
		name    string
		rewrite func([]byte) []byte
		want    string
	}{
		{
			name: "rewrites an existing serialized entry",
			rewrite: func(raw []byte) []byte {
				return []byte(strings.ReplaceAll(string(raw), `{"releaseId":"v0.1.0",`, `{"releaseId":"v0.1.0", `))
			},
			want: "rewrote serialized bytes",
		},
		{
			name: "changes an existing binding",
			rewrite: func(raw []byte) []byte {
				return []byte(strings.ReplaceAll(string(raw), digestFilled("a"), digestFilled("f")))
			},
			want: "rewrote existing release",
		},
		{
			name: "reorders existing records",
			rewrite: func(raw []byte) []byte {
				return ledgerBytes(t,
					Release{ReleaseID: "v0.2.0", PairDigest: digestFilled("b")},
					Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")},
				)
			},
			want: "rewrote existing release",
		},
		{
			name: "drops the accepted entry",
			rewrite: func(raw []byte) []byte {
				return ledgerBytes(t)
			},
			want: "carries 0 releases",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			store := &rewritingReadbackStore{
				automation: newMemoryLedgerStore(t, initial),
				rewrite:    testCase.rewrite,
			}
			_, err := Promote(store, PromoteOptions{ReleaseID: "v0.2.0", Candidate: candidate})
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("Promote error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestPromote__fixtureKeepsPriorCommitsIntactAndReadsBackByCommit(t *testing.T) {
	store := newMemoryLedgerStore(t, ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")}))
	first, err := Promote(store, PromoteOptions{
		ReleaseID: "v0.2.0",
		Candidate: candidateFor("v0.2.0", digestFilled("b"), digestFilled("a")),
	})
	if err != nil {
		t.Fatalf("first Promote: %v", err)
	}
	before := append([]byte(nil), store.commits[first.Commit]...)
	second, err := Promote(store, PromoteOptions{
		ReleaseID: "v0.3.0",
		Candidate: candidateFor("v0.3.0", digestFilled("c"), digestFilled("b")),
	})
	if err != nil {
		t.Fatalf("second Promote: %v", err)
	}
	if store.commits[first.Commit] != string(before) {
		t.Fatalf("second promotion rewrote commit %s:\nbefore %s\nafter %s", first.Commit, before, store.commits[first.Commit])
	}
	if store.parents[second.Commit] != first.Commit {
		t.Fatalf("second commit parent = %q, want %q", store.parents[second.Commit], first.Commit)
	}
	head := store.head(t)
	if want := `{"schemaVersion":1,"releases":[{"releaseId":"v0.1.0","pairDigest":"` + digestFilled("a") +
		`"},{"releaseId":"v0.2.0","pairDigest":"` + digestFilled("b") +
		`"},{"releaseId":"v0.3.0","pairDigest":"` + digestFilled("c") + `"}]}`; string(head.Raw) != want {
		t.Fatalf("ledger bytes = %s\nwant %s", head.Raw, want)
	}
	for _, commit := range []string{first.Commit, second.Commit} {
		readBack, err := store.Read(commit)
		if err != nil || readBack.Commit != commit {
			t.Fatalf("read back commit %s = %+v, %v", commit, readBack, err)
		}
	}
}
