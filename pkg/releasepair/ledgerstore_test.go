package releasepair

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeCommit struct {
	tree    string
	parents []string
	message string
}

// fakeGitHub models the GitHub Git Data API endpoints the ledger store uses.
type fakeGitHub struct {
	mu            sync.Mutex
	server        *httptest.Server
	repository    string
	branch        string
	refs          map[string]string
	commits       map[string]fakeCommit
	blobs         map[string]string
	trees         map[string]string
	seq           int
	requireToken  string
	badEncoding   bool
	badRefSHA     string
	rejectRef     bool
	lastAuth      string
	lastForce     bool
	lastMessage   string
	lastTreePaths []string
	requests      []string
	badHeadRef    string
	badHeadType   string
	badHeadSHA    string
	omitHeadSHA   bool
	omitPatchSHA  bool
	refNotMoved   bool
	badPatchRef   string
	badPatchType  string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	github := &fakeGitHub{
		repository: LedgerRepository,
		branch:     LedgerBranch,
		refs:       map[string]string{},
		commits:    map[string]fakeCommit{},
		blobs:      map[string]string{},
		trees:      map[string]string{},
	}
	github.server = httptest.NewServer(http.HandlerFunc(github.serve))
	t.Cleanup(github.server.Close)
	return github
}

func fakeObjectHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:40]
}

func (f *fakeGitHub) seedBranch(t *testing.T, content string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.putLedgerCommit(content, nil)
}

func (f *fakeGitHub) putLedgerCommit(content string, parents []string) string {
	f.seq++
	tree := fakeObjectHash(fmt.Sprintf("tree-%d-%s", f.seq, content))
	f.trees[tree] = content
	commit := fakeObjectHash(fmt.Sprintf("commit-%d-%s", f.seq, tree))
	f.commits[commit] = fakeCommit{tree: tree, parents: parents, message: "seed"}
	f.refs[f.branch] = commit
	return commit
}

func (f *fakeGitHub) store() *GitHubLedgerStore {
	return &GitHubLedgerStore{
		APIBase:    f.server.URL,
		Repository: f.repository,
		Branch:     f.branch,
		Token:      f.requireToken,
		HTTPClient: f.server.Client(),
	}
}

