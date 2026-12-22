package previewkeys

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/pkg/instance"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"
)

const testNamespace = "kos-system"

// newClient builds a dynamic fake that knows the core Secret class.
func newClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "SecretList"}, &unstructured.UnstructuredList{})
	listKinds := map[schema.GroupVersionResource]string{secretResource: "SecretList"}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, objects...)
}

// keyFor builds one 32-byte key encoded the way the ring stores it.
func keyFor(fill byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, keyBytes))
}

// timeAt returns a pointer to one instant.
func timeAt(at time.Time) *time.Time { return &at }

// freshRing is the ring a clean installation writes.
func freshRing() ring {
	return ring{
		Active:       "key-a",
		Keys:         map[string]string{"key-a": keyFor(0xa1)},
		Retiring:     map[string]*time.Time{},
		LastRotation: nil,
	}
}

// seedSecret stores one ring document with the given identity and version.
func seedSecret(t *testing.T, value ring, uid, resourceVersion string, labels map[string]any) *unstructured.Unstructured {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode seed ring: %v", err)
	}
	metadata := map[string]any{
		"name":            SecretName,
		"namespace":       testNamespace,
		"uid":             uid,
		"resourceVersion": resourceVersion,
	}
	if labels != nil {
		metadata["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   metadata,
		"type":       "Opaque",
		"data": map[string]any{
			DataKey: base64.StdEncoding.EncodeToString(raw),
		},
	}}
}

// fetch reads the stored Secret.
func fetch(t *testing.T, client *dynamicfake.FakeDynamicClient) *unstructured.Unstructured {
	t.Helper()
	secret, err := client.Resource(secretResource).Namespace(testNamespace).Get(context.Background(), SecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read Secret: %v", err)
	}
	return secret
}

// rawRing decodes the stored keyring.json bytes.
func rawRing(t *testing.T, secret *unstructured.Unstructured) []byte {
	t.Helper()
	encoded, found, err := unstructured.NestedString(secret.Object, "data", DataKey)
	if err != nil || !found {
		t.Fatalf("Secret has no usable %s: found=%t err=%v", DataKey, found, err)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode %s: %v", DataKey, err)
	}
	return raw
}

// parsedRing reads the stored ring through kosd's own parser, so a test proves
// the writer and the reader agree on the document shape (KOSD-C-140).
func parsedRing(t *testing.T, secret *unstructured.Unstructured) instance.PreviewKeyring {
	t.Helper()
	parsed, err := instance.ParsePreviewKeyring(rawRing(t, secret), string(secret.GetUID()), secret.GetResourceVersion())
	if err != nil {
		t.Fatalf("kosd rejects the stored key ring: %v", err)
	}
	return parsed
}

// recordUpdates makes the fake server behave like a conditional-update API:
// each update has to carry the UID and resourceVersion of the object the
// server currently holds, or it is refused with a Conflict before anything is
// stored. Accepted updates advance the resourceVersion, and the returned slice
// records the objects they carried, so a test can inspect both writes of a
// rotation and the version they were conditioned on.
func recordUpdates(client *dynamicfake.FakeDynamicClient) *[]*unstructured.Unstructured {
	seen := make([]*unstructured.Unstructured, 0, 2)
	next := 100
	client.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		update := action.(clienttesting.UpdateAction)
		object := update.GetObject().(*unstructured.Unstructured)
		namespace := object.GetNamespace()
		if namespace == "" {
			namespace = testNamespace
		}
		stored, err := client.Tracker().Get(secretResource, namespace, object.GetName())
		if err != nil {
			return true, nil, err
		}
		current, ok := stored.(*unstructured.Unstructured)
		if !ok {
			return true, nil, fmt.Errorf("stored object has unexpected type %T", stored)
		}
		if object.GetUID() != current.GetUID() {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, object.GetName(),
				fmt.Errorf("update carries UID %q, the server holds %q", object.GetUID(), current.GetUID()))
		}
		if object.GetResourceVersion() == "" || object.GetResourceVersion() != current.GetResourceVersion() {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, object.GetName(),
				fmt.Errorf("update carries resourceVersion %q, the server holds %q", object.GetResourceVersion(), current.GetResourceVersion()))
		}
		next++
		if err := unstructured.SetNestedField(object.Object, strconv.Itoa(next), "metadata", "resourceVersion"); err != nil {
			return true, nil, err
		}
		seen = append(seen, object.DeepCopy())
		// Let the default reactor store the object carrying the new version.
		return false, nil, nil
	})
	return &seen
}

