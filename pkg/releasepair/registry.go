package releasepair

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// RegistryClient reads and uploads OCI content over the distribution API.
// Reads work anonymously against a public repository; writes use the supplied
// credentials to obtain a bearer token for the repository scope.
type RegistryClient struct {
	BaseURL    string
	HTTPClient *http.Client
	Username   string
	Password   string
}

func (c *RegistryClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *RegistryClient) baseURL() (string, error) {
	parsed, err := url.Parse(c.BaseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("registry base URL %q is invalid", c.BaseURL)
	}
	return strings.TrimRight(c.BaseURL, "/"), nil
}

// SplitRepositoryHost splits <host>/<repository> into its two parts.
func SplitRepositoryHost(reference string) (string, string, error) {
	slash := strings.IndexByte(reference, '/')
	if slash <= 0 || slash == len(reference)-1 {
		return "", "", fmt.Errorf("repository reference %q is not <host>/<repository>", reference)
	}
	return reference[:slash], reference[slash+1:], nil
}

// Repository returns the content reader for one repository on the registry.
func (c *RegistryClient) Repository(repository string) RegistryRepository {
	return RegistryRepository{Client: c, Repository: repository}
}

// RegistryRepository is one repository's ContentRepository view.
type RegistryRepository struct {
	Client     *RegistryClient
	Repository string
}

// ReadManifest reads one digest-addressed manifest with its media type.
func (r RegistryRepository) ReadManifest(reference string) (string, []byte, error) {
	base, err := r.Client.baseURL()
	if err != nil {
		return "", nil, err
	}
	body, headers, status, err := r.Client.request("GET", base+"/v2/"+r.Repository+"/manifests/"+reference, nil, map[string]string{
		"Accept": strings.Join([]string{OCIManifestMediaType, DockerManifestMediaType, OCIIndexMediaType, DockerListMediaType}, ", "),
	})
	if err != nil {
		return "", nil, err
	}
	if status != http.StatusOK {
		return "", nil, fmt.Errorf("read manifest %s/%s: status %d: %s", r.Repository, reference, status, strings.TrimSpace(string(body)))
	}
	mediaType := headers.Get("Content-Type")
	if semicolon := strings.IndexByte(mediaType, ';'); semicolon >= 0 {
		mediaType = mediaType[:semicolon]
	}
	return strings.TrimSpace(mediaType), body, nil
}

