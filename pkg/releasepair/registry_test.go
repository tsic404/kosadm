package releasepair

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type fakeStoredManifest struct {
	mediaType string
	raw       []byte
}

// fakeRegistry is an in-process OCI distribution server with a bearer token
// challenge, blob upload sessions and digest-addressed manifests.
type fakeRegistry struct {
	mu          sync.Mutex
	server      *httptest.Server
	manifests   map[string]map[string]fakeStoredManifest
	blobs       map[string]map[string][]byte
	requireAuth bool
	tokenFail   bool
	noLocation  bool
	badDigest   string
	tokens      []string
	basicAuth   string
	uploadSeq   int
	requests    []string
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	t.Helper()
	registry := &fakeRegistry{
		manifests: map[string]map[string]fakeStoredManifest{},
		blobs:     map[string]map[string][]byte{},
	}
	registry.server = httptest.NewServer(http.HandlerFunc(registry.serve))
	t.Cleanup(registry.server.Close)
	return registry
}

func (f *fakeRegistry) baseURL() string {
	return f.server.URL
}

func (f *fakeRegistry) requestLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeRegistry) client() *RegistryClient {
	return &RegistryClient{BaseURL: f.server.URL, HTTPClient: f.server.Client(), Username: "push-user", Password: "push-token"}
}

func (f *fakeRegistry) challenge(w http.ResponseWriter, scope string) {
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test",scope="%s"`, f.server.URL, scope))
	w.WriteHeader(http.StatusUnauthorized)
}

func (f *fakeRegistry) authorized(w http.ResponseWriter, r *http.Request, scope string) bool {
	if r.Header.Get("Authorization") == "Bearer test-token" {
		return true
	}
	if f.requireAuth {
		f.challenge(w, scope)
		return false
	}
	return true
}

func splitV2Path(path string) (repository, kind, reference string) {
	trimmed := strings.TrimPrefix(path, "/v2/")
	for _, marker := range []string{"/manifests/", "/blobs/uploads/", "/blobs/"} {
		if index := strings.Index(trimmed, marker); index >= 0 {
			return trimmed[:index], strings.TrimPrefix(marker, "/"), trimmed[index+len(marker):]
		}
	}
	return trimmed, "", ""
}

func (f *fakeRegistry) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if r.URL.Path == "/token" {
		f.tokens = append(f.tokens, r.URL.Query().Get("scope"))
		if username, password, ok := r.BasicAuth(); ok {
			f.basicAuth = username + ":" + password
		}
		if f.tokenFail {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "test-token"})
		return
	}
	repository, kind, reference := splitV2Path(r.URL.Path)
	if f.blobs[repository] == nil {
		f.blobs[repository] = map[string][]byte{}
	}
	if f.manifests[repository] == nil {
		f.manifests[repository] = map[string]fakeStoredManifest{}
	}
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(kind, "manifests/"):
		scope := "repository:" + repository + ":pull"
		if !f.authorized(w, r, scope) {
			return
		}
		manifest, found := f.manifests[repository][reference]
		if !found {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", manifest.mediaType)
		_, _ = w.Write(manifest.raw)
	case r.Method == http.MethodPut && strings.HasPrefix(kind, "manifests/"):
		scope := "repository:" + repository + ":pull,push"
		if !f.authorized(w, r, scope) {
			return
		}
		raw, _ := io.ReadAll(r.Body)
		digest := sha256Digest(raw)
		if strings.HasPrefix(reference, "sha256:") && reference != digest {
			http.Error(w, "digest mismatch", http.StatusBadRequest)
			return
		}
		f.manifests[repository][digest] = fakeStoredManifest{mediaType: r.Header.Get("Content-Type"), raw: raw}
		if !strings.HasPrefix(reference, "sha256:") {
			f.manifests[repository][reference] = f.manifests[repository][digest]
		}
		reported := digest
		if f.badDigest != "" {
			reported = f.badDigest
		}
		w.Header().Set("Docker-Content-Digest", reported)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && strings.HasPrefix(kind, "blobs/"):
		scope := "repository:" + repository + ":pull"
		if !f.authorized(w, r, scope) {
			return
		}
		blob, found := f.blobs[repository][reference]
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(blob)
	case r.Method == http.MethodPost && kind == "blobs/uploads/":
		scope := "repository:" + repository + ":pull,push"
		if !f.authorized(w, r, scope) {
			return
		}
		f.uploadSeq++
		if !f.noLocation {
			w.Header().Set("Location", "/v2/"+repository+"/blobs/uploads/"+strconv.Itoa(f.uploadSeq))
		}
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPut && strings.HasPrefix(kind, "blobs/uploads/"):
		scope := "repository:" + repository + ":pull,push"
		if !f.authorized(w, r, scope) {
			return
		}
		raw, _ := io.ReadAll(r.Body)
		digest := r.URL.Query().Get("digest")
		if sha256Digest(raw) != digest {
			http.Error(w, "digest mismatch", http.StatusBadRequest)
			return
		}
		f.blobs[repository][digest] = raw
		w.WriteHeader(http.StatusCreated)
	default:
		http.NotFound(w, r)
	}
}

