package releasepair

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// GitHubLedgerStore reads and fast-forwards release-pairs.json over the GitHub
// API. The branch holds only the ledger file; each update creates a commit
// whose sole parent is the branch head read before, then updates the ref with
// force=false so a concurrent publication can only land first, never be
// overwritten.
type GitHubLedgerStore struct {
	APIBase    string
	Repository string
	Branch     string
	Token      string
	HTTPClient *http.Client
}

func (s *GitHubLedgerStore) httpClient() *http.Client {
	if s.HTTPClient != nil {
		return s.HTTPClient
	}
	return http.DefaultClient
}

func (s *GitHubLedgerStore) apiBase() string {
	base := strings.TrimRight(s.APIBase, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	return base
}

func (s *GitHubLedgerStore) target() (string, string, error) {
	repository := s.Repository
	if repository == "" {
		repository = LedgerRepository
	}
	if err := VerifyLedgerRepository(repository); err != nil {
		return "", "", err
	}
	branch := s.Branch
	if branch == "" {
		branch = LedgerBranch
	}
	if branch != LedgerBranch {
		return "", "", fmt.Errorf("ledger branch %q is not the official %s", branch, LedgerBranch)
	}
	return repository, branch, nil
}

// ReadHead reads the branch tip commit and the ledger at that complete commit.
func (s *GitHubLedgerStore) ReadHead() (LedgerHead, error) {
	repository, branch, err := s.target()
	if err != nil {
		return LedgerHead{}, err
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	path := fmt.Sprintf("/repos/%s/git/ref/heads/%s", repository, branch)
	if err := s.call(http.MethodGet, path, nil, &ref); err != nil {
		return LedgerHead{}, fmt.Errorf("read %s branch head: %w", branch, err)
	}
	expectedRef := "refs/heads/" + branch
	if ref.Ref != expectedRef {
		return LedgerHead{}, fmt.Errorf("read %s branch head: response ref %q is not %s", branch, ref.Ref, expectedRef)
	}
	if ref.Object.Type != "commit" {
		return LedgerHead{}, fmt.Errorf("read %s branch head: object type %q is not commit", branch, ref.Object.Type)
	}
	if !isFullCommitText(ref.Object.SHA) {
		return LedgerHead{}, fmt.Errorf("read %s branch head: object sha %q is not a full 40-character lowercase commit", branch, ref.Object.SHA)
	}
	return s.Read(ref.Object.SHA)
}

// Read reads release-pairs.json at one complete commit, never through a
// mutable branch name.
func (s *GitHubLedgerStore) Read(commit string) (LedgerHead, error) {
	if !isFullCommitText(commit) {
		return LedgerHead{}, fmt.Errorf("read ledger: commit %q is not a full 40-character lowercase commit", commit)
	}
	repository, _, err := s.target()
	if err != nil {
		return LedgerHead{}, err
	}
	var content struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	path := fmt.Sprintf("/repos/%s/contents/%s?ref=%s", repository, url.PathEscape(LedgerPath), url.QueryEscape(commit))
	if err := s.call(http.MethodGet, path, nil, &content); err != nil {
		return LedgerHead{}, fmt.Errorf("read %s at %s: %w", LedgerPath, commit, err)
	}
	if content.Encoding != "base64" {
		return LedgerHead{}, fmt.Errorf("read %s at %s: unsupported encoding %q", LedgerPath, commit, content.Encoding)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(content.Content))
	if err != nil {
		return LedgerHead{}, fmt.Errorf("decode %s at %s: %w", LedgerPath, commit, err)
	}
	ledger, err := ParseLedger(raw)
	if err != nil {
		return LedgerHead{}, err
	}
	return LedgerHead{Commit: commit, Ledger: ledger, Raw: raw}, nil
}

// FastForward appends one commit whose parent is parent and updates the branch
// ref without force. A moved branch surfaces an error and must be resolved by
// reading the head back.
func (s *GitHubLedgerStore) FastForward(parent string, content []byte) (string, error) {
	repository, branch, err := s.target()
	if err != nil {
		return "", err
	}
	if parent == "" {
		return "", fmt.Errorf("update %s: parent commit is empty", branch)
	}
	next, err := ParseLedger(content)
	if err != nil {
		return "", err
	}
	message := fmt.Sprintf("chore(release-pairs): initialize ledger")
	if tip, found := next.Tip(); found {
		message = fmt.Sprintf("chore(release-pairs): register %s", tip.ReleaseID)
	}
	var blob struct {
		SHA string `json:"sha"`
	}
	if err := s.call(http.MethodPost, fmt.Sprintf("/repos/%s/git/blobs", repository), map[string]any{
		"content": string(content), "encoding": "utf-8",
	}, &blob); err != nil {
		return "", fmt.Errorf("create ledger blob: %w", err)
	}
	if blob.SHA == "" {
		return "", fmt.Errorf("create ledger blob: response carried no sha")
	}
	var tree struct {
		SHA string `json:"sha"`
	}
	if err := s.call(http.MethodPost, fmt.Sprintf("/repos/%s/git/trees", repository), map[string]any{
		"tree": []any{map[string]any{
			"path": LedgerPath, "mode": "100644", "type": "blob", "sha": blob.SHA,
		}},
	}, &tree); err != nil {
		return "", fmt.Errorf("create ledger tree: %w", err)
	}
	if tree.SHA == "" {
		return "", fmt.Errorf("create ledger tree: response carried no sha")
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if err := s.call(http.MethodPost, fmt.Sprintf("/repos/%s/git/commits", repository), map[string]any{
		"message": message, "tree": tree.SHA, "parents": []string{parent},
	}, &commit); err != nil {
		return "", fmt.Errorf("create ledger commit: %w", err)
	}
	if commit.SHA == "" {
		return "", fmt.Errorf("create ledger commit: response carried no sha")
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	refPath := fmt.Sprintf("/repos/%s/git/refs/heads/%s", repository, branch)
	if err := s.call(http.MethodPatch, refPath, map[string]any{
		"sha": commit.SHA, "force": false,
	}, &ref); err != nil {
		return "", fmt.Errorf("fast-forward %s to %s: %w", branch, commit.SHA, err)
	}
	expectedRef := "refs/heads/" + branch
	if ref.Ref != expectedRef {
		return "", fmt.Errorf("fast-forward %s to %s: response ref %q is not %s", branch, commit.SHA, ref.Ref, expectedRef)
	}
	if ref.Object.Type != "commit" {
		return "", fmt.Errorf("fast-forward %s to %s: response object type %q is not commit", branch, commit.SHA, ref.Object.Type)
	}
	if ref.Object.SHA != commit.SHA {
		return "", fmt.Errorf("fast-forward %s: branch reports %q, expected %s", branch, ref.Object.SHA, commit.SHA)
	}
	return commit.SHA, nil
}

type githubError struct {
	Status int
	Body   string
}

func (e githubError) Error() string {
	return fmt.Sprintf("GitHub API status %d: %s", e.Status, e.Body)
}

func (s *GitHubLedgerStore) call(method, path string, body any, out any) error {
	var payload []byte
	if body != nil {
		marshalled, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = marshalled
	}
	request, err := http.NewRequest(method, s.apiBase()+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	if s.Token != "" {
		request.Header.Set("Authorization", "Bearer "+s.Token)
	}
	response, err := s.httpClient().Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return githubError{Status: response.StatusCode, Body: strings.TrimSpace(string(raw))}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode GitHub response: %w", err)
	}
	return nil
}
