package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/windowverification"
)

const (
	windowVerificationComponentUID      = "11111111-1111-1111-1111-111111111111"
	windowVerificationApplicationUID    = "22222222-2222-2222-2222-222222222222"
	windowVerificationServiceAccountUID = "33333333-3333-3333-3333-333333333333"
)

var windowVerificationApplicationGVR = schema.GroupVersionResource{
	Group: api.Group, Version: "v1beta1", Resource: "applications",
}

// windowVerificationFixture seeds one active component, application, origin
// claim, backend workload and pre-created check material.
type windowVerificationFixture struct {
	fakes                *commandFakes
	digest               string
	application          string
	component            *unstructured.Unstructured
	caPEM                []byte
	caKeyPEM             []byte
	servingPEM           []byte
	applicationNamespace string
}

func seedWindowVerification(t *testing.T) *windowVerificationFixture {
	t.Helper()
	digest := "sha256:" + strings.Repeat("a", 64)
	applicationNS := "team"
	component := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1beta1",
		"kind":       "SystemComponent",
		"metadata": map[string]any{
			"name": "kos-filemanager",
			"uid":  windowVerificationComponentUID,
		},
		"spec": map[string]any{
			"package": map[string]any{"digest": digest, "reference": "https://example.test/kos-filemanager-1.0.0.kos"},
		},
		"status": map[string]any{"phase": "Ready"},
	}}
	application := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1beta1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name":      "kos-filemanager",
			"namespace": applicationNS,
			"uid":       windowVerificationApplicationUID,
		},
		"spec": map[string]any{"definitionRef": "kos-filemanager", "namespace": applicationNS},
	}}
	fakes := newCommandFakes(t, runDiscoveryResources(), map[schema.GroupVersionResource]string{
		systemComponentGVR:               "SystemComponentList",
		windowVerificationApplicationGVR: "ApplicationList",
	}, component, application)
	authority, err := windowverification.EnsureAuthority(nil)
	if err != nil {
		t.Fatalf("issue the test authority: %v", err)
	}
	if _, err := fakes.kube.CoreV1().Secrets(install.DefaultNamespace).Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: windowverification.ClientCASecret, Namespace: install.DefaultNamespace},
		Data: map[string][]byte{
			windowverification.ClientCAKey:    authority.CertificatePEM(),
			windowverification.ClientCAKeyKey: authority.KeyPEM(),
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the authority: %v", err)
	}
	serving, err := windowverification.EnsureServing(nil, install.DefaultNamespace)
	if err != nil {
		t.Fatalf("issue the test serving certificate: %v", err)
	}
	if _, err := fakes.kube.CoreV1().Secrets(install.DefaultNamespace).Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: windowverification.ServerSecret, Namespace: install.DefaultNamespace},
		Data: map[string][]byte{
			windowverification.ServerCertKey: serving.CertificatePEM(),
			windowverification.ServerKeyKey:  serving.KeyPEM(),
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the serving certificate: %v", err)
	}
	if _, err := fakes.kube.CoreV1().ConfigMaps(install.DefaultNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: windowverification.BindingsConfigMap, Namespace: install.DefaultNamespace},
		Data:       map[string]string{windowverification.BindingsKey: "[]"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the registration document: %v", err)
	}
	claims, err := json.Marshal(map[string]any{
		"https://filemanager.kos.local": map[string]any{
			"componentUID":  windowVerificationComponentUID,
			"packageDigest": digest,
			"appID":         "kos-filemanager",
			"state":         "active",
			"binding": map[string]any{
				"endpointUID":    "endpoint-uid",
				"applicationUID": windowVerificationApplicationUID,
				"ingressUID":     "ingress-uid",
			},
		},
	})
	if err != nil {
		t.Fatalf("encode the origin claim: %v", err)
	}
	if _, err := fakes.kube.CoreV1().ConfigMaps(install.DefaultNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kosd-app-origins", Namespace: install.DefaultNamespace},
		Data:       map[string]string{"claims.json": string(claims)},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the origin claim: %v", err)
	}
	if _, err := fakes.kube.AppsV1().Deployments(applicationNS).Create(context.Background(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kos-filemanager",
			Namespace: applicationNS,
			Labels:    map[string]string{markers.OwnerUID: windowVerificationApplicationUID},
		},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: "kos-filemanager"}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the backend deployment: %v", err)
	}
	if _, err := fakes.kube.CoreV1().ServiceAccounts(applicationNS).Create(context.Background(), &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kos-filemanager",
			Namespace: applicationNS,
			UID:       types.UID(windowVerificationServiceAccountUID),
			Labels:    map[string]string{markers.OwnerUID: windowVerificationApplicationUID},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed the backend service account: %v", err)
	}
	return &windowVerificationFixture{
		fakes: fakes, digest: digest, application: "kos-filemanager", component: component,
		caPEM: authority.CertificatePEM(), caKeyPEM: authority.KeyPEM(), servingPEM: serving.CertificatePEM(), applicationNamespace: applicationNS,
	}
}

