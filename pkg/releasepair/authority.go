package releasepair

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ReleaseMaintainerUnauthorizedError is the failure ADM-C-75 requires when the
// workflow_dispatch actor is not an approved release maintainer: the publish
// job must not start, no secret-bearing step may run, and the workflow fails
// or is skipped with this marker.
type ReleaseMaintainerUnauthorizedError struct {
	Actor string
}

func (e ReleaseMaintainerUnauthorizedError) Error() string {
	return fmt.Sprintf("ReleaseMaintainerUnauthorized: actor %q is not an approved maintainer of the kosadm repository", e.Actor)
}

// IsReleaseMaintainerUnauthorized reports whether err carries the ADM-C-75
// unauthorized-actor marker.
func IsReleaseMaintainerUnauthorized(err error) bool {
	var unauthorized ReleaseMaintainerUnauthorizedError
	return errors.As(err, &unauthorized)
}

// MaintainerAllowlistEnv names the comma-separated allowlist of approved
// maintainer logins configured on the kosadm repository. It is one accepted
// source of maintainer identity; repository permission is the other.
const MaintainerAllowlistEnv = "RELEASE_MAINTAINERS"

// maintainerPermission accepts only the repository roles GitHub exposes as
// admin or maintain. A package-write or plain repository write permission is
// not an approved release maintainer role (ADM-C-75).
func maintainerPermission(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "admin", "maintain":
		return true
	default:
		return false
	}
}

func parseMaintainerAllowlist(raw string) []string {
	entries := []string{}
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		entries = append(entries, trimmed)
	}
	return entries
}

func loginInAllowlist(actor string, allowlist []string) bool {
	for _, entry := range allowlist {
		if strings.EqualFold(strings.TrimSpace(entry), actor) {
			return true
		}
	}
	return false
}

// MaintainerAuthority resolves the workflow_dispatch actor against the
// kosadm repository's approved maintainer allowlist and repository permission
// role. Only github.actor is consulted: commit author, sourceRef author, fork
// identity and package-write permission are never accepted (ADM-C-75).
type MaintainerAuthority struct {
	Actor           string
	Allowlist       []string
	APIBase         string
	Repository      string
	HTTPClient      *http.Client
	Token           string
	Permission      string
	CheckPermission func(actor string) (string, error)
}