func (f *fakeGitHub) requestLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeGitHub) writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	f.lastAuth = r.Header.Get("Authorization")
	if f.requireToken != "" && f.lastAuth != "Bearer "+f.requireToken {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
		return
	}
	prefix := "/repos/" + f.repository
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, prefix)
	switch {
	case r.Method == http.MethodGet && path == "/git/ref/heads/"+f.branch:
		sha, found := f.refs[f.branch]
		if !found {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		refName := "refs/heads/" + f.branch
		if f.badHeadRef != "" {
			refName = f.badHeadRef
		}
		objectType := "commit"
		if f.badHeadType != "" {
			objectType = f.badHeadType
		}
		headSHA := sha
		if f.badHeadSHA != "" {
			headSHA = f.badHeadSHA
		}
		if f.omitHeadSHA {
			headSHA = ""
		}
		f.writeJSON(w, http.StatusOK, map[string]any{
			"ref":    refName,
			"object": map[string]any{"sha": headSHA, "type": objectType},
		})
	case r.Method == http.MethodGet && path == "/contents/"+LedgerPath:
		commit := r.URL.Query().Get("ref")
		record, found := f.commits[commit]
		if !found {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		content, found := f.trees[record.tree]
		if !found {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		if f.badEncoding {
			f.writeJSON(w, http.StatusOK, map[string]any{"type": "file", "encoding": "none", "content": ""})
			return
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(content))
		var wrapped strings.Builder
		for index := 0; index < len(encoded); index += 60 {
			end := index + 60
			if end > len(encoded) {
				end = len(encoded)
			}
			wrapped.WriteString(encoded[index:end])
			wrapped.WriteString("\n")
		}
		f.writeJSON(w, http.StatusOK, map[string]any{"type": "file", "encoding": "base64", "content": wrapped.String()})
	case r.Method == http.MethodPost && path == "/git/blobs":
		var body struct {
			Content  string `json:"content"`
			Encoding string `json:"encoding"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil || body.Encoding != "utf-8" {
			http.Error(w, `{"message":"invalid blob"}`, http.StatusUnprocessableEntity)
			return
		}
		sha := fakeObjectHash(body.Content)
		f.blobs[sha] = body.Content
		f.writeJSON(w, http.StatusCreated, map[string]any{"sha": sha})
	case r.Method == http.MethodPost && path == "/git/trees":
		var body struct {
			BaseTree string `json:"base_tree"`
			Tree     []struct {
				Path string `json:"path"`
				Mode string `json:"mode"`
				Type string `json:"type"`
				SHA  string `json:"sha"`
			} `json:"tree"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, `{"message":"invalid tree"}`, http.StatusUnprocessableEntity)
			return
		}
		f.lastTreePaths = nil
		content := ""
		for _, entry := range body.Tree {
			f.lastTreePaths = append(f.lastTreePaths, entry.Path)
			if entry.Path != LedgerPath || entry.Mode != "100644" || entry.Type != "blob" {
				http.Error(w, `{"message":"unexpected tree entry"}`, http.StatusUnprocessableEntity)
				return
			}
			blob, found := f.blobs[entry.SHA]
			if !found {
				http.Error(w, `{"message":"unknown blob"}`, http.StatusUnprocessableEntity)
				return
			}
			content = blob
		}
		if body.BaseTree != "" {
			http.Error(w, `{"message":"base_tree must not be used"}`, http.StatusUnprocessableEntity)
			return
		}
		sha := fakeObjectHash("tree:" + content)
		f.trees[sha] = content
		f.writeJSON(w, http.StatusCreated, map[string]any{"sha": sha})
	case r.Method == http.MethodPost && path == "/git/commits":
		var body struct {
			Message string   `json:"message"`
			Tree    string   `json:"tree"`
			Parents []string `json:"parents"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, `{"message":"invalid commit"}`, http.StatusUnprocessableEntity)
			return
		}
		if _, found := f.trees[body.Tree]; !found || len(body.Parents) != 1 {
			http.Error(w, `{"message":"invalid commit"}`, http.StatusUnprocessableEntity)
			return
		}
		f.seq++
		sha := fakeObjectHash(fmt.Sprintf("commit:%d:%s:%s", f.seq, body.Tree, body.Parents[0]))
		f.commits[sha] = fakeCommit{tree: body.Tree, parents: body.Parents, message: body.Message}
		f.lastMessage = body.Message
		f.writeJSON(w, http.StatusCreated, map[string]any{"sha": sha})
	case r.Method == http.MethodPatch && path == "/git/refs/heads/"+f.branch:
		var body struct {
			SHA   string `json:"sha"`
			Force bool   `json:"force"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, `{"message":"invalid ref update"}`, http.StatusUnprocessableEntity)
			return
		}
		f.lastForce = body.Force
		if f.rejectRef {
			http.Error(w, `{"message":"Update is not a fast forward"}`, http.StatusUnprocessableEntity)
			return
		}
		commit, found := f.commits[body.SHA]
		if !found || body.Force {
			http.Error(w, `{"message":"Update is not a fast forward"}`, http.StatusUnprocessableEntity)
			return
		}
		if current, hasHead := f.refs[f.branch]; hasHead && (len(commit.parents) == 0 || commit.parents[0] != current) {
			http.Error(w, `{"message":"Update is not a fast forward"}`, http.StatusUnprocessableEntity)
			return
		}
		if !f.refNotMoved {
			f.refs[f.branch] = body.SHA
		}
		if f.omitPatchSHA {
			f.writeJSON(w, http.StatusOK, map[string]any{
				"ref":    "refs/heads/" + f.branch,
				"object": map[string]any{"type": "commit"},
			})
			return
		}
		reported := body.SHA
		if f.badRefSHA != "" {
			reported = f.badRefSHA
		}
		patchRef := "refs/heads/" + f.branch
		if f.badPatchRef != "" {
			patchRef = f.badPatchRef
		}
		patchType := "commit"
		if f.badPatchType != "" {
			patchType = f.badPatchType
		}
		f.writeJSON(w, http.StatusOK, map[string]any{
			"ref":    patchRef,
			"object": map[string]any{"sha": reported, "type": patchType},
		})
	default:
		http.NotFound(w, r)
	}
}