// TestWindowVerification__requiresExactlyFourArgumentsBeforeAnyClient pins the
// command shape: both actions need four positional values and no defaults
// (KOSD-C-131).
func TestWindowVerification__requiresExactlyFourArgumentsBeforeAnyClient(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "no action", args: []string{"window-verification"}, want: "approve or revoke"},
		{name: "unknown action", args: []string{"window-verification", "grant"}, want: "not approve or revoke"},
		{name: "three arguments", args: []string{"window-verification", "approve", "uid", "sha256:aa", "kos-filemanager"}, want: "exactly 4 arguments"},
		{name: "five arguments", args: []string{"window-verification", "approve", "uid", "sha256:aa", "kos-filemanager", "app", "extra"}, want: "exactly 4 arguments"},
		{name: "revoke without arguments", args: []string{"window-verification", "revoke"}, want: "exactly 4 arguments"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			code, _, stderr := runCommand(t, &cli{}, testCase.args...)
			if code != 2 || !strings.Contains(stderr, testCase.want) {
				t.Fatalf("code = %d stderr = %q, want exit 2 naming %q", code, stderr, testCase.want)
			}
		})
	}
}

// TestWindowVerification__approveDeliversIdentityAndRevokeWithdrawsIt pins the
// full lifecycle: approval verifies the four values and the backend identity,
// writes the registration and the dedicated client identity, and revocation
// withdraws the registration and the delivered secret.
func TestWindowVerification__approveDeliversIdentityAndRevokeWithdrawsIt(t *testing.T) {
	fixture := seedWindowVerification(t)
	code, stdout, stderr := runCommand(t, fixture.fakes.command,
		"window-verification", "approve", windowVerificationComponentUID, fixture.digest, fixture.application, windowVerificationApplicationUID)
	if code != 0 {
		t.Fatalf("approve = %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"Approved window verification", "enable:", "certificate:", "verification address:"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("approve output = %q, want %q", stdout, want)
		}
	}
	bindings := readBindings(t, fixture.fakes)
	if len(bindings) != 1 {
		t.Fatalf("bindings = %+v, want one effective approval", bindings)
	}
	binding := bindings[0]
	if !binding.Enabled || binding.SystemComponentUID != windowVerificationComponentUID ||
		binding.PackageDigest != fixture.digest || binding.AppID != fixture.application ||
		binding.ApplicationUID != windowVerificationApplicationUID || binding.ApplicationNamespace != fixture.applicationNamespace ||
		binding.ApplicationName != fixture.application || binding.ServiceAccount != "kos-filemanager" ||
		binding.ServiceAccountUID != windowVerificationServiceAccountUID ||
		binding.EnableID != windowVerificationComponentUID+"/"+windowVerificationApplicationUID ||
		binding.ClientSecret != "kos-filemanager-window-verification" || binding.CertificateSHA256 == "" {
		t.Fatalf("binding = %+v, want the four values, backend identity and certificate fingerprint", binding)
	}
	secret, err := fixture.fakes.kube.CoreV1().Secrets(fixture.applicationNamespace).Get(context.Background(), "kos-filemanager-window-verification", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the client identity: %v", err)
	}
	if secret.Type != corev1.SecretTypeTLS || len(secret.Data[windowverification.ClientCertKey]) == 0 ||
		len(secret.Data[windowverification.ClientKeyKey]) == 0 || string(secret.Data[windowverification.ClientCAKey]) != string(fixture.servingPEM) ||
		string(secret.Data[windowverification.AddressKey]) != windowverification.VerificationAddress(install.DefaultNamespace) {
		t.Fatalf("client secret = %+v, want the dedicated identity, serving certificate and private address", secret.Data)
	}
	if fingerprint := fingerprintOfPEM(t, secret.Data[windowverification.ClientCertKey]); fingerprint != binding.CertificateSHA256 {
		t.Fatalf("client certificate fingerprint = %q, want the registered %q", fingerprint, binding.CertificateSHA256)
	}
	events, err := fixture.fakes.kube.CoreV1().Events(metav1.NamespaceDefault).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(events.Items) == 0 {
		t.Fatalf("events = %v (%v), want the approval audit", events, err)
	}
	approved := false
	for _, event := range events.Items {
		if event.Reason == "WindowVerificationApproved" {
			approved = true
			if event.InvolvedObject.Namespace != "" || event.InvolvedObject.Kind != "SystemComponent" {
				t.Fatalf("approval event involvedObject = %+v, want cluster-scoped SystemComponent", event.InvolvedObject)
			}
			if !strings.Contains(event.Message, binding.EnableID) || !strings.Contains(event.Message, binding.CertificateSHA256) {
				t.Fatalf("approval event message = %q, want the enable and certificate identity", event.Message)
			}
			if strings.Contains(event.Message, "PRIVATE KEY") {
				t.Fatalf("approval event message leaks private material: %q", event.Message)
			}
		}
	}
	if !approved {
		t.Fatalf("events = %+v, want WindowVerificationApproved", events.Items)
	}

	code, stdout, stderr = runCommand(t, fixture.fakes.command,
		"window-verification", "revoke", windowVerificationComponentUID, fixture.digest, fixture.application, windowVerificationApplicationUID)
	if code != 0 {
		t.Fatalf("revoke = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "Revoked window verification") {
		t.Fatalf("revoke output = %q, want the effective revocation", stdout)
	}
	revoked := readBindings(t, fixture.fakes)
	if len(revoked) != 1 || revoked[0].Enabled || revoked[0].CertificateSHA256 != "" {
		t.Fatalf("bindings after revoke = %+v, want the withdrawn entry", revoked)
	}
	if _, err := fixture.fakes.kube.CoreV1().Secrets(fixture.applicationNamespace).Get(context.Background(), "kos-filemanager-window-verification", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("client identity after revoke = %v, want it removed", err)
	}
	events, err = fixture.fakes.kube.CoreV1().Events(metav1.NamespaceDefault).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	revokedEvent := false
	for _, event := range events.Items {
		if event.Reason == "WindowVerificationRevoked" {
			revokedEvent = true
		}
	}
	if !revokedEvent {
		t.Fatalf("events = %+v, want WindowVerificationRevoked", events.Items)
	}
}

// TestWindowVerification__refusesValuesThatDoNotMatchTheLiveActivation pins
// that a mismatch in any of the four values or the backend identity refuses
// approval without writing a registration, identity or audit (KOSD-C-131).
func TestWindowVerification__refusesValuesThatDoNotMatchTheLiveActivation(t *testing.T) {
	cases := []struct {
		name string
		args func(*windowVerificationFixture) []string
		seed func(*testing.T, *windowVerificationFixture)
		want string
	}{
		{
			name: "component uid",
			args: func(f *windowVerificationFixture) []string {
				return []string{"window-verification", "approve", "99999999-9999-9999-9999-999999999999", f.digest, f.application, windowVerificationApplicationUID}
			},
			want: "no system component has UID",
		},
		{
			name: "package digest",
			args: func(f *windowVerificationFixture) []string {
				return []string{"window-verification", "approve", windowVerificationComponentUID, "sha256:" + strings.Repeat("b", 64), f.application, windowVerificationApplicationUID}
			},
			want: "carries package digest",
		},
		{
			name: "malformed package digest",
			args: func(f *windowVerificationFixture) []string {
				return []string{"window-verification", "approve", windowVerificationComponentUID, "md5:abc", f.application, windowVerificationApplicationUID}
			},
			want: "is not sha256",
		},
		{
			name: "app id",
			args: func(f *windowVerificationFixture) []string {
				return []string{"window-verification", "approve", windowVerificationComponentUID, f.digest, "kos-other", windowVerificationApplicationUID}
			},
			want: "no active origin claim",
		},
		{
			name: "application uid",
			args: func(f *windowVerificationFixture) []string {
				return []string{"window-verification", "approve", windowVerificationComponentUID, f.digest, f.application, "44444444-4444-4444-4444-444444444444"}
			},
			want: "no application has UID",
		},
		{
			name: "service account ownership",
			seed: func(t *testing.T, f *windowVerificationFixture) {
				sa, err := f.fakes.kube.CoreV1().ServiceAccounts(f.applicationNamespace).Get(context.Background(), "kos-filemanager", metav1.GetOptions{})
				if err != nil {
					t.Fatalf("read service account: %v", err)
				}
				sa.Labels = map[string]string{markers.OwnerUID: "another-app"}
				if _, err := f.fakes.kube.CoreV1().ServiceAccounts(f.applicationNamespace).Update(context.Background(), sa, metav1.UpdateOptions{}); err != nil {
					t.Fatalf("update service account: %v", err)
				}
			},
			want: "is not owned by application",
		},
		{
			name: "serving certificate",
			seed: func(t *testing.T, f *windowVerificationFixture) {
				if err := f.fakes.kube.CoreV1().Secrets(install.DefaultNamespace).Delete(context.Background(), windowverification.ServerSecret, metav1.DeleteOptions{}); err != nil {
					t.Fatalf("delete serving certificate: %v", err)
				}
			},
			want: "serving certificate",
		},
		{
			name: "backend deployment ownership",
			seed: func(t *testing.T, f *windowVerificationFixture) {
				deployment, err := f.fakes.kube.AppsV1().Deployments(f.applicationNamespace).Get(context.Background(), "kos-filemanager", metav1.GetOptions{})
				if err != nil {
					t.Fatalf("read deployment: %v", err)
				}
				deployment.Labels = map[string]string{markers.OwnerUID: "another-app"}
				if _, err := f.fakes.kube.AppsV1().Deployments(f.applicationNamespace).Update(context.Background(), deployment, metav1.UpdateOptions{}); err != nil {
					t.Fatalf("update deployment: %v", err)
				}
			},
			want: "owns no backend deployment",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := seedWindowVerification(t)
			if testCase.seed != nil {
				testCase.seed(t, fixture)
			}
			baseline := baselineOf(fixture.fakes)
			args := testCase.args
			if args == nil {
				args = func(f *windowVerificationFixture) []string {
					return []string{"window-verification", "approve", windowVerificationComponentUID, f.digest, f.application, windowVerificationApplicationUID}
				}
			}
			code, _, stderr := runCommand(t, fixture.fakes.command, args(fixture)...)
			if code == 0 || !strings.Contains(stderr, testCase.want) {
				t.Fatalf("code = %d stderr = %q, want refusal naming %q", code, stderr, testCase.want)
			}
			baseline.assertNothingWritten(t, fixture.fakes, "window-verification")
		})
	}
}

// readBindings decodes the registration document the control plane reads.
func readBindings(t *testing.T, fakes *commandFakes) []windowverification.Binding {
	t.Helper()
	document, err := fakes.kube.CoreV1().ConfigMaps(install.DefaultNamespace).Get(context.Background(), windowverification.BindingsConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the registration document: %v", err)
	}
	var bindings []windowverification.Binding
	if err := json.Unmarshal([]byte(document.Data[windowverification.BindingsKey]), &bindings); err != nil {
		t.Fatalf("decode the registration document: %v", err)
	}
	if strings.Contains(document.Data[windowverification.BindingsKey], "PRIVATE KEY") {
		t.Fatal("the registration document leaks private material")
	}
	return bindings
}

// fingerprintOfPEM returns the hex SHA-256 of a certificate's DER bytes.
func fingerprintOfPEM(t *testing.T, certPEM []byte) string {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("certificate is not PEM")
	}
	digest := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(digest[:])
}
