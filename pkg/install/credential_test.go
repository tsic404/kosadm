package install

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// TestCredentialStatesCoverTheExpiryBoundary pins the readable degradation a
// stored credential carries (C-14): usable comfortably before expiry, renew-soon
// inside the lead, expired at the deadline.
func TestCredentialStatesCoverTheExpiryBoundary(t *testing.T) {
	expiresAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	credential := Credential{ExpiresAt: expiresAt}
	cases := []struct {
		name    string
		at      time.Time
		want    CredentialState
		notice  bool
		contain string
	}{
		{name: "well before expiry", at: expiresAt.Add(-90 * 24 * time.Hour), want: CredentialUsable},
		{name: "inside the lead", at: expiresAt.Add(-24 * time.Hour), want: CredentialRenewSoon, notice: true, contain: "续期"},
		{name: "at the deadline", at: expiresAt, want: CredentialExpired, notice: true, contain: "过期"},
		{name: "after the deadline", at: expiresAt.Add(time.Hour), want: CredentialExpired, notice: true, contain: "过期"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if state := credential.State(testCase.at); state != testCase.want {
				t.Fatalf("state = %q, want %q", state, testCase.want)
			}
			notice := credential.Notice(testCase.at)
			if testCase.notice && !strings.Contains(notice, testCase.contain) {
				t.Fatalf("notice = %q, want one naming %q", notice, testCase.contain)
			}
			if !testCase.notice && notice != "" {
				t.Fatalf("notice = %q, want none", notice)
			}
		})
	}
	// A credential the installation recorded no expiry for is never reported
	// expired: the cluster gave no deadline to act on.
	if state := (Credential{}).State(expiresAt.Add(100 * 365 * 24 * time.Hour)); state != CredentialUsable {
		t.Fatalf("state without a recorded expiry = %q, want usable", state)
	}
}

// TestManagedClientsRefusesAnExpiredCredential pins the order of the read: the
// recorded deadline decides before any client is built, so an expired credential
// reports why instead of an unauthenticated list from the cluster (C-14).
func TestManagedClientsRefusesAnExpiredCredential(t *testing.T) {
	kube := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: DefaultNamespace},
		Data: map[string][]byte{
			// An address nothing listens on: the case only passes while the
			// deadline is read before the cluster is reached.
			ManagedCredentialKey:       testKubeconfig(t, "https://127.0.0.1:1"),
			ManagedCredentialExpiryKey: []byte(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)),
		},
	})
	_, err := ManagedClients(context.Background(), kube, DefaultNamespace)
	var expired *ExpiryError
	if !errors.As(err, &expired) {
		t.Fatalf("ManagedClients() error = %v, want an expiry error", err)
	}
	if expired.ExpiresAt.IsZero() {
		t.Fatal("the expiry error names no instant")
	}
}

// TestRenewRefusesAClusterOtherThanTheStoredOne pins the pairing rule: a renewal
// may only mint a token from the cluster the credential already points at
// (C-14).
func TestRenewRefusesAClusterOtherThanTheStoredOne(t *testing.T) {
	const stored = "https://managed.test:6443"
	control := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: DefaultNamespace},
		Data:       map[string][]byte{ManagedCredentialKey: testKubeconfig(t, stored)},
	})
	other := &Cluster{
		Config: &rest.Config{Host: "https://other.test:6443"},
		Kube:   fake.NewSimpleClientset(),
	}
	_, err := RenewManagedCredential(context.Background(), control, other, DefaultNamespace)
	var mismatch *CredentialClusterMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("RenewManagedCredential() error = %v, want a cluster mismatch", err)
	}
	if mismatch.Stored != stored || mismatch.Offered != other.Config.Host {
		t.Fatalf("mismatch = %+v, want %q against %q", mismatch, stored, other.Config.Host)
	}
}

// testKubeconfig renders a credential pointing at one server with a token.
func testKubeconfig(t *testing.T, server string) []byte {
	t.Helper()
	const name = "kos-managed"
	encoded, err := clientcmd.Write(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{name: {Server: server}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{name: {Token: "token"}},
		Contexts:       map[string]*clientcmdapi.Context{name: {Cluster: name, AuthInfo: name}},
		CurrentContext: name,
	})
	if err != nil {
		t.Fatalf("render a kubeconfig: %v", err)
	}
	return encoded
}