// ReadBlob reads one digest-addressed blob.
func (r RegistryRepository) ReadBlob(digest string) ([]byte, error) {
	base, err := r.Client.baseURL()
	if err != nil {
		return nil, err
	}
	body, _, status, err := r.Client.request("GET", base+"/v2/"+r.Repository+"/blobs/"+digest, nil, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("read blob %s/%s: status %d: %s", r.Repository, digest, status, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// PushBlob uploads one blob by digest through a monolithic upload session.
func (c *RegistryClient) PushBlob(repository string, data []byte) (string, error) {
	base, err := c.baseURL()
	if err != nil {
		return "", err
	}
	digest := sha256Digest(data)
	body, headers, status, err := c.request("POST", base+"/v2/"+repository+"/blobs/uploads/", nil, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusAccepted && status != http.StatusCreated {
		return "", fmt.Errorf("start blob upload in %s: status %d: %s", repository, status, strings.TrimSpace(string(body)))
	}
	location := headers.Get("Location")
	if location == "" {
		return "", fmt.Errorf("start blob upload in %s: no Location header", repository)
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	next, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("blob upload location %q: %w", location, err)
	}
	resolved := baseURL.ResolveReference(next)
	query := resolved.Query()
	query.Set("digest", digest)
	resolved.RawQuery = query.Encode()
	body, _, status, err = c.request("PUT", resolved.String(), data, map[string]string{"Content-Type": "application/octet-stream"})
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated && status != http.StatusAccepted {
		return "", fmt.Errorf("upload blob %s to %s: status %d: %s", digest, repository, status, strings.TrimSpace(string(body)))
	}
	return digest, nil
}

// PushManifest uploads one manifest and returns its content digest. The
// reference may be a tag or the manifest digest; candidates use the digest so
// re-uploading cannot move a tag.
func (c *RegistryClient) PushManifest(repository, reference, mediaType string, raw []byte) (string, error) {
	base, err := c.baseURL()
	if err != nil {
		return "", err
	}
	body, headers, status, err := c.request("PUT", base+"/v2/"+repository+"/manifests/"+reference, raw, map[string]string{"Content-Type": mediaType})
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return "", fmt.Errorf("push manifest %s@%s: status %d: %s", repository, reference, status, strings.TrimSpace(string(body)))
	}
	digest := sha256Digest(raw)
	if returned := headers.Get("Docker-Content-Digest"); returned != "" && returned != digest {
		return "", fmt.Errorf("registry reported manifest digest %s, content digest is %s", returned, digest)
	}
	return digest, nil
}

// request performs one registry request, obtaining a bearer token from the
// challenge on a 401 and retrying once.
func (c *RegistryClient) request(method, target string, body []byte, headers map[string]string) ([]byte, http.Header, int, error) {
	responseBody, responseHeaders, status, err := c.send(method, target, body, headers, "")
	if err != nil || status != http.StatusUnauthorized {
		return responseBody, responseHeaders, status, err
	}
	token, err := c.fetchChallengeToken(responseHeaders.Get("WWW-Authenticate"))
	if err != nil {
		return nil, nil, status, err
	}
	return c.send(method, target, body, headers, token)
}

func (c *RegistryClient) send(method, target string, body []byte, headers map[string]string, token string) ([]byte, http.Header, int, error) {
	request, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return nil, nil, 0, err
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		return nil, nil, 0, err
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, response.StatusCode, err
	}
	return responseBody, response.Header, response.StatusCode, nil
}

type bearerChallenge struct {
	realm   string
	service string
	scope   string
}

func (c *RegistryClient) fetchChallengeToken(header string) (string, error) {
	challenge, err := parseBearerChallenge(header)
	if err != nil {
		return "", err
	}
	tokenURL, err := url.Parse(challenge.realm)
	if err != nil {
		return "", fmt.Errorf("registry token realm %q: %w", challenge.realm, err)
	}
	query := tokenURL.Query()
	if challenge.service != "" {
		query.Set("service", challenge.service)
	}
	if challenge.scope != "" {
		query.Set("scope", challenge.scope)
	}
	tokenURL.RawQuery = query.Encode()
	request, err := http.NewRequest("GET", tokenURL.String(), nil)
	if err != nil {
		return "", err
	}
	if c.Username != "" || c.Password != "" {
		request.SetBasicAuth(c.Username, c.Password)
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry token request: status %d: %s", response.StatusCode, strings.TrimSpace(string(raw)))
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", fmt.Errorf("decode registry token response: %w", err)
	}
	token := payload.Token
	if token == "" {
		token = payload.AccessToken
	}
	if token == "" {
		return "", fmt.Errorf("registry token response carried no token")
	}
	return token, nil
}

func parseBearerChallenge(header string) (bearerChallenge, error) {
	trimmed := strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(trimmed), "bearer ") {
		return bearerChallenge{}, fmt.Errorf("registry did not answer a bearer challenge: %q", header)
	}
	challenge := bearerChallenge{}
	rest := strings.TrimSpace(trimmed[len("bearer "):])
	for _, part := range splitChallengeParts(rest) {
		part = strings.TrimSpace(part)
		equals := strings.IndexByte(part, '=')
		if equals <= 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(part[:equals]))
		value := strings.Trim(strings.TrimSpace(part[equals+1:]), `"`)
		switch name {
		case "realm":
			challenge.realm = value
		case "service":
			challenge.service = value
		case "scope":
			challenge.scope = value
		}
	}
	if challenge.realm == "" {
		return bearerChallenge{}, fmt.Errorf("registry bearer challenge carries no realm: %q", header)
	}
	return challenge, nil
}

// splitChallengeParts splits a bearer challenge on commas outside quoted
// values, because a scope like "repository:x:pull,push" itself carries one.
func splitChallengeParts(rest string) []string {
	parts := []string{}
	start := 0
	inQuotes := false
	for index := 0; index < len(rest); index++ {
		switch rest[index] {
		case '"':
			inQuotes = !inQuotes
		case ',':
			if !inQuotes {
				parts = append(parts, rest[start:index])
				start = index + 1
			}
		}
	}
	return append(parts, rest[start:])
}