func TestEnsureCreatesACompliantRing(t *testing.T) {
	client := newClient()
	labels := map[string]string{markers.ManagedBy: write.ManagedByValue}

	created, err := Ensure(context.Background(), client, testNamespace, labels)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !created.Created {
		t.Fatal("Ensure reported that it created nothing in an empty cluster")
	}

	secret := fetch(t, client)
	if got := secret.GetName(); got != SecretName {
		t.Fatalf("Secret name = %q, want %q", got, SecretName)
	}
	if got := secret.GetNamespace(); got != testNamespace {
		t.Fatalf("Secret namespace = %q, want %q", got, testNamespace)
	}
	if got := secret.GetLabels()[markers.ManagedBy]; got != write.ManagedByValue {
		t.Fatalf("Secret %s label = %q, want %q", markers.ManagedBy, got, write.ManagedByValue)
	}

	raw := rawRing(t, secret)
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("keyring.json is not an object: %v", err)
	}
	for _, field := range []string{"active", "keys", "retiring", "lastRotation"} {
		if _, ok := document[field]; !ok {
			t.Fatalf("keyring.json misses %q: %s", field, raw)
		}
	}
	if got := string(document["retiring"]); got != "{}" {
		t.Fatalf("fresh retiring = %s, want {}", got)
	}
	if got := string(document["lastRotation"]); got != "null" {
		t.Fatalf("fresh lastRotation = %s, want null", got)
	}

	parsed := parsedRing(t, secret)
	if parsed.Active == "" {
		t.Fatal("active key ID is empty")
	}
	if len(parsed.Keys) != 1 {
		t.Fatalf("fresh ring has %d keys, want 1", len(parsed.Keys))
	}
	if len(parsed.Keys[parsed.Active]) != keyBytes {
		t.Fatalf("active key is %d bytes, want %d", len(parsed.Keys[parsed.Active]), keyBytes)
	}
	if len(parsed.Retiring) != 0 {
		t.Fatalf("fresh retiring = %v, want empty", parsed.Retiring)
	}
	if parsed.LastRotation != nil {
		t.Fatalf("fresh lastRotation = %+v, want nil", parsed.LastRotation)
	}
}

func TestEnsurePreservesAnExistingRing(t *testing.T) {
	existing := freshRing()
	secret := seedSecret(t, existing, "uid-1", "7", map[string]any{markers.ManagedBy: write.ManagedByValue, "custom": "keep"})
	client := newClient(secret)
	before := rawRing(t, fetch(t, client))

	created, err := Ensure(context.Background(), client, testNamespace, nil)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if created.Created {
		t.Fatal("Ensure overwrote an existing key ring")
	}
	after := fetch(t, client)
	if !bytes.Equal(before, rawRing(t, after)) {
		t.Fatalf("ring changed: before=%s after=%s", before, rawRing(t, after))
	}
	if got := after.GetLabels()["custom"]; got != "keep" {
		t.Fatalf("existing label = %q, want keep", got)
	}
	if got := after.GetLabels()[markers.ManagedBy]; got != write.ManagedByValue {
		t.Fatalf("existing %s label = %q, want %q", markers.ManagedBy, got, write.ManagedByValue)
	}
	if got := after.GetResourceVersion(); got != "7" {
		t.Fatalf("existing resourceVersion = %q, want 7", got)
	}
}

func TestEnsureRejectsAnUnownedSecret(t *testing.T) {
	existing := freshRing()
	secret := seedSecret(t, existing, "uid-1", "7", map[string]any{"custom": "keep"})
	client := newClient(secret)
	before := rawRing(t, fetch(t, client))

	created, err := Ensure(context.Background(), client, testNamespace, map[string]string{markers.ManagedBy: write.ManagedByValue})
	if !errors.Is(err, ErrSecretUnowned) {
		t.Fatalf("Ensure error = %v, want ErrSecretUnowned", err)
	}
	if created.Created {
		t.Fatal("Ensure reported creating a Secret over an unowned one")
	}
	after := fetch(t, client)
	if !bytes.Equal(before, rawRing(t, after)) {
		t.Fatalf("Ensure overwrote the unowned ring: before=%s after=%s", before, rawRing(t, after))
	}
	if got := after.GetLabels()["custom"]; got != "keep" {
		t.Fatalf("unowned Secret label = %q, want keep", got)
	}
	if _, stamped := after.GetLabels()[markers.ManagedBy]; stamped {
		t.Fatalf("Ensure adopted the unowned Secret by stamping %s", markers.ManagedBy)
	}
	if got := after.GetResourceVersion(); got != "7" {
		t.Fatalf("unowned Secret resourceVersion = %q, want 7 (no write)", got)
	}
}

func TestEnsureGivesEachInstallationItsOwnRing(t *testing.T) {
	client := newClient()
	if _, err := Ensure(context.Background(), client, "install-a", nil); err != nil {
		t.Fatalf("Ensure install-a: %v", err)
	}
	if _, err := Ensure(context.Background(), client, "install-b", nil); err != nil {
		t.Fatalf("Ensure install-b: %v", err)
	}
	a, err := client.Resource(secretResource).Namespace("install-a").Get(context.Background(), SecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read install-a: %v", err)
	}
	b, err := client.Resource(secretResource).Namespace("install-b").Get(context.Background(), SecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read install-b: %v", err)
	}
	parsedA := parsedRing(t, a)
	parsedB := parsedRing(t, b)
	if parsedA.Active == parsedB.Active {
		t.Fatalf("two installations share the key ID %q", parsedA.Active)
	}
	if bytes.Equal(parsedA.Keys[parsedA.Active], parsedB.Keys[parsedB.Active]) {
		t.Fatal("two installations share the same key material")
	}
	for name, object := range map[string]*unstructured.Unstructured{"install-a": a, "install-b": b} {
		if got := object.GetLabels()[markers.ManagedBy]; got != write.ManagedByValue {
			t.Fatalf("Ensure with no labels left %s without %s=%q: got %q", name, markers.ManagedBy, write.ManagedByValue, got)
		}
	}
}

