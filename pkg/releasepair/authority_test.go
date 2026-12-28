package releasepair

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func envStreams(values map[string]string) CommandIO {
	return CommandIO{
		Getenv: func(key string) string { return values[key] },
	}
}

func TestMaintainerAuthority__allowsOnlyAllowlistOrAdminMaintainRole(t *testing.T) {
	allowlisted := &MaintainerAuthority{Actor: "Push-User", Allowlist: []string{"push-user"}}
	role, err := allowlisted.Authorize()
	if err != nil || role != "allowlist" {
		t.Fatalf("allowlisted authorize = %q, %v", role, err)
	}

	for _, testCase := range []struct {
		name   string
		actor  string
		role   string
		want   string
		unauth bool
	}{
		{"admin", "alice", "admin", "repository role admin", false},
		{"maintain", "alice", "maintain", "repository role maintain", false},
		{"write is not maintainer", "alice", "write", "", true},
		{"read is not maintainer", "alice", "read", "", true},
		{"empty actor", "", "admin", "", true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			authority := &MaintainerAuthority{
				Actor:           testCase.actor,
				CheckPermission: func(string) (string, error) { return testCase.role, nil },
			}
			got, err := authority.Authorize()
			if testCase.unauth {
				if !IsReleaseMaintainerUnauthorized(err) || !strings.Contains(err.Error(), "ReleaseMaintainerUnauthorized") {
					t.Fatalf("authorize error = %v, want ReleaseMaintainerUnauthorized", err)
				}
				return
			}
			if err != nil || got != testCase.want {
				t.Fatalf("authorize = %q, %v, want %q", got, err, testCase.want)
			}
		})
	}

	failing := &MaintainerAuthority{
		Actor:           "alice",
		CheckPermission: func(string) (string, error) { return "", http.ErrHandlerTimeout },
	}
	if _, err := failing.Authorize(); err == nil || IsReleaseMaintainerUnauthorized(err) {
		t.Fatalf("permission API failure = %v, want a fail-closed non-unauthorized error", err)
	}
}

func TestMaintainerAuthority__readsRepositoryPermissionForGitHubActor(t *testing.T) {
	var path, authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		authorization = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"permission":"maintain","user":{"login":"alice"}}`))
	}))
	defer server.Close()

	authority := &MaintainerAuthority{
		Actor:      "alice",
		APIBase:    server.URL,
		Repository: "tsic404/kosadm",
		Token:      "read-token",
	}
	role, err := authority.Authorize()
	if err != nil || role != "repository role maintain" {
		t.Fatalf("authorize = %q, %v", role, err)
	}
	if path != "/repos/tsic404/kosadm/collaborators/alice/permission" {
		t.Fatalf("permission path = %q", path)
	}
	if authorization != "Bearer read-token" {
		t.Fatalf("permission authorization = %q", authorization)
	}
}

func TestAuthorizeActor__failsBeforePublishStepsForNonMaintainer(t *testing.T) {
	streams := envStreams(map[string]string{
		"GITHUB_ACTOR":        "outsider",
		"RELEASE_MAINTAINERS": "push-user",
	})
	streams.CheckMaintainer = func(string) (string, error) { return "write", nil }
	_, err := AuthorizeActor(streams, "main")
	if !IsReleaseMaintainerUnauthorized(err) {
		t.Fatalf("AuthorizeActor error = %v, want ReleaseMaintainerUnauthorized", err)
	}

	streams = envStreams(map[string]string{
		"GITHUB_ACTOR":        "push-user",
		"RELEASE_MAINTAINERS": "push-user",
	})
	if _, err := AuthorizeActor(streams, "main"); err != nil {
		t.Fatalf("allowlisted AuthorizeActor: %v", err)
	}
	for _, sourceRef := range []string{"", "  ", "-main", "main\n", "main\x00"} {
		if _, err := AuthorizeActor(streams, sourceRef); err == nil {
			t.Fatalf("AuthorizeActor accepted invalid sourceRef %q", sourceRef)
		}
	}
}

func TestResolvePublisherIdentity__requiresProtectedEnvironmentApproval(t *testing.T) {
	values := map[string]string{
		"GITHUB_ACTOR":                 "push-user",
		"RELEASE_MAINTAINERS":          "push-user",
		"RELEASE_ENVIRONMENT":          "release-publish",
		"RELEASE_ENVIRONMENT_APPROVED": "false",
	}
	streams := envStreams(values)
	if _, err := ResolvePublisherIdentity(streams, "main"); err == nil || !strings.Contains(err.Error(), "protected approval") {
		t.Fatalf("unapproved publish identity = %v", err)
	}
	values["RELEASE_ENVIRONMENT_APPROVED"] = "true"
	identity, err := ResolvePublisherIdentity(streams, "main")
	if err != nil || !identity.Approved || identity.Environment != "release-publish" || identity.Actor != "push-user" {
		t.Fatalf("approved publish identity = %+v, %v", identity, err)
	}
}

func TestResolveMigrationIdentity__requiresProtectedEnvironmentApproval(t *testing.T) {
	values := map[string]string{
		"GITHUB_ACTOR":                 "push-user",
		"RELEASE_MAINTAINERS":          "push-user",
		"RELEASE_ENVIRONMENT":          "release-docs-migration",
		"RELEASE_ENVIRONMENT_APPROVED": "",
	}
	streams := envStreams(values)
	if _, err := ResolveMigrationIdentity(streams); err == nil || !strings.Contains(err.Error(), "protected approval") {
		t.Fatalf("unapproved migration identity = %v", err)
	}
	values["RELEASE_ENVIRONMENT_APPROVED"] = "true"
	identity, err := ResolveMigrationIdentity(streams)
	if err != nil || !identity.Approved || identity.Environment != "release-docs-migration" {
		t.Fatalf("approved migration identity = %+v, %v", identity, err)
	}
}

func TestFormalReaderCheck__refusesCredentials(t *testing.T) {
	reader := ReaderIO{
		Registry: &RegistryClient{BaseURL: "https://ghcr.io", Username: "push-user"},
		Ledger:   &GitHubLedgerStore{},
	}
	if _, err := reader.FormalReaderCheck("v0.1.0", ControlPlaneRepository+"@sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), Platform{GOOS: "linux", GOARCH: "amd64"}); err == nil || !strings.Contains(err.Error(), "registry credentials") {
		t.Fatalf("registry credential reader = %v", err)
	}
	reader.Registry = &RegistryClient{BaseURL: "https://ghcr.io"}
	reader.Ledger = &GitHubLedgerStore{Token: "ledger-token"}
	if _, err := reader.FormalReaderCheck("v0.1.0", ControlPlaneRepository+"@sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), Platform{GOOS: "linux", GOARCH: "amd64"}); err == nil || !strings.Contains(err.Error(), "ledger token") {
		t.Fatalf("ledger credential reader = %v", err)
	}
}