func TestRegistryClient__pushesBlobsAndManifestsThenReadsThemBack(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	client := registry.client()
	blobDigest, err := client.PushBlob("tsic404/kosadm", []byte("raw-cli-bytes"))
	if err != nil {
		t.Fatalf("PushBlob: %v", err)
	}
	if blobDigest != sha256Digest([]byte("raw-cli-bytes")) {
		t.Fatalf("blob digest = %s", blobDigest)
	}
	manifest := []byte(`{"schemaVersion":2,"artifactType":"test"}`)
	manifestDigest, err := client.PushManifest("tsic404/kosadm", sha256Digest(manifest), PairManifestMedia, manifest)
	if err != nil {
		t.Fatalf("PushManifest: %v", err)
	}
	repository := client.Repository("tsic404/kosadm")
	mediaType, readBack, err := repository.ReadManifest(manifestDigest)
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if mediaType != PairManifestMedia || string(readBack) != string(manifest) {
		t.Fatalf("read back manifest = %q %q", mediaType, readBack)
	}
	readBlob, err := repository.ReadBlob(blobDigest)
	if err != nil {
		t.Fatalf("ReadBlob: %v", err)
	}
	if string(readBlob) != "raw-cli-bytes" {
		t.Fatalf("read back blob = %q", readBlob)
	}
	if len(registry.tokens) == 0 {
		t.Fatal("no registry token was requested")
	}
	if registry.basicAuth != "push-user:push-token" {
		t.Fatalf("token basic auth = %q", registry.basicAuth)
	}
}

func TestRegistryClient__readsAnonymouslyWhenTheRepositoryAllowsIt(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.manifests["tsic404/kosadm"] = map[string]fakeStoredManifest{
		digestFilled("a"): {mediaType: PairManifestMedia, raw: []byte(`{"schemaVersion":2}`)},
	}
	registry.blobs["tsic404/kosadm"] = map[string][]byte{digestFilled("b"): []byte("blob")}
	client := &RegistryClient{BaseURL: registry.baseURL(), HTTPClient: registry.server.Client()}
	repository := client.Repository("tsic404/kosadm")
	mediaType, raw, err := repository.ReadManifest(digestFilled("a"))
	if err != nil || mediaType != PairManifestMedia || string(raw) != `{"schemaVersion":2}` {
		t.Fatalf("ReadManifest = %q, %q, %v", mediaType, raw, err)
	}
	if blob, err := repository.ReadBlob(digestFilled("b")); err != nil || string(blob) != "blob" {
		t.Fatalf("ReadBlob = %q, %v", blob, err)
	}
	if len(registry.tokens) != 0 {
		t.Fatalf("anonymous repository still requested tokens: %v", registry.tokens)
	}
}

func TestRegistryClient__surfacesDistributionAndAuthFailures(t *testing.T) {
	registry := newFakeRegistry(t)
	registry.requireAuth = true
	client := registry.client()
	repository := client.Repository("tsic404/kosadm")
	if _, _, err := repository.ReadManifest(digestFilled("a")); err == nil || !strings.Contains(err.Error(), "status 404") {
		t.Fatalf("missing manifest error = %v", err)
	}
	if _, err := repository.ReadBlob(digestFilled("b")); err == nil || !strings.Contains(err.Error(), "status 404") {
		t.Fatalf("missing blob error = %v", err)
	}

	registry.badDigest = digestFilled("f")
	manifest := []byte(`{"schemaVersion":2}`)
	if _, err := client.PushManifest("tsic404/kosadm", sha256Digest(manifest), PairManifestMedia, manifest); err == nil || !strings.Contains(err.Error(), "manifest digest") {
		t.Fatalf("manifest digest mismatch error = %v", err)
	}
	registry.badDigest = ""

	tokenFail := newFakeRegistry(t)
	tokenFail.requireAuth = true
	tokenFail.tokenFail = true
	if _, _, err := tokenFail.client().Repository("tsic404/kosadm").ReadManifest(digestFilled("a")); err == nil || !strings.Contains(err.Error(), "status 401") {
		t.Fatalf("token failure error = %v", err)
	}

	noLocation := newFakeRegistry(t)
	noLocation.requireAuth = true
	noLocation.noLocation = true
	if _, err := noLocation.client().PushBlob("tsic404/kosadm", []byte("x")); err == nil || !strings.Contains(err.Error(), "Location") {
		t.Fatalf("missing upload Location error = %v", err)
	}

	invalid := &RegistryClient{BaseURL: "not a url"}
	if _, _, err := invalid.Repository("r").ReadManifest(digestFilled("a")); err == nil {
		t.Fatal("invalid registry base URL accepted")
	}
	if _, err := invalid.PushBlob("r", []byte("x")); err == nil {
		t.Fatal("invalid registry base URL accepted for push")
	}
	if _, err := invalid.PushManifest("r", "ref", PairManifestMedia, []byte("x")); err == nil {
		t.Fatal("invalid registry base URL accepted for manifest push")
	}
}

func TestSplitRepositoryHost__splitsAndRefusesMalformed(t *testing.T) {
	host, repository, err := SplitRepositoryHost("ghcr.io/tsic404/kosadm")
	if err != nil || host != "ghcr.io" || repository != "tsic404/kosadm" {
		t.Fatalf("SplitRepositoryHost = %q, %q, %v", host, repository, err)
	}
	for _, reference := range []string{"", "ghcr.io", "/kosadm", "ghcr.io/"} {
		if _, _, err := SplitRepositoryHost(reference); err == nil {
			t.Fatalf("SplitRepositoryHost(%q) succeeded", reference)
		}
	}
}

func TestParseBearerChallenge__parsesAndRefusesMalformedHeaders(t *testing.T) {
	challenge, err := parseBearerChallenge(`Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:tsic404/kosadm:pull,push"`)
	if err != nil {
		t.Fatalf("parseBearerChallenge: %v", err)
	}
	if challenge.realm != "https://ghcr.io/token" || challenge.service != "ghcr.io" || challenge.scope != "repository:tsic404/kosadm:pull,push" {
		t.Fatalf("challenge = %+v", challenge)
	}
	if _, err := parseBearerChallenge(`Basic realm="x"`); err == nil {
		t.Fatal("non-bearer challenge accepted")
	}
	if _, err := parseBearerChallenge(`Bearer service="x"`); err == nil {
		t.Fatal("bearer challenge without realm accepted")
	}
}