func TestRotateSwitchesActiveAndRecordsRetirement(t *testing.T) {
	client := newClient(seedSecret(t, freshRing(), "uid-1", "7", map[string]any{"custom": "keep"}))
	updates := recordUpdates(client)
	// The command starts at 10:00:00.500Z and the authoritative read-back that
	// anchors the deadline completes on the second Get at 10:00:01.250Z. The
	// clock advances only at that read-back boundary, so sampling after the
	// switch write but before the read-back still sees the start instant. The
	// expected deadline is a literal on purpose: it distinguishes the read-back
	// instant (10:05:06Z) from the start instant (10:05:05Z), from a time
	// sampled between the write and the read-back (10:05:05Z), from a truncated
	// deadline and from a missing four-second margin.
	start := time.Date(2026, 12, 22, 10, 0, 0, 500_000_000, time.UTC)
	readBack := time.Date(2026, 12, 22, 10, 0, 1, 250_000_000, time.UTC)
	wantDeadline := time.Date(2026, 12, 22, 10, 5, 6, 0, time.UTC)
	reads := 0
	readBackReached := false
	client.PrependReactor("get", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads == 2 {
			// Rotate reads the ring first; the second Get is the authoritative
			// read-back after the switch write.
			readBackReached = true
		}
		return false, nil, nil
	})
	clockCalls := 0
	now := func() time.Time {
		clockCalls++
		if readBackReached {
			return readBack
		}
		return start
	}

	result, err := Rotate(context.Background(), client, testNamespace, "key-a", now)
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if clockCalls == 0 {
		t.Fatal("the retirement deadline was not drawn from the clock")
	}
	if !readBackReached {
		t.Fatal("Rotate never reached the authoritative read-back that advances the clock")
	}
	if result.Previous != "key-a" {
		t.Fatalf("previous = %q, want key-a", result.Previous)
	}
	if result.Active == "" || result.Active == "key-a" {
		t.Fatalf("active = %q, want a new key ID", result.Active)
	}
	if result.SecretUID != "uid-1" {
		t.Fatalf("secret UID = %q, want uid-1", result.SecretUID)
	}
	if !result.RetireAfter.Equal(wantDeadline) {
		t.Fatalf("retireAfter = %s, want %s", result.RetireAfter, wantDeadline)
	}
	if result.RetireAfter.Sub(readBack) < RetireDelay+ClockMargin {
		t.Fatalf("retireAfter - readBack = %s, want at least %s", result.RetireAfter.Sub(readBack), RetireDelay+ClockMargin)
	}
	if result.RetireAfter.Nanosecond() != 0 {
		t.Fatalf("retireAfter = %s, want a whole second", result.RetireAfter)
	}
	if !result.RetireAfter.After(readBack.Add(RetireDelay + ClockMargin)) {
		t.Fatalf("retireAfter = %s was not rounded up after %s", result.RetireAfter, readBack.Add(RetireDelay+ClockMargin))
	}

	if len(*updates) != 2 {
		t.Fatalf("rotation wrote %d updates, want the switch and the retirement record", len(*updates))
	}
	first := parseUpdate(t, (*updates)[0])
	if first.Active != result.Active {
		t.Fatalf("first write active = %q, want %q", first.Active, result.Active)
	}
	if len(first.Keys) != 2 {
		t.Fatalf("first write keys = %d, want 2", len(first.Keys))
	}
	if at, ok := first.Retiring["key-a"]; !ok || at != nil {
		t.Fatalf("first write retiring[key-a] = %v (present=%t), want null", at, ok)
	}
	if first.LastRotation == nil || first.LastRotation.From != "key-a" || first.LastRotation.To != result.Active || first.LastRotation.RetireAfter != nil {
		t.Fatalf("first write lastRotation = %+v, want {from:key-a,to:%s,retireAfter:null}", first.LastRotation, result.Active)
	}

	second := parseUpdate(t, (*updates)[1])
	if second.Retiring["key-a"] == nil || !second.Retiring["key-a"].Equal(wantDeadline) {
		t.Fatalf("second write retiring[key-a] = %v, want %s", second.Retiring["key-a"], wantDeadline)
	}
	if second.LastRotation == nil || second.LastRotation.RetireAfter == nil || !second.LastRotation.RetireAfter.Equal(wantDeadline) {
		t.Fatalf("second write lastRotation = %+v, want retireAfter %s", second.LastRotation, wantDeadline)
	}

	secret := fetch(t, client)
	parsed := parsedRing(t, secret)
	if parsed.Active != result.Active {
		t.Fatalf("stored active = %q, want %q", parsed.Active, result.Active)
	}
	if !bytes.Equal(parsed.Keys["key-a"], bytes.Repeat([]byte{0xa1}, keyBytes)) {
		t.Fatal("the previous key material changed")
	}
	if len(parsed.Keys[result.Active]) != keyBytes {
		t.Fatalf("new key is %d bytes, want %d", len(parsed.Keys[result.Active]), keyBytes)
	}
	if len(parsed.Retiring) != 1 || parsed.Retiring["key-a"] == nil || !parsed.Retiring["key-a"].Equal(wantDeadline) {
		t.Fatalf("stored retiring = %v, want {key-a: %s}", parsed.Retiring, wantDeadline)
	}
	if parsed.LastRotation == nil || parsed.LastRotation.From != "key-a" || parsed.LastRotation.To != result.Active ||
		parsed.LastRotation.RetireAfter == nil || !parsed.LastRotation.RetireAfter.Equal(wantDeadline) {
		t.Fatalf("stored lastRotation = %+v", parsed.LastRotation)
	}
	if got := secret.GetLabels()["custom"]; got != "keep" {
		t.Fatalf("rotation dropped the Secret label: %q", got)
	}
	if result.SecretVersion != secret.GetResourceVersion() {
		t.Fatalf("result version = %q, stored version = %q", result.SecretVersion, secret.GetResourceVersion())
	}
}