func TestGitHubLedgerStore__readsHeadAndAppendsAFastForwardCommit(t *testing.T) {
	github := newFakeGitHub(t)
	github.requireToken = "secret"
	seed := github.seedBranch(t, string(ledgerBytes(t)))
	store := github.store()
	head, err := store.ReadHead()
	if err != nil {
		t.Fatalf("ReadHead: %v", err)
	}
	if head.Commit != seed || len(head.Ledger.Releases) != 0 {
		t.Fatalf("head = %+v", head)
	}
	content := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")})
	commit, err := store.FastForward(head.Commit, content)
	if err != nil {
		t.Fatalf("FastForward: %v", err)
	}
	if commit == "" || commit == head.Commit {
		t.Fatalf("commit = %q", commit)
	}
	if github.lastAuth != "Bearer secret" {
		t.Fatalf("authorization header = %q", github.lastAuth)
	}
	if github.lastForce {
		t.Fatal("ledger update used force")
	}
	if github.lastMessage != "chore(release-pairs): register v0.1.0" {
		t.Fatalf("commit message = %q", github.lastMessage)
	}
	if parents := github.commits[commit].parents; len(parents) != 1 || parents[0] != seed {
		t.Fatalf("commit parents = %v, want only %s", parents, seed)
	}
	if len(github.lastTreePaths) != 1 || github.lastTreePaths[0] != LedgerPath {
		t.Fatalf("tree paths = %v, want only %s", github.lastTreePaths, LedgerPath)
	}
	readBack, err := store.Read(commit)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if bound, found := readBack.Ledger.Find("v0.1.0"); !found || bound != digestFilled("a") {
		t.Fatalf("read back binding = %q, %v", bound, found)
	}
	head, err = store.ReadHead()
	if err != nil || head.Commit != commit || len(head.Ledger.Releases) != 1 {
		t.Fatalf("head after update = %+v, %v", head, err)
	}
	// Emptying the ledger uses the initialization message.
	emptyCommit, err := store.FastForward(commit, ledgerBytes(t))
	if err != nil {
		t.Fatalf("FastForward empty: %v", err)
	}
	if github.lastMessage != "chore(release-pairs): initialize ledger" {
		t.Fatalf("empty commit message = %q", github.lastMessage)
	}
	if _, err := store.Read(emptyCommit); err != nil {
		t.Fatalf("Read empty commit: %v", err)
	}
}

func TestGitHubLedgerStore__failsClosedOnUninitializedBranchAndApiErrors(t *testing.T) {
	github := newFakeGitHub(t)
	store := github.store()
	if _, err := store.ReadHead(); err == nil || !strings.Contains(err.Error(), "status 404") {
		t.Fatalf("uninitialized branch error = %v", err)
	}
	if _, err := store.Read(""); err == nil {
		t.Fatal("empty commit accepted")
	}
	if _, err := store.Read("missing"); err == nil || !strings.Contains(err.Error(), "full 40") {
		t.Fatalf("short commit error = %v", err)
	}
	if _, err := store.Read(strings.Repeat("c", 40)); err == nil || !strings.Contains(err.Error(), "status 404") {
		t.Fatalf("missing commit error = %v", err)
	}
	github.seedBranch(t, string(ledgerBytes(t)))
	github.requireToken = "secret"
	if _, err := store.ReadHead(); err == nil || !strings.Contains(err.Error(), "status 401") {
		t.Fatalf("missing token error = %v", err)
	}
	github.requireToken = ""
	github.badEncoding = true
	if _, err := store.ReadHead(); err == nil || !strings.Contains(err.Error(), "encoding") {
		t.Fatalf("unsupported encoding error = %v", err)
	}
	github.badEncoding = false
	github.seedBranch(t, `{"schemaVersion":1,"releases":[{"releaseId":"v1"}]}`)
	if _, err := store.ReadHead(); err == nil || !strings.Contains(err.Error(), "release-pairs.json") {
		t.Fatalf("invalid ledger content error = %v", err)
	}
}