// TestManagedCredential__storesAnExpiryAndReadsBack pins the round trip the
// control plane depends on: the kubeconfig written into the Secret is read back
// through ManagedClients as a usable credential carrying the recorded deadline.
func TestManagedCredential__storesAnExpiryAndReadsBack(t *testing.T) {
	server := credentialTestManagedAPI(t)
	expiresAt := time.Now().Add(90 * 24 * time.Hour).UTC().Truncate(time.Second)
	controlPlane := fake.NewSimpleClientset()
	ctx := context.Background()
	if _, err := storeCredential(ctx, controlPlane, DefaultNamespace, testKubeconfig(t, server.URL), expiresAt); err != nil {
		t.Fatalf("store the credential: %v", err)
	}
	read, err := ManagedClients(ctx, controlPlane, DefaultNamespace)
	if err != nil {
		t.Fatalf("read the credential back: %v", err)
	}
	if state := read.State(time.Now()); state != CredentialUsable {
		t.Fatalf("state = %q, want %q", state, CredentialUsable)
	}
	if !read.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("expiry = %s, want %s", read.ExpiresAt, expiresAt)
	}
	if !read.ExpiresAt.After(time.Now()) {
		t.Fatalf("expiry %s is not in the future", read.ExpiresAt)
	}
	if read.Cluster == nil || read.Cluster.Config == nil || read.Cluster.Config.Host != server.URL {
		t.Fatalf("credential cluster = %+v, want the address %q", read.Cluster, server.URL)
	}
}

// TestManagedCredential__recordsTheExpiryOnTheCredentialSecret pins where the
// deadline lives: the Secret carries it beside the kubeconfig as an RFC3339
// instant, so a reader needs no other record to degrade with a reason (C-14).
func TestManagedCredential__recordsTheExpiryOnTheCredentialSecret(t *testing.T) {
	expiresAt := time.Now().Add(60 * 24 * time.Hour).UTC().Truncate(time.Second)
	controlPlane := fake.NewSimpleClientset()
	if _, err := storeCredential(context.Background(), controlPlane, DefaultNamespace, testKubeconfig(t, "https://managed.test:6443"), expiresAt); err != nil {
		t.Fatalf("store the credential: %v", err)
	}
	secret, err := controlPlane.CoreV1().Secrets(DefaultNamespace).Get(
		context.Background(), ManagedCredentialSecret, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the credential secret: %v", err)
	}
	raw, found := secret.Data[ManagedCredentialExpiryKey]
	if !found {
		t.Fatalf("the credential secret carries no %s", ManagedCredentialExpiryKey)
	}
	recorded, err := time.Parse(time.RFC3339, string(raw))
	if err != nil {
		t.Fatalf("expiry %q is not RFC3339: %v", raw, err)
	}
	if !recorded.Equal(expiresAt) {
		t.Fatalf("recorded expiry = %s, want %s", recorded, expiresAt)
	}
	if !recorded.After(time.Now()) {
		t.Fatalf("recorded expiry %s is not ahead of now", recorded)
	}
}

// TestManagedCredential__stateAndNoticeFollowTheExpiry pins what an operator
// reads when the deadline passed: ManagedClients refuses with the recorded
// instant, and that credential reports the expiry state and a notice naming it
// (C-14).
func TestManagedCredential__stateAndNoticeFollowTheExpiry(t *testing.T) {
	expiredAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	controlPlane := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: DefaultNamespace},
		Data: map[string][]byte{
			// An address nothing listens on: the read fails on the deadline
			// before it ever reaches the cluster.
			ManagedCredentialKey:       testKubeconfig(t, "https://127.0.0.1:1"),
			ManagedCredentialExpiryKey: []byte(expiredAt.Format(time.RFC3339)),
		},
	})
	_, err := ManagedClients(context.Background(), controlPlane, DefaultNamespace)
	var expired *ExpiryError
	if !errors.As(err, &expired) {
		t.Fatalf("ManagedClients() error = %v, want an expiry error", err)
	}
	credential := Credential{ExpiresAt: expired.ExpiresAt}
	if state := credential.State(time.Now()); state != CredentialExpired {
		t.Fatalf("state = %q, want %q", state, CredentialExpired)
	}
	if notice := credential.Notice(time.Now()); notice == "" {
		t.Fatal("the expired credential carries no notice")
	}
}