func TestRotateBackfillsAnUnfinishedSwitchWithoutSecondKey(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	midSwitch := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": nil},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: nil},
	}
	client := newClient(seedSecret(t, midSwitch, "uid-1", "7", nil))
	updates := recordUpdates(client)
	now := deadline.Add(-(RetireDelay + ClockMargin))

	result, err := Rotate(context.Background(), client, testNamespace, "key-a", func() time.Time { return now })
	if err != nil {
		t.Fatalf("Rotate backfill: %v", err)
	}
	if result.Active != "key-b" || result.Previous != "key-a" {
		t.Fatalf("result = %+v, want active key-b and previous key-a", result)
	}
	if !result.RetireAfter.Equal(deadline) {
		t.Fatalf("retireAfter = %s, want %s", result.RetireAfter, deadline)
	}
	if len(*updates) != 1 {
		t.Fatalf("backfill wrote %d updates, want only the retirement record", len(*updates))
	}
	parsed := parsedRing(t, fetch(t, client))
	if len(parsed.Keys) != 2 {
		t.Fatalf("backfill generated another key: %d keys", len(parsed.Keys))
	}
	if parsed.Active != "key-b" {
		t.Fatalf("backfill changed active to %q", parsed.Active)
	}
	if parsed.Retiring["key-a"] == nil || !parsed.Retiring["key-a"].Equal(deadline) {
		t.Fatalf("retiring[key-a] = %v, want %s", parsed.Retiring["key-a"], deadline)
	}
	if parsed.LastRotation == nil || parsed.LastRotation.RetireAfter == nil || !parsed.LastRotation.RetireAfter.Equal(deadline) {
		t.Fatalf("lastRotation = %+v, want retireAfter %s", parsed.LastRotation, deadline)
	}
}

// TestRotateBackfillRejectsAReadMixedWithALaterRotation pins the read-back
// attribution: if another rotation B->C lands while A->B is being completed,
// the A->B call must not report C as its active key or B->C's deadline as the
// retirement time of A.
func TestRotateBackfillRejectsAReadMixedWithALaterRotation(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 6, 0, time.UTC)
	midSwitch := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": nil},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: nil},
	}
	client := newClient(seedSecret(t, midSwitch, "uid-1", "7", nil))
	interleaved := false
	client.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if interleaved {
			return false, nil, nil
		}
		interleaved = true
		// Another call records A->B's retirement time and then B->C completes
		// within the same rounded second, so both deadlines are identical and
		// only the rotation pair separates them from this A->B completion.
		later := ring{
			Active:       "key-c",
			Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2), "key-c": keyFor(0xc3)},
			Retiring:     map[string]*time.Time{"key-a": timeAt(deadline), "key-b": timeAt(deadline)},
			LastRotation: &rotation{From: "key-b", To: "key-c", RetireAfter: timeAt(deadline)},
		}
		object := seedSecret(t, later, "uid-1", "8", nil)
		if err := client.Tracker().Update(secretResource, object, testNamespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, SecretName,
			errors.New("the ring moved on before this completion landed"))
	})
	readBack := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	result, err := Rotate(context.Background(), client, testNamespace, "key-a", func() time.Time { return readBack })
	if !apierrors.IsConflict(err) {
		t.Fatalf("Rotate error = %v, want a Conflict; result = %+v", err, result)
	}
	if result.Active != "" || result.Previous != "" || !result.RetireAfter.IsZero() {
		t.Fatalf("Rotate reported a mixed rotation result: %+v", result)
	}
	parsed := parsedRing(t, fetch(t, client))
	if parsed.Active != "key-c" || parsed.LastRotation == nil || parsed.LastRotation.From != "key-b" || parsed.LastRotation.To != "key-c" {
		t.Fatalf("the later rotation was disturbed: %+v", parsed)
	}
}

