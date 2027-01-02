package install

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/tsic404/kosd/pkg/markers"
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

// TestManagedCredential__recordsTheExpiryOnTheCredentialSecret pins C-14's
// record: the expiry the cluster granted sits beside the credential, a repeated
// write replaces the token without minting a second Secret, and an unreadable
// record is treated as absent.
func TestManagedCredential__recordsTheExpiryOnTheCredentialSecret(t *testing.T) {
	const namespace = "kos-system"
	expiresAt := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	kube := fake.NewSimpleClientset()
	created, err := storeCredential(context.Background(), kube, namespace, testKubeconfig(t, "https://managed.test:6443"), expiresAt)
	if err != nil {
		t.Fatalf("store the credential: %v", err)
	}
	if !created.Created {
		t.Fatal("the first write reported an existing credential")
	}
	secret, err := kube.CoreV1().Secrets(namespace).Get(context.Background(), ManagedCredentialSecret, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the credential: %v", err)
	}
	if got := string(secret.Data[ManagedCredentialExpiryKey]); got != expiresAt.Format(time.RFC3339) {
		t.Fatalf("recorded expiry = %q, want %s", got, expiresAt.Format(time.RFC3339))
	}
	if stored := storedExpiry(secret); !stored.Equal(expiresAt) {
		t.Fatalf("stored expiry = %s, want %s", stored, expiresAt)
	}
	if secret.Labels[markersManagedBy()] == "" {
		t.Fatal("the credential Secret carries no attribution label")
	}

	// A repeated write replaces the token in place.
	renewedAt := expiresAt.Add(time.Hour)
	created, err = storeCredential(context.Background(), kube, namespace, testKubeconfig(t, "https://managed.test:6443"), renewedAt)
	if err != nil {
		t.Fatalf("replace the credential: %v", err)
	}
	if created.Created {
		t.Fatal("a repeated write claimed to create the credential")
	}
	secrets, err := kube.CoreV1().Secrets(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(secrets.Items) != 1 {
		t.Fatalf("credentials = %d (%v), want exactly one", len(secrets.Items), err)
	}

	// A record the cluster cannot parse names no deadline to act on.
	secret.Data[ManagedCredentialExpiryKey] = []byte("not-a-timestamp")
	if stored := storedExpiry(secret); !stored.IsZero() {
		t.Fatalf("malformed expiry = %s, want the zero instant", stored)
	}
	delete(secret.Data, ManagedCredentialExpiryKey)
	if stored := storedExpiry(secret); !stored.IsZero() {
		t.Fatalf("missing expiry = %s, want the zero instant", stored)
	}
}

// markersManagedBy names the attribution label the credential carries.
func markersManagedBy() string { return markers.ManagedBy }

// TestManagedCredential__storesReadsAndRenews pins the renewal path: the token
// is minted from the stored cluster, only the token changes, and a cluster that
// does not match the stored address is refused before anything is written.
func TestManagedCredential__storesReadsAndRenews(t *testing.T) {
	const namespace = "kos-system"
	controlPlane := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: namespace},
		Data: map[string][]byte{
			ManagedCredentialKey: testKubeconfig(t, "https://managed.test:6443"),
		},
	})
	managedKube := fake.NewSimpleClientset()
	managedKube.PrependReactor("create", "serviceaccounts", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		return true, &authv1.TokenRequest{Status: authv1.TokenRequestStatus{
			Token:               "renewed-token",
			ExpirationTimestamp: metav1.NewTime(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)),
		}}, nil
	})
	managed := &Cluster{Kube: managedKube, Config: &rest.Config{Host: "https://managed.test:6443"}}
	expiresAt, err := RenewManagedCredential(context.Background(), controlPlane, managed, namespace)
	if err != nil {
		t.Fatalf("renew the credential: %v", err)
	}
	if expiresAt.IsZero() {
		t.Fatal("the renewal reported no expiry")
	}
	secret, err := controlPlane.CoreV1().Secrets(namespace).Get(context.Background(), ManagedCredentialSecret, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the renewed credential: %v", err)
	}
	config, err := clientcmd.Load(secret.Data[ManagedCredentialKey])
	if err != nil {
		t.Fatalf("decode the renewed credential: %v", err)
	}
	server := credentialServer(config)
	if server != "https://managed.test:6443" {
		t.Fatalf("renewed server = %q, want the stored address", server)
	}
	for _, authInfo := range config.AuthInfos {
		if authInfo.Token != "renewed-token" {
			t.Fatalf("renewed token = %q, want the minted one", authInfo.Token)
		}
	}
	if stored := storedExpiry(secret); !stored.Equal(expiresAt) {
		t.Fatalf("recorded expiry = %s, want the renewal's %s", stored, expiresAt)
	}

	// A managed cluster whose address differs from the stored one is refused,
	// because the new token would belong to a cluster the credential does not
	// point at.
	other := &Cluster{Kube: managedKube, Config: &rest.Config{Host: "https://other.test:6443"}}
	if _, err := RenewManagedCredential(context.Background(), controlPlane, other, namespace); err == nil {
		t.Fatal("a renewal from another cluster was accepted")
	}
	_, renewErr := RenewManagedCredential(context.Background(), controlPlane, other, namespace)
	var mismatch *CredentialClusterMismatchError
	if !errors.As(renewErr, &mismatch) {
		t.Fatalf("refusal = %v, want a cluster mismatch", renewErr)
	}

	// A renewal needs both clusters and a credential that carries a kubeconfig.
	if _, err := RenewManagedCredential(context.Background(), nil, managed, namespace); err == nil {
		t.Fatal("a renewal without a control-plane cluster was accepted")
	}
	bare := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: namespace},
	})
	if _, err := RenewManagedCredential(context.Background(), bare, managed, namespace); err == nil {
		t.Fatal("a renewal without a stored kubeconfig was accepted")
	}
}