func TestGitHubLedgerStore__refusesNonFastForwardAndRefMismatch(t *testing.T) {
	github := newFakeGitHub(t)
	seed := github.seedBranch(t, string(ledgerBytes(t)))
	store := github.store()
	head, err := store.Read(seed)
	if err != nil {
		t.Fatalf("Read seed: %v", err)
	}
	first, err := store.FastForward(head.Commit, ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")}))
	if err != nil {
		t.Fatalf("first FastForward: %v", err)
	}
	before, err := store.ReadHead()
	if err != nil {
		t.Fatalf("ReadHead after first append: %v", err)
	}
	if before.Commit != first {
		t.Fatalf("branch head = %s, want %s", before.Commit, first)
	}
	if _, err := store.FastForward(head.Commit, ledgerBytes(t, Release{ReleaseID: "v0.2.0", PairDigest: digestFilled("b")})); err == nil || !strings.Contains(err.Error(), "fast-forward") {
		t.Fatalf("stale parent error = %v", err)
	}
	after, err := store.ReadHead()
	if err != nil {
		t.Fatalf("ReadHead after rejected update: %v", err)
	}
	if after.Commit != before.Commit || !bytes.Equal(after.Raw, before.Raw) {
		t.Fatalf("branch moved on rejected old-parent update: head %s -> %s, raw changed = %v", before.Commit, after.Commit, !bytes.Equal(after.Raw, before.Raw))
	}
	fixed, err := store.Read(after.Commit)
	if err != nil || fixed.Commit != after.Commit || !bytes.Equal(fixed.Raw, after.Raw) {
		t.Fatalf("fixed-commit readback = %+v, %v; want %s raw %s", fixed, err, after.Commit, after.Raw)
	}
	if _, err := store.FastForward("", ledgerBytes(t)); err == nil {
		t.Fatal("empty parent accepted")
	}
	if _, err := store.FastForward(first, []byte("not a ledger")); err == nil {
		t.Fatal("invalid ledger content accepted")
	}
	github.rejectRef = true
	if _, err := store.FastForward(first, ledgerBytes(t, Release{ReleaseID: "v0.2.0", PairDigest: digestFilled("b")})); err == nil || !strings.Contains(err.Error(), "fast-forward") {
		t.Fatalf("rejected ref update error = %v", err)
	}
	github.rejectRef = false
	github.badRefSHA = digestFilled("f")
	if _, err := store.FastForward(first, ledgerBytes(t, Release{ReleaseID: "v0.2.0", PairDigest: digestFilled("b")})); err == nil || !strings.Contains(err.Error(), "branch reports") {
		t.Fatalf("ref mismatch error = %v", err)
	}
}

func TestGitHubLedgerStore__rejectsMalformedBranchHeadsWithoutReadingRecord(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*fakeGitHub)
		want      string
	}{
		{"wrong ref", func(f *fakeGitHub) { f.badHeadRef = "refs/heads/main" }, "response ref"},
		{"non-commit object", func(f *fakeGitHub) { f.badHeadType = "tag" }, "not commit"},
		{"short sha", func(f *fakeGitHub) { f.badHeadSHA = "abc" }, "full 40"},
		{"missing sha", func(f *fakeGitHub) { f.omitHeadSHA = true }, "full 40"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			github := newFakeGitHub(t)
			github.seedBranch(t, string(ledgerBytes(t)))
			testCase.configure(github)
			store := github.store()
			if _, err := store.ReadHead(); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("ReadHead error = %v, want it to mention %q", err, testCase.want)
			}
			requests := github.requestLog()
			if len(requests) != 1 || requests[0] != "GET /repos/tsic404/kos/git/ref/heads/release-pairs" {
				t.Fatalf("malformed head requests = %v, want only the branch ref read", requests)
			}
		})
	}
}

func TestGitHubLedgerStore__readsOnlyFullCommits(t *testing.T) {
	github := newFakeGitHub(t)
	github.seedBranch(t, string(ledgerBytes(t)))
	store := github.store()
	for _, commit := range []string{"", "release-pairs", "main", strings.Repeat("a", 39), strings.Repeat("A", 40)} {
		if _, err := store.Read(commit); err == nil || !strings.Contains(err.Error(), "full 40") {
			t.Fatalf("Read(%q) error = %v, want a full-commit error", commit, err)
		}
	}
	if requests := github.requestLog(); len(requests) != 0 {
		t.Fatalf("invalid commits triggered HTTP requests: %v", requests)
	}
}