// TestRotateRejectsAReadBackMixedWithALaterRotation pins the attribution on the
// successful-write path too: if B->C completes after A->B records its deadline
// but before A->B's final read-back, A->B must not report C as its active key
// or B->C's deadline as A's retirement time.
func TestRotateRejectsAReadBackMixedWithALaterRotation(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 6, 0, time.UTC)
	midSwitch := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": nil},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: nil},
	}
	client := newClient(seedSecret(t, midSwitch, "uid-1", "7", nil))
	updates := recordUpdates(client)
	reads := 0
	client.PrependReactor("get", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		reads++
		// The first Get is Rotate's initial read. By the time the completion
		// write succeeded and the final read-back runs, another rotation has
		// completed B->C in the same rounded second, giving both rotations the
		// same deadline; only the rotation pair distinguishes them.
		if reads != 2 {
			return false, nil, nil
		}
		later := ring{
			Active:       "key-c",
			Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2), "key-c": keyFor(0xc3)},
			Retiring:     map[string]*time.Time{"key-a": timeAt(deadline), "key-b": timeAt(deadline)},
			LastRotation: &rotation{From: "key-b", To: "key-c", RetireAfter: timeAt(deadline)},
		}
		if err := client.Tracker().Update(secretResource, seedSecret(t, later, "uid-1", "9", nil), testNamespace); err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
	readBack := time.Date(2026, 12, 22, 10, 0, 1, 250_000_000, time.UTC)

	result, err := Rotate(context.Background(), client, testNamespace, "key-a", func() time.Time { return readBack })
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("Rotate error = %v, want ErrConflict; result = %+v", err, result)
	}
	if result.Active != "" || result.Previous != "" || !result.RetireAfter.IsZero() {
		t.Fatalf("Rotate reported a mixed rotation result: %+v", result)
	}
	if len(*updates) != 1 {
		t.Fatalf("the completion wrote %d updates, want 1 before the mixed read-back", len(*updates))
	}
	parsed := parsedRing(t, fetch(t, client))
	if parsed.Active != "key-c" || parsed.LastRotation == nil || parsed.LastRotation.From != "key-b" || parsed.LastRotation.To != "key-c" {
		t.Fatalf("the later rotation was disturbed: %+v", parsed)
	}
}

func TestRotateCompletedRotationIsIdempotent(t *testing.T) {
	recorded := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	completed := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": timeAt(recorded)},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: timeAt(recorded)},
	}
	client := newClient(seedSecret(t, completed, "uid-1", "7", nil))
	updates := recordUpdates(client)

	result, err := Rotate(context.Background(), client, testNamespace, "key-a", func() time.Time {
		return recorded.Add(time.Hour)
	})
	if err != nil {
		t.Fatalf("Rotate replay: %v", err)
	}
	if result.Active != "key-b" || !result.RetireAfter.Equal(recorded) {
		t.Fatalf("result = %+v, want the recorded switch", result)
	}
	if len(*updates) != 0 {
		t.Fatalf("replaying a completed rotation wrote %d updates", len(*updates))
	}
}

func TestRotateReplayingARetiredKeyChangesNothing(t *testing.T) {
	recorded := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	retired := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: timeAt(recorded)},
	}
	client := newClient(seedSecret(t, retired, "uid-1", "7", nil))
	updates := recordUpdates(client)

	result, err := Rotate(context.Background(), client, testNamespace, "key-a", func() time.Time {
		return recorded.Add(time.Hour)
	})
	if err != nil {
		t.Fatalf("Rotate replay after retirement: %v", err)
	}
	if result.Active != "key-b" || result.Previous != "key-a" || !result.RetireAfter.Equal(recorded) {
		t.Fatalf("result = %+v, want the recorded rotation", result)
	}
	if len(*updates) != 0 {
		t.Fatalf("replaying a retired key wrote %d updates", len(*updates))
	}
	parsed := parsedRing(t, fetch(t, client))
	if _, ok := parsed.Keys["key-a"]; ok {
		t.Fatal("replaying a retired key put it back in the ring")
	}
	if _, ok := parsed.Retiring["key-a"]; ok {
		t.Fatal("replaying a retired key left a retiring entry")
	}
}

func TestRotateRejectsUnknownKey(t *testing.T) {
	client := newClient(seedSecret(t, freshRing(), "uid-1", "7", nil))
	updates := recordUpdates(client)

	_, err := Rotate(context.Background(), client, testNamespace, "key-z", time.Now)
	if !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("error = %v, want ErrUnknownKey", err)
	}
	if len(*updates) != 0 {
		t.Fatalf("refused rotation wrote %d updates", len(*updates))
	}
}