// TestManagedClients__refusesACredentialItCannotDecode pins the read side: a
// missing key or an undecodable kubeconfig reports why instead of returning a
// half-built client.
func TestManagedClients__refusesACredentialItCannotDecode(t *testing.T) {
	const namespace = "kos-system"
	for name, secret := range map[string]*corev1.Secret{
		"missing key": {ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: namespace}},
		"undecodable": {
			ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: namespace},
			Data:       map[string][]byte{ManagedCredentialKey: []byte("not a kubeconfig")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			kube := fake.NewSimpleClientset(secret.DeepCopy())
			if _, err := ManagedClients(context.Background(), kube, namespace); err == nil {
				t.Fatal("a credential the reader cannot use was accepted")
			}
		})
	}
}

// TestManagedCredential__reportsEachFailureItCannotComplete pins the write and
// renewal errors: each one reports why, and a renewal that cannot mint or store
// the token leaves the stored credential alone.
func TestManagedCredential__reportsEachFailureItCannotComplete(t *testing.T) {
	ctx := context.Background()
	failingStore := fake.NewSimpleClientset()
	failingStore.PrependReactor("create", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("secret store unavailable")
	})
	if _, err := storeCredential(ctx, failingStore, "kos-system", testKubeconfig(t, "https://managed.test:6443"), time.Time{}); err == nil {
		t.Fatal("a refused Secret write was accepted")
	}

	if _, err := RenewManagedCredential(ctx, nil, nil, "kos-system"); err == nil {
		t.Fatal("a renewal without clusters was accepted")
	}
	managed := &Cluster{Kube: fake.NewSimpleClientset(), Config: &rest.Config{Host: "https://managed.test:6443"}}
	if _, err := RenewManagedCredential(ctx, fake.NewSimpleClientset(), managed, "kos-system"); err == nil {
		t.Fatal("a renewal without a stored credential was accepted")
	}
	for name, data := range map[string]map[string][]byte{
		"missing key": nil,
		"undecodable": {ManagedCredentialKey: []byte("not a kubeconfig")},
	} {
		t.Run(name, func(t *testing.T) {
			kube := fake.NewSimpleClientset(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: "kos-system"},
				Data:       data,
			})
			if _, err := RenewManagedCredential(ctx, kube, managed, "kos-system"); err == nil {
				t.Fatal("a credential the renewal cannot use was accepted")
			}
		})
	}

	// A cluster that does not mint a token fails the renewal before the stored
	// credential is replaced.
	stored := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: "kos-system"},
		Data:       map[string][]byte{ManagedCredentialKey: testKubeconfig(t, "https://managed.test:6443")},
	})
	if _, err := RenewManagedCredential(ctx, stored, managed, "kos-system"); err == nil {
		t.Fatal("a renewal without a minted token was accepted")
	}
}

// TestStoreCredential__reportsAReplacementItCannotWrite pins the update half:
// an existing credential whose replacement fails is reported.
func TestStoreCredential__reportsAReplacementItCannotWrite(t *testing.T) {
	kube := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ManagedCredentialSecret, Namespace: "kos-system"},
	})
	kube.PrependReactor("update", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("secret store unavailable")
	})
	if _, err := storeCredential(context.Background(), kube, "kos-system", testKubeconfig(t, "https://managed.test:6443"), time.Time{}); err == nil {
		t.Fatal("a refused replacement was accepted")
	}
}