func (a *MaintainerAuthority) apiBase() string {
	base := strings.TrimRight(a.APIBase, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	return base
}

func (a *MaintainerAuthority) client() *http.Client {
	if a.HTTPClient != nil {
		return a.HTTPClient
	}
	return http.DefaultClient
}

func (a *MaintainerAuthority) repositoryPermission(actor string) (string, error) {
	repository := a.Repository
	if repository == "" {
		repository = "tsic404/kosadm"
	}
	path := fmt.Sprintf("/repos/%s/collaborators/%s/permission", repository, url.PathEscape(actor))
	request, err := http.NewRequest(http.MethodGet, a.apiBase()+path, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	if a.Token != "" {
		request.Header.Set("Authorization", "Bearer "+a.Token)
	}
	response, err := a.client().Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("check repository permission of %q: GitHub API status %d: %s", actor, response.StatusCode, strings.TrimSpace(string(raw)))
	}
	var payload struct {
		Permission string `json:"permission"`
		User       struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", fmt.Errorf("decode repository permission response: %w", err)
	}
	if payload.User.Login != "" && !strings.EqualFold(payload.User.Login, actor) {
		return "", fmt.Errorf("check repository permission of %q: response is for %q", actor, payload.User.Login)
	}
	return payload.Permission, nil
}

func (a *MaintainerAuthority) resolveRole() (string, error) {
	if strings.TrimSpace(a.Permission) != "" {
		return a.Permission, nil
	}
	if a.CheckPermission != nil {
		return a.CheckPermission(a.Actor)
	}
	return a.repositoryPermission(a.Actor)
}

// Authorize enforces the ADM-C-75 actor gate. Only the actor's explicit
// allowlist entry or approved repository role (admin/maintain) authorizes
// publication; any other actor returns ReleaseMaintainerUnauthorizedError.
func (a *MaintainerAuthority) Authorize() (string, error) {
	actor := strings.TrimSpace(a.Actor)
	if actor == "" {
		return "", ReleaseMaintainerUnauthorizedError{Actor: a.Actor}
	}
	if loginInAllowlist(actor, a.Allowlist) {
		return "allowlist", nil
	}
	role, err := a.resolveRole()
	if err != nil {
		return "", fmt.Errorf("check maintainer role of %q: %w", actor, err)
	}
	if maintainerPermission(role) {
		return "repository role " + strings.ToLower(strings.TrimSpace(role)), nil
	}
	return "", ReleaseMaintainerUnauthorizedError{Actor: actor}
}

// PublisherIdentity is the resolved workflow_dispatch actor after the
// maintainer gate and protected environment approval accepted the run.
type PublisherIdentity struct {
	Actor       string `json:"actor"`
	Role        string `json:"role"`
	Environment string `json:"environment"`
	Approved    bool   `json:"approved"`
	SourceRef   string `json:"sourceRef"`
	RunID       string `json:"runId,omitempty"`
	Repository  string `json:"repository"`
}

func validateSourceRef(sourceRef string) error {
	if strings.TrimSpace(sourceRef) == "" {
		return errors.New("sourceRef is required: name the existing checkout-able commit, tag or branch")
	}
	if strings.HasPrefix(strings.TrimSpace(sourceRef), "-") || strings.ContainsAny(sourceRef, "\x00\n\r") {
		return fmt.Errorf("sourceRef %q is not a checkout-able git ref", sourceRef)
	}
	return nil
}

func resolveMaintainerRole(streams CommandIO) (string, string, error) {
	actor := strings.TrimSpace(streams.Getenv("GITHUB_ACTOR"))
	authority := &MaintainerAuthority{
		Actor:      actor,
		Allowlist:  parseMaintainerAllowlist(streams.Getenv(MaintainerAllowlistEnv)),
		APIBase:    streams.Getenv("GITHUB_API_URL"),
		Repository: streams.Getenv("GITHUB_REPOSITORY"),
		Token:      streams.Getenv("GITHUB_TOKEN"),
	}
	if streams.CheckMaintainer != nil {
		authority.CheckPermission = streams.CheckMaintainer
	}
	role, err := authority.Authorize()
	if err != nil {
		return actor, "", err
	}
	return actor, role, nil
}

// AuthorizeActor enforces only the ADM-C-75 actor gate and sourceRef input
// validation. It is used by the no-secret preflight job so an unauthorized
// workflow_dispatch run fails with ReleaseMaintainerUnauthorized before the
// protected publish job can start.
func AuthorizeActor(streams CommandIO, sourceRef string) (PublisherIdentity, error) {
	actor, role, err := resolveMaintainerRole(streams)
	if err != nil {
		return PublisherIdentity{}, err
	}
	if err := validateSourceRef(sourceRef); err != nil {
		return PublisherIdentity{}, err
	}
	repository := strings.TrimSpace(streams.Getenv("GITHUB_REPOSITORY"))
	if repository == "" {
		repository = "tsic404/kosadm"
	}
	return PublisherIdentity{
		Actor:      actor,
		Role:       role,
		SourceRef:  sourceRef,
		RunID:      strings.TrimSpace(streams.Getenv("GITHUB_RUN_ID")),
		Repository: repository,
	}, nil
}

// ResolvePublisherIdentity validates the workflow_dispatch actor, the
// protected environment approval and the checkout-able sourceRef before any
// publish step may access a secret.
func ResolvePublisherIdentity(streams CommandIO, sourceRef string) (PublisherIdentity, error) {
	identity, err := AuthorizeActor(streams, sourceRef)
	if err != nil {
		return PublisherIdentity{}, err
	}
	environment := strings.TrimSpace(streams.Getenv("RELEASE_ENVIRONMENT"))
	if environment == "" {
		environment = "release-publish"
	}
	if !strings.EqualFold(strings.TrimSpace(streams.Getenv("RELEASE_ENVIRONMENT_APPROVED")), "true") {
		return PublisherIdentity{}, fmt.Errorf("release environment %q has no documented protected approval; refusing to enter publish steps", environment)
	}
	identity.Environment = environment
	identity.Approved = true
	return identity, nil
}

// ResolveMigrationIdentity enforces the protected environment approval and
// the same actor allowlist/role gate for the separate one-time docs migration.
func ResolveMigrationIdentity(streams CommandIO) (PublisherIdentity, error) {
	actor, role, err := resolveMaintainerRole(streams)
	if err != nil {
		return PublisherIdentity{}, err
	}
	environment := strings.TrimSpace(streams.Getenv("RELEASE_ENVIRONMENT"))
	if environment == "" {
		environment = "release-docs-migration"
	}
	if !strings.EqualFold(strings.TrimSpace(streams.Getenv("RELEASE_ENVIRONMENT_APPROVED")), "true") {
		return PublisherIdentity{}, fmt.Errorf("release environment %q has no documented protected approval; refusing the docs migration", environment)
	}
	repository := strings.TrimSpace(streams.Getenv("GITHUB_REPOSITORY"))
	if repository == "" {
		repository = "tsic404/kosadm"
	}
	return PublisherIdentity{
		Actor:       actor,
		Role:        role,
		Environment: environment,
		Approved:    true,
		RunID:       strings.TrimSpace(streams.Getenv("GITHUB_RUN_ID")),
		Repository:  repository,
	}, nil
}

// ReaderIO is the credential-free anonymous-reader surface. It never has
// access to KOS_LEDGER_TOKEN, KOSADM_DOCS_TOKEN or GHCR write credentials.
type ReaderIO struct {
	Registry   *RegistryClient
	Ledger     *GitHubLedgerStore
	SourceDir  string
	ReadExport func(binaryPath string) ([]byte, error)
}

func (r ReaderIO) validateReaderCredentials() error {
	if r.Registry == nil {
		return errors.New("formal reader check has no anonymous registry client")
	}
	if r.Registry.Username != "" || r.Registry.Password != "" {
		return errors.New("formal reader check must not carry registry credentials")
	}
	if r.Ledger == nil {
		return errors.New("formal reader check has no anonymous ledger store")
	}
	if r.Ledger.Token != "" {
		return errors.New("formal reader check must not carry a ledger token")
	}
	return nil
}

func (r ReaderIO) pairRepository() (string, ContentRepository, error) {
	host, repository, err := SplitRepositoryHost(PairRepository)
	if err != nil {
		return "", nil, err
	}
	base, err := r.Registry.baseURL()
	if err != nil {
		return "", nil, err
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host != host {
		return "", nil, fmt.Errorf("anonymous reader registry %q does not serve %s", r.Registry.BaseURL, PairRepository)
	}
	return repository, r.Registry.Repository(repository), nil
}

func (r ReaderIO) controlPlaneRepository(controlPlaneImage string) (ContentRepository, error) {
	name := controlPlaneImage
	if at := strings.IndexByte(name, '@'); at >= 0 {
		name = name[:at]
	}
	if name != ControlPlaneRepository {
		return nil, fmt.Errorf("control-plane image repository %q is not the official %s", name, ControlPlaneRepository)
	}
	host, repository, err := SplitRepositoryHost(name)
	if err != nil {
		return nil, err
	}
	base, err := r.Registry.baseURL()
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host != host {
		return nil, fmt.Errorf("control-plane image host %q is not served by anonymous reader %q", host, r.Registry.BaseURL)
	}
	return r.Registry.Repository(repository), nil
}

// FormalReaderCheck performs the post-registration ADM-C-74 formal check
// through the anonymous reader path: fixed manifest digest, control-plane
// digest and platform set, authoritative ledger binding at the branch head
// commit, local CLI bytes and the index that CLI exports. It is given no
// tokens and writes no registry or ledger state.
func (r ReaderIO) FormalReaderCheck(releaseID, controlPlaneImage, candidateDigest string, local Platform) (FormalResult, error) {
	if err := r.validateReaderCredentials(); err != nil {
		return FormalResult{}, err
	}
	if r.Ledger == nil {
		return FormalResult{}, errors.New("formal reader check has no anonymous ledger store")
	}
	head, err := r.Ledger.ReadHead()
	if err != nil {
		return FormalResult{}, fmt.Errorf("reader read %s: %w", LedgerBranch, err)
	}
	return r.formalReaderCheck(head, releaseID, controlPlaneImage, candidateDigest, local)
}

// FormalReaderCheckAtLedgerCommit performs the same anonymous formal check
// pinned to one exact ledger commit instead of the mutable branch head. The
// protected docs migration uses it to prove that supplied formal evidence is
// bound to a real ledger registration and the fixed pair, not to a merely
// well-formed JSON document.
func (r ReaderIO) FormalReaderCheckAtLedgerCommit(releaseID, controlPlaneImage, candidateDigest, ledgerCommit string, local Platform) (FormalResult, error) {
	if err := r.validateReaderCredentials(); err != nil {
		return FormalResult{}, err
	}
	if r.Ledger == nil {
		return FormalResult{}, errors.New("formal reader check has no anonymous ledger store")
	}
	if !isFullCommitText(ledgerCommit) {
		return FormalResult{}, fmt.Errorf("ledger commit %q is not a full 40-character lowercase commit", ledgerCommit)
	}
	head, err := r.Ledger.Read(ledgerCommit)
	if err != nil {
		return FormalResult{}, fmt.Errorf("reader read ledger commit %s: %w", ledgerCommit, err)
	}
	return r.formalReaderCheck(head, releaseID, controlPlaneImage, candidateDigest, local)
}

func (r ReaderIO) formalReaderCheck(head LedgerHead, releaseID, controlPlaneImage, candidateDigest string, local Platform) (FormalResult, error) {
	if err := r.validateReaderCredentials(); err != nil {
		return FormalResult{}, err
	}
	if !isReleaseIDText(releaseID) {
		return FormalResult{}, fmt.Errorf("releaseId %q is not an allowed identifier", releaseID)
	}
	if !isDigestText(candidateDigest) {
		return FormalResult{}, fmt.Errorf("manifest digest %q is not sha256:<64 lowercase hex>", candidateDigest)
	}
	if _, err := ControlPlaneDigest(controlPlaneImage); err != nil {
		return FormalResult{}, err
	}
	_, pairRepo, err := r.pairRepository()
	if err != nil {
		return FormalResult{}, err
	}
	controlRepo, err := r.controlPlaneRepository(controlPlaneImage)
	if err != nil {
		return FormalResult{}, err
	}
	_, manifestBytes, err := pairRepo.ReadManifest(candidateDigest)
	if err != nil {
		return FormalResult{}, fmt.Errorf("reader read candidate %s: %w", candidateDigest, err)
	}
	verified, err := VerifyPairArtifact(candidateDigest, manifestBytes, pairRepo)
	if err != nil {
		return FormalResult{}, err
	}
	if verified.Pair.ReleaseID != releaseID {
		return FormalResult{}, fmt.Errorf("pair %s declares releaseId %q, want %q", candidateDigest, verified.Pair.ReleaseID, releaseID)
	}
	if verified.Pair.ControlPlaneImage != controlPlaneImage {
		return FormalResult{}, fmt.Errorf("pair %s targets %q, want %q", candidateDigest, verified.Pair.ControlPlaneImage, controlPlaneImage)
	}
	if err := VerifyLedgerBinding(head.Ledger, verified.Pair, candidateDigest); err != nil {
		return FormalResult{}, err
	}
	platforms, err := VerifyControlPlaneImage(verified.Pair, controlRepo)
	if err != nil {
		return FormalResult{}, err
	}
	entry, found := verified.Pair.Platform(local.GOOS, local.GOARCH)
	if !found {
		return FormalResult{}, fmt.Errorf("pair carries no CLI for reader platform %s/%s", local.GOOS, local.GOARCH)
	}
	cliBytes := verified.CLIs[entry.Asset]
	localCLI, err := VerifyLocalCLI(verified.Pair, local, cliBytes)
	if err != nil {
		return FormalResult{}, err
	}
	workDir, err := os.MkdirTemp("", "releasepair-reader-*")
	if err != nil {
		return FormalResult{}, err
	}
	defer os.RemoveAll(workDir)
	binaryPath := filepath.Join(workDir, entry.Asset)
	if err := os.WriteFile(binaryPath, cliBytes, 0o700); err != nil {
		return FormalResult{}, err
	}
	export := r.ReadExport
	if export == nil {
		export = RunCapabilityIndex
	}
	exported, err := export(binaryPath)
	if err != nil {
		return FormalResult{}, err
	}
	if err := VerifyExportedIndex(verified.Pair, exported); err != nil {
		return FormalResult{}, err
	}
	return FormalResult{
		Pair:          verified,
		Platforms:     platforms,
		LocalCLI:      localCLI,
		Formal:        true,
		LedgerBinding: candidateDigest,
		LedgerCommit:  head.Commit,
	}, nil
}