func TestRotateRejectsNewRotationWhileSwitchUnfinished(t *testing.T) {
	midSwitch := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": nil},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: nil},
	}
	client := newClient(seedSecret(t, midSwitch, "uid-1", "7", nil))
	updates := recordUpdates(client)

	_, err := Rotate(context.Background(), client, testNamespace, "key-b", time.Now)
	if !errors.Is(err, ErrUnfinishedRotation) {
		t.Fatalf("error = %v, want ErrUnfinishedRotation", err)
	}
	if len(*updates) != 0 {
		t.Fatalf("refused rotation wrote %d updates", len(*updates))
	}
}

func TestRotateReadsBackAfterALostResponse(t *testing.T) {
	client := newClient(seedSecret(t, freshRing(), "uid-1", "7", nil))
	lost := false
	client.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if lost {
			return false, nil, nil
		}
		lost = true
		object := action.(clienttesting.UpdateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		if err := client.Tracker().Update(secretResource, object, testNamespace); err != nil {
			return true, nil, err
		}
		return true, nil, errors.New("connection reset after the server accepted the switch")
	})
	readBack := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	result, err := Rotate(context.Background(), client, testNamespace, "key-a", func() time.Time { return readBack })
	if err != nil {
		t.Fatalf("Rotate after lost response: %v", err)
	}
	if result.Previous != "key-a" || result.Active == "key-a" {
		t.Fatalf("result = %+v", result)
	}
	parsed := parsedRing(t, fetch(t, client))
	if len(parsed.Keys) != 2 {
		t.Fatalf("lost-response recovery produced %d keys, want 2", len(parsed.Keys))
	}
	if parsed.Active != result.Active {
		t.Fatalf("stored active = %q, want %q", parsed.Active, result.Active)
	}
	if parsed.LastRotation == nil || parsed.LastRotation.RetireAfter == nil {
		t.Fatalf("retirement time was not recorded: %+v", parsed.LastRotation)
	}
}

func TestRotateFailsWhenTheSwitchDidNotPersist(t *testing.T) {
	client := newClient(seedSecret(t, freshRing(), "uid-1", "7", nil))
	client.PrependReactor("update", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, SecretName, errors.New("stale version"))
	})

	_, err := Rotate(context.Background(), client, testNamespace, "key-a", time.Now)
	if err == nil {
		t.Fatal("Rotate succeeded although the switch never persisted")
	}
	parsed := parsedRing(t, fetch(t, client))
	if parsed.Active != "key-a" || len(parsed.Keys) != 1 || parsed.LastRotation != nil {
		t.Fatalf("failed rotation changed the ring: %+v", parsed)
	}
}

func TestRotateRejectsAConcurrentVersionChange(t *testing.T) {
	client := newClient(seedSecret(t, freshRing(), "uid-1", "7", nil))
	updates := recordUpdates(client)
	stale := true
	client.PrependReactor("update", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		if !stale {
			return false, nil, nil
		}
		stale = false
		stored, err := client.Tracker().Get(secretResource, testNamespace, SecretName)
		if err != nil {
			return true, nil, err
		}
		bumped := stored.(*unstructured.Unstructured).DeepCopy()
		if err := unstructured.SetNestedField(bumped.Object, "8", "metadata", "resourceVersion"); err != nil {
			return true, nil, err
		}
		if err := client.Tracker().Update(secretResource, bumped, testNamespace); err != nil {
			return true, nil, err
		}
		// Let the request reach the server-side CAS: it carries version 7,
		// while the server now holds version 8, so it must be refused.
		return false, nil, nil
	})

	_, err := Rotate(context.Background(), client, testNamespace, "key-a", time.Now)
	if !apierrors.IsConflict(err) {
		t.Fatalf("Rotate error = %v, want a Conflict", err)
	}
	if len(*updates) != 0 {
		t.Fatalf("a stale switch wrote %d updates, want none", len(*updates))
	}
	parsed := parsedRing(t, fetch(t, client))
	if parsed.Active != "key-a" || len(parsed.Keys) != 1 || parsed.LastRotation != nil {
		t.Fatalf("a stale switch changed the ring: %+v", parsed)
	}
}

// TestRecordUpdatesChecksUIDAndVersion pins the fake server's own CAS check, so
// a test using it cannot pass while an update carries an old version or another
// object's UID. The two cases run as separate subtests so removing either
// guard fails its own assertion instead of stopping at the first.
func TestRecordUpdatesChecksUIDAndVersion(t *testing.T) {
	t.Run("stale version", func(t *testing.T) {
		client := newClient(seedSecret(t, freshRing(), "uid-1", "7", nil))
		updates := recordUpdates(client)
		resource := client.Resource(secretResource).Namespace(testNamespace)

		stale := seedSecret(t, freshRing(), "uid-1", "6", nil)
		if _, err := resource.Update(context.Background(), stale, metav1.UpdateOptions{}); !apierrors.IsConflict(err) {
			t.Fatalf("stale-version update error = %v, want Conflict", err)
		}
		if len(*updates) != 0 {
			t.Fatalf("rejected stale-version updates were stored: %d", len(*updates))
		}
		stored := fetch(t, client)
		if stored.GetResourceVersion() != "7" || string(stored.GetUID()) != "uid-1" {
			t.Fatalf("stored Secret = UID %q version %q, want uid-1/7", stored.GetUID(), stored.GetResourceVersion())
		}
	})
	t.Run("other UID", func(t *testing.T) {
		client := newClient(seedSecret(t, freshRing(), "uid-1", "7", nil))
		updates := recordUpdates(client)
		resource := client.Resource(secretResource).Namespace(testNamespace)

		other := seedSecret(t, freshRing(), "uid-2", "7", nil)
		if _, err := resource.Update(context.Background(), other, metav1.UpdateOptions{}); !apierrors.IsConflict(err) {
			t.Fatalf("same-name other-UID update error = %v, want Conflict", err)
		}
		if len(*updates) != 0 {
			t.Fatalf("rejected other-UID updates were stored: %d", len(*updates))
		}
		stored := fetch(t, client)
		if stored.GetResourceVersion() != "7" || string(stored.GetUID()) != "uid-1" {
			t.Fatalf("stored Secret = UID %q version %q, want uid-1/7", stored.GetUID(), stored.GetResourceVersion())
		}
	})
}