func TestGitHubLedgerStore__rejectsUnconfirmedRefReceipts(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*fakeGitHub)
		want      string
	}{
		{"missing object sha", func(f *fakeGitHub) { f.omitPatchSHA = true }, "branch reports"},
		{"wrong ref", func(f *fakeGitHub) { f.badPatchRef = "refs/heads/main" }, "response ref"},
		{"non-commit object", func(f *fakeGitHub) { f.badPatchType = "tag" }, "not commit"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			github := newFakeGitHub(t)
			seed := github.seedBranch(t, string(ledgerBytes(t)))
			testCase.configure(github)
			store := github.store()
			if _, err := store.FastForward(seed, ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")})); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("FastForward error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestPromote__requiresTheAuthoritativeBranchToConfirmTheUpdate(t *testing.T) {
	confirmed := candidateFor("v0.1.0", digestFilled("a"), "")
	t.Run("unconfirmed receipt and branch not advanced is not success", func(t *testing.T) {
		github := newFakeGitHub(t)
		seed := github.seedBranch(t, string(ledgerBytes(t)))
		github.omitPatchSHA = true
		github.refNotMoved = true
		store := github.store()
		if _, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: confirmed}); err == nil || !strings.Contains(err.Error(), "could not append") {
			t.Fatalf("Promote error = %v, want unconfirmed update exhaustion", err)
		}
		head, err := store.ReadHead()
		if err != nil || head.Commit != seed || string(head.Raw) != string(ledgerBytes(t)) {
			t.Fatalf("branch after unconfirmed update = %+v, %v", head, err)
		}
		if len(github.commits) <= 1 {
			t.Fatalf("fixture did not keep created commits readable: %d commits", len(github.commits))
		}
		created := ""
		for commit := range github.commits {
			if commit != seed {
				created = commit
				break
			}
		}
		if created == "" {
			t.Fatal("fixture created no readable commit")
		}
		if got, err := store.Read(created); err != nil || got.Commit != created {
			t.Fatalf("created commit %s is unreadable: %+v, %v", created, got, err)
		}
	})
	t.Run("unconfirmed receipt with an advanced branch succeeds by branch readback", func(t *testing.T) {
		github := newFakeGitHub(t)
		seed := github.seedBranch(t, string(ledgerBytes(t)))
		github.omitPatchSHA = true
		store := github.store()
		result, err := Promote(store, PromoteOptions{ReleaseID: "v0.1.0", Candidate: confirmed})
		if err != nil {
			t.Fatalf("Promote with branch-confirmed update: %v", err)
		}
		if !result.Idempotent || result.Commit == seed {
			t.Fatalf("result = %+v, want branch-confirmed idempotent success", result)
		}
		head, err := store.ReadHead()
		if err != nil || head.Commit != result.Commit || len(head.Ledger.Releases) != 1 || head.Ledger.Releases[0].PairDigest != digestFilled("a") {
			t.Fatalf("branch after confirmed readback = %+v, %v", head, err)
		}
	})
}

func TestGitHubLedgerStore__acceptsOnlyTheOfficialRepositoryAndBranch(t *testing.T) {
	github := newFakeGitHub(t)
	seed := github.seedBranch(t, string(ledgerBytes(t)))
	content := ledgerBytes(t, Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")})
	for _, repository := range []string{"tsic404/kosadm", "attacker/kos"} {
		store := &GitHubLedgerStore{APIBase: github.server.URL, Repository: repository, Branch: LedgerBranch, HTTPClient: github.server.Client()}
		if _, err := store.ReadHead(); err == nil || !strings.Contains(err.Error(), "official tsic404/kos") {
			t.Fatalf("ReadHead(%q) error = %v", repository, err)
		}
		if _, err := store.Read(seed); err == nil || !strings.Contains(err.Error(), "official tsic404/kos") {
			t.Fatalf("Read(%q) error = %v", repository, err)
		}
		if _, err := store.FastForward(seed, content); err == nil || !strings.Contains(err.Error(), "official tsic404/kos") {
			t.Fatalf("FastForward(%q) error = %v", repository, err)
		}
	}
	store := &GitHubLedgerStore{APIBase: github.server.URL, Repository: LedgerRepository, Branch: "main", HTTPClient: github.server.Client()}
	if _, err := store.ReadHead(); err == nil || !strings.Contains(err.Error(), "official release-pairs") {
		t.Fatalf("wrong branch ReadHead error = %v", err)
	}
	if _, err := store.FastForward(seed, content); err == nil || !strings.Contains(err.Error(), "official release-pairs") {
		t.Fatalf("wrong branch FastForward error = %v", err)
	}
	defaultStore := &GitHubLedgerStore{APIBase: github.server.URL, Branch: LedgerBranch, HTTPClient: github.server.Client()}
	if head, err := defaultStore.ReadHead(); err != nil || head.Commit != seed {
		t.Fatalf("default repository ReadHead = %+v, %v", head, err)
	}
}