// TestRenewManagedCredential__refreshesTheTokenAndKeepsTheAddress pins the
// renewal: it mints a new token, records the new deadline, and leaves the
// managed cluster's address as the credential already named it (C-14, C-54).
func TestRenewManagedCredential__refreshesTheTokenAndKeepsTheAddress(t *testing.T) {
	const stored = "https://managed.test:6443"
	expiresAt := time.Now().Add(120 * 24 * time.Hour).UTC().Truncate(time.Second)
	controlPlane := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: DefaultNamespace},
		Data:       map[string][]byte{ManagedCredentialKey: testKubeconfig(t, stored)},
	})
	managed := &Cluster{
		Config: &rest.Config{Host: stored},
		Kube:   credentialTestTokenIssuer(t, "renewed-token", expiresAt),
	}
	renewed, err := RenewManagedCredential(context.Background(), controlPlane, managed, DefaultNamespace)
	if err != nil {
		t.Fatalf("renew the credential: %v", err)
	}
	if !renewed.Equal(expiresAt) {
		t.Fatalf("renewal returned %s, want %s", renewed, expiresAt)
	}
	secret, err := controlPlane.CoreV1().Secrets(DefaultNamespace).Get(
		context.Background(), ManagedCredentialSecret, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the renewed credential: %v", err)
	}
	recorded, err := time.Parse(time.RFC3339, string(secret.Data[ManagedCredentialExpiryKey]))
	if err != nil {
		t.Fatalf("renewed expiry is not RFC3339: %v", err)
	}
	if !recorded.Equal(expiresAt) {
		t.Fatalf("renewed expiry = %s, want %s", recorded, expiresAt)
	}
	config, err := clientcmd.Load(secret.Data[ManagedCredentialKey])
	if err != nil {
		t.Fatalf("decode the renewed credential: %v", err)
	}
	if server := credentialServer(config); server != stored {
		t.Fatalf("renewed address = %q, want %q", server, stored)
	}
	for name, authInfo := range config.AuthInfos {
		if authInfo.Token != "renewed-token" {
			t.Fatalf("auth info %q token = %q, want the renewed token", name, authInfo.Token)
		}
	}
}

// TestManagedToken__readsTheServiceAccountsToken pins the minted credential:
// the token and the deadline both come from the cluster's answer, because the
// cluster may shorten the lifetime the installation asked for (C-04, C-14).
func TestManagedToken__readsTheServiceAccountsToken(t *testing.T) {
	expiresAt := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	token, issuedAt, err := ManagedToken(context.Background(), credentialTestTokenIssuer(t, "issued-token", expiresAt), DefaultNamespace)
	if err != nil {
		t.Fatalf("mint the token: %v", err)
	}
	if token != "issued-token" {
		t.Fatalf("token = %q, want %q", token, "issued-token")
	}
	if !issuedAt.Equal(expiresAt) {
		t.Fatalf("expiry = %s, want %s", issuedAt, expiresAt)
	}
}

// credentialTestTokenIssuer returns a fake cluster that answers CreateToken
// with one issued token and deadline.
func credentialTestTokenIssuer(t *testing.T, token string, expiresAt time.Time) *fake.Clientset {
	t.Helper()
	kube := fake.NewSimpleClientset()
	kube.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		created, ok := action.(k8stesting.CreateAction)
		if !ok || created.GetSubresource() != "token" {
			return false, nil, nil
		}
		issued := &authv1.TokenRequest{}
		issued.Status.Token = token
		issued.Status.ExpirationTimestamp = metav1.NewTime(expiresAt)
		return true, issued, nil
	})
	return kube
}

// credentialTestManagedAPI serves the object definition list NewCluster reads
// while it builds the managed cluster's clients, so the read-back runs against
// an in-process stub instead of a cluster.
func credentialTestManagedAPI(t *testing.T) *httptest.Server {
	t.Helper()
	const definitions = `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinitionList","metadata":{},"items":[]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/apis/apiextensions.k8s.io/v1/customresourcedefinitions" {
			http.NotFound(w, request)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, definitions)
	}))
	t.Cleanup(server.Close)
	return server
}