func TestRotateRejectsAMalformedRing(t *testing.T) {
	broken := freshRing()
	broken.Active = "missing-from-keys"
	client := newClient(seedSecret(t, broken, "uid-1", "7", nil))
	updates := recordUpdates(client)

	_, err := Rotate(context.Background(), client, testNamespace, "key-a", time.Now)
	if !errors.Is(err, ErrInvalidRing) {
		t.Fatalf("error = %v, want ErrInvalidRing", err)
	}
	if len(*updates) != 0 {
		t.Fatalf("malformed ring caused %d updates", len(*updates))
	}
}

func TestRetireRejectsActiveNullAndEarly(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	future := now.Add(time.Minute)

	t.Run("active", func(t *testing.T) {
		client := newClient(seedSecret(t, freshRing(), "uid-1", "7", nil))
		_, err := Retire(context.Background(), client, testNamespace, "key-a", func() time.Time { return now })
		if !errors.Is(err, ErrActiveKey) {
			t.Fatalf("error = %v, want ErrActiveKey", err)
		}
	})

	t.Run("null", func(t *testing.T) {
		value := freshRing()
		value.Active = "key-b"
		value.Keys["key-b"] = keyFor(0xb2)
		value.Retiring["key-a"] = nil
		client := newClient(seedSecret(t, value, "uid-1", "7", nil))
		_, err := Retire(context.Background(), client, testNamespace, "key-a", func() time.Time { return now })
		if !errors.Is(err, ErrRetireTimeUnset) {
			t.Fatalf("error = %v, want ErrRetireTimeUnset", err)
		}
	})

	t.Run("early", func(t *testing.T) {
		value := freshRing()
		value.Active = "key-b"
		value.Keys["key-b"] = keyFor(0xb2)
		value.Retiring["key-a"] = timeAt(future)
		client := newClient(seedSecret(t, value, "uid-1", "7", nil))
		updates := recordUpdates(client)
		_, err := Retire(context.Background(), client, testNamespace, "key-a", func() time.Time { return now })
		if !errors.Is(err, ErrRetireTooEarly) {
			t.Fatalf("error = %v, want ErrRetireTooEarly", err)
		}
		if len(*updates) != 0 {
			t.Fatalf("refused retirement wrote %d updates", len(*updates))
		}
	})
}

func TestRetireRemovesAtDeadlineAndIsIdempotent(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	value := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": timeAt(deadline)},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: timeAt(deadline)},
	}
	client := newClient(seedSecret(t, value, "uid-1", "7", nil))
	updates := recordUpdates(client)

	result, err := Retire(context.Background(), client, testNamespace, "key-a", func() time.Time { return deadline })
	if err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if result.Retired != "key-a" || result.Active != "key-b" {
		t.Fatalf("result = %+v", result)
	}
	if len(*updates) != 1 {
		t.Fatalf("retirement wrote %d updates, want 1", len(*updates))
	}
	parsed := parsedRing(t, fetch(t, client))
	if _, ok := parsed.Keys["key-a"]; ok {
		t.Fatal("retired key is still in keys")
	}
	if _, ok := parsed.Retiring["key-a"]; ok {
		t.Fatal("retired key is still in retiring")
	}
	if len(parsed.Keys) != 1 || parsed.Active != "key-b" {
		t.Fatalf("ring after retirement = %+v", parsed)
	}
	if parsed.LastRotation == nil || parsed.LastRotation.From != "key-a" {
		t.Fatalf("retirement rewrote lastRotation: %+v", parsed.LastRotation)
	}

	// Resending the same removed ID is a no-op success.
	again, err := Retire(context.Background(), client, testNamespace, "key-a", func() time.Time { return deadline.Add(time.Hour) })
	if err != nil {
		t.Fatalf("Retire resend: %v", err)
	}
	if again.Retired != "key-a" || again.Active != "key-b" {
		t.Fatalf("resend result = %+v", again)
	}
	if len(*updates) != 1 {
		t.Fatalf("resend wrote %d updates, want no change", len(*updates))
	}

	// An ID that was never in the ring is already absent.
	if _, err := Retire(context.Background(), client, testNamespace, "key-never", func() time.Time { return deadline }); err != nil {
		t.Fatalf("Retire unknown ID: %v", err)
	}
	if len(*updates) != 1 {
		t.Fatalf("unknown ID wrote %d updates, want no change", len(*updates))
	}
}

func TestRetireReadsBackAfterALostResponse(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	value := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": timeAt(deadline)},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: timeAt(deadline)},
	}
	client := newClient(seedSecret(t, value, "uid-1", "7", nil))
	lost := false
	client.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if lost {
			return false, nil, nil
		}
		lost = true
		object := action.(clienttesting.UpdateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		if err := client.Tracker().Update(secretResource, object, testNamespace); err != nil {
			return true, nil, err
		}
		return true, nil, errors.New("connection reset after the server accepted the retirement")
	})

	result, err := Retire(context.Background(), client, testNamespace, "key-a", func() time.Time { return deadline })
	if err != nil {
		t.Fatalf("Retire after lost response: %v", err)
	}
	if result.Retired != "key-a" {
		t.Fatalf("result = %+v", result)
	}
	parsed := parsedRing(t, fetch(t, client))
	if _, ok := parsed.Keys["key-a"]; ok {
		t.Fatal("retired key is still in keys after recovery")
	}
}

func TestRetireRetriesOnConflict(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	value := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": timeAt(deadline)},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: timeAt(deadline)},
	}
	client := newClient(seedSecret(t, value, "uid-1", "7", nil))
	updates := recordUpdates(client)
	conflicts := 0
	retryVersion := ""
	client.PrependReactor("update", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		if conflicts > 0 {
			return false, nil, nil
		}
		conflicts++
		stored, err := client.Tracker().Get(secretResource, testNamespace, SecretName)
		if err != nil {
			return true, nil, err
		}
		bumped := stored.(*unstructured.Unstructured).DeepCopy()
		if err := unstructured.SetNestedField(bumped.Object, "8", "metadata", "resourceVersion"); err != nil {
			return true, nil, err
		}
		if err := client.Tracker().Update(secretResource, bumped, testNamespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, SecretName, errors.New("stale version"))
	})
	client.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if conflicts > 0 {
			retryVersion = action.(clienttesting.UpdateAction).GetObject().(*unstructured.Unstructured).GetResourceVersion()
		}
		return false, nil, nil
	})

	if _, err := Retire(context.Background(), client, testNamespace, "key-a", func() time.Time { return deadline }); err != nil {
		t.Fatalf("Retire after a conflict: %v", err)
	}
	if retryVersion != "8" {
		t.Fatalf("the retry carried resourceVersion %q, want 8 from the re-read", retryVersion)
	}
	if len(*updates) != 1 {
		t.Fatalf("retirement wrote %d updates, want 1 successful retry", len(*updates))
	}
	parsed := parsedRing(t, fetch(t, client))
	if _, ok := parsed.Keys["key-a"]; ok {
		t.Fatal("retired key is still in keys after the conflict retry")
	}
}

// TestRetireRejectsARecreatedSecret pins the UID boundary across retries: a
// same-name Secret recreated with another UID mid-retirement is never written.
func TestRetireRejectsARecreatedSecret(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	value := ring{
		Active:       "key-b",
		Keys:         map[string]string{"key-a": keyFor(0xa1), "key-b": keyFor(0xb2)},
		Retiring:     map[string]*time.Time{"key-a": timeAt(deadline)},
		LastRotation: &rotation{From: "key-a", To: "key-b", RetireAfter: timeAt(deadline)},
	}
	client := newClient(seedSecret(t, value, "uid-1", "7", nil))
	updates := recordUpdates(client)
	first := true
	client.PrependReactor("update", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		if !first {
			return false, nil, nil
		}
		first = false
		recreated := seedSecret(t, value, "uid-2", "8", nil)
		if err := client.Tracker().Update(secretResource, recreated, testNamespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, SecretName,
			errors.New("the Secret was recreated with another UID"))
	})

	_, err := Retire(context.Background(), client, testNamespace, "key-a", func() time.Time { return deadline })
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("Retire error = %v, want ErrConflict", err)
	}
	if len(*updates) != 0 {
		t.Fatalf("retirement wrote %d updates into the recreated Secret, want none", len(*updates))
	}
	stored := fetch(t, client)
	if string(stored.GetUID()) != "uid-2" {
		t.Fatalf("stored UID = %q, want uid-2", stored.GetUID())
	}
	parsed := parsedRing(t, stored)
	if _, ok := parsed.Keys["key-a"]; !ok {
		t.Fatal("retirement removed the key from the recreated Secret")
	}
}

// parseUpdate decodes the ring one update carried.
func parseUpdate(t *testing.T, object *unstructured.Unstructured) ring {
	t.Helper()
	raw := rawRing(t, object)
	parsed, err := parseRing(raw)
	if err != nil {
		t.Fatalf("update carries an invalid ring: %v", err)
	}
	return parsed
}
