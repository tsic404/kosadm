package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/tsic404/kosd/pkg/instance"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosadm/pkg/previewkeys"
)

var previewSecretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// keyBase64 builds one 32-byte key the way the ring stores it.
func keyBase64(fill byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))
}

// previewSecretObject builds the Secret holding one keyring.json document.
func previewSecretObject(t *testing.T, document map[string]any) *unstructured.Unstructured {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("encode the key ring: %v", err)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":            previewkeys.SecretName,
			"namespace":       install.DefaultNamespace,
			"uid":             "uid-1",
			"resourceVersion": "7",
		},
		"type": "Opaque",
		"data": map[string]any{
			previewkeys.DataKey: base64.StdEncoding.EncodeToString(raw),
		},
	}}
}

// freshPreviewDocument is the ring a clean installation writes.
func freshPreviewDocument() map[string]any {
	return map[string]any{
		"active":       "key-a",
		"keys":         map[string]any{"key-a": keyBase64(0xa1)},
		"retiring":     map[string]any{},
		"lastRotation": nil,
	}
}

// rotatedPreviewDocument is a ring whose previous key waits for its deadline.
func rotatedPreviewDocument(deadline time.Time) map[string]any {
	return map[string]any{
		"active": "key-b",
		"keys":   map[string]any{"key-a": keyBase64(0xa1), "key-b": keyBase64(0xb2)},
		"retiring": map[string]any{
			"key-a": deadline.Format(time.RFC3339),
		},
		"lastRotation": map[string]any{
			"from":        "key-a",
			"to":          "key-b",
			"retireAfter": deadline.Format(time.RFC3339),
		},
	}
}

// newPreviewKeysCommand builds the command over a fake cluster holding the
// given objects, with a fixed clock.
func newPreviewKeysCommand(t *testing.T, now time.Time, objects ...runtime.Object) *commandFakes {
	t.Helper()
	fakes := newCommandFakes(t, nil, map[schema.GroupVersionResource]string{previewSecretGVR: "SecretList"}, objects...)
	fakes.command.now = func() time.Time { return now }
	return fakes
}

// storedPreviewRing reads the ring through kosd's own parser.
func storedPreviewRing(t *testing.T, fakes *commandFakes) instance.PreviewKeyring {
	t.Helper()
	secret, err := fakes.dynamic.Resource(previewSecretGVR).Namespace(install.DefaultNamespace).
		Get(context.Background(), previewkeys.SecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the key ring Secret: %v", err)
	}
	encoded, found, err := unstructured.NestedString(secret.Object, "data", previewkeys.DataKey)
	if err != nil || !found {
		t.Fatalf("Secret has no %s: found=%t err=%v", previewkeys.DataKey, found, err)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode %s: %v", previewkeys.DataKey, err)
	}
	parsed, err := instance.ParsePreviewKeyring(raw, string(secret.GetUID()), secret.GetResourceVersion())
	if err != nil {
		t.Fatalf("kosd rejects the stored ring: %v", err)
	}
	return parsed
}

// TestPreviewKeys__rotateReportsOnlyIDsAndRecordsTheRetirement pins the CLI
// contract of KOSD-C-140: the documented argument order works, the output
// names only key IDs, the Secret version and the deadline, and the two writes
// leave a ring kosd accepts.
func TestPreviewKeys__rotateReportsOnlyIDsAndRecordsTheRetirement(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	fakes := newPreviewKeysCommand(t, now, previewSecretObject(t, freshPreviewDocument()))

	code, stdout, stderr := runCommand(t, fakes.command,
		"instance-preview-keys", "rotate", "key-a", "--namespace", install.DefaultNamespace)
	if code != 0 {
		t.Fatalf("rotate = %d, stderr %q", code, stderr)
	}
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		parts := strings.SplitN(line, ": ", 2)
		if len(parts) != 2 {
			t.Fatalf("rotate output line %q is not a field", line)
		}
		fields[parts[0]] = parts[1]
	}
	wantFields := []string{"active", "previous", "secretUID", "secretVersion", "retireAfter"}
	if len(fields) != len(wantFields) {
		t.Fatalf("rotate output fields = %v, want %v", fields, wantFields)
	}
	for _, field := range wantFields {
		if fields[field] == "" {
			t.Fatalf("rotate output misses %q: %s", field, stdout)
		}
	}
	if fields["previous"] != "key-a" {
		t.Fatalf("previous = %q, want key-a", fields["previous"])
	}
	if fields["active"] == "key-a" {
		t.Fatalf("active = %q, want a new key ID", fields["active"])
	}
	if fields["secretUID"] != "uid-1" {
		t.Fatalf("secretUID = %q, want uid-1", fields["secretUID"])
	}
	if fields["retireAfter"] != "2026-12-22T10:05:04Z" {
		t.Fatalf("retireAfter = %q, want 2026-12-22T10:05:04Z", fields["retireAfter"])
	}
	if strings.Contains(stdout, keyBase64(0xa1)) {
		t.Fatal("rotate printed the previous key material")
	}
	parsed := storedPreviewRing(t, fakes)
	if strings.Contains(stdout, base64.StdEncoding.EncodeToString(parsed.Keys[parsed.Active])) {
		t.Fatal("rotate printed the new key material")
	}
	if parsed.Active != fields["active"] || len(parsed.Keys) != 2 {
		t.Fatalf("stored ring = %+v, want active %q with two keys", parsed, fields["active"])
	}
	if parsed.Retiring["key-a"] == nil || parsed.Retiring["key-a"].Format(time.RFC3339) != fields["retireAfter"] {
		t.Fatalf("stored retiring = %v, want key-a at %s", parsed.Retiring, fields["retireAfter"])
	}
}

// TestPreviewKeys__acceptsALeadingDashKeyID pins the CLI boundary: generated
// IDs can start with '-', so a '--' separator must let the ID reach the rotate
// and retire handlers unchanged while unknown flags and extra arguments still
// exit 2.
func TestPreviewKeys__acceptsALeadingDashKeyID(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	leadingDashRing := map[string]any{
		"active":       "-key-a",
		"keys":         map[string]any{"-key-a": keyBase64(0xa1)},
		"retiring":     map[string]any{},
		"lastRotation": nil,
	}

	t.Run("rotate with default namespace", func(t *testing.T) {
		fakes := newPreviewKeysCommand(t, now, previewSecretObject(t, leadingDashRing))
		code, stdout, stderr := runCommand(t, fakes.command,
			"instance-preview-keys", "rotate", "--", "-key-a")
		if code != 0 {
			t.Fatalf("rotate leading-dash ID = %d, stderr %q", code, stderr)
		}
		if !strings.Contains(stdout, "previous: -key-a\n") {
			t.Fatalf("rotate output = %q, want previous -key-a", stdout)
		}
		parsed := storedPreviewRing(t, fakes)
		if parsed.Active == "-key-a" || parsed.Retiring["-key-a"] == nil {
			t.Fatalf("stored ring = %+v, want a new active key and -key-a retiring", parsed)
		}
	})

	t.Run("rotate with explicit namespace", func(t *testing.T) {
		fakes := newPreviewKeysCommand(t, now, previewSecretObject(t, leadingDashRing))
		code, stdout, stderr := runCommand(t, fakes.command,
			"instance-preview-keys", "rotate", "--namespace", install.DefaultNamespace, "--", "-key-a")
		if code != 0 {
			t.Fatalf("rotate leading-dash ID = %d, stderr %q", code, stderr)
		}
		if !strings.Contains(stdout, "previous: -key-a\n") {
			t.Fatalf("rotate output = %q, want previous -key-a", stdout)
		}
	})

	t.Run("retire", func(t *testing.T) {
		deadline := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
		document := map[string]any{
			"active": "key-b",
			"keys":   map[string]any{"-key-a": keyBase64(0xa1), "key-b": keyBase64(0xb2)},
			"retiring": map[string]any{
				"-key-a": deadline.Format(time.RFC3339),
			},
			"lastRotation": map[string]any{
				"from": "-key-a", "to": "key-b", "retireAfter": deadline.Format(time.RFC3339),
			},
		}
		fakes := newPreviewKeysCommand(t, deadline, previewSecretObject(t, document))
		code, stdout, stderr := runCommand(t, fakes.command,
			"instance-preview-keys", "retire", "--namespace", install.DefaultNamespace, "--", "-key-a")
		if code != 0 {
			t.Fatalf("retire leading-dash ID = %d, stderr %q", code, stderr)
		}
		if !strings.Contains(stdout, "retired: -key-a\n") {
			t.Fatalf("retire output = %q, want retired -key-a", stdout)
		}
		if _, ok := storedPreviewRing(t, fakes).Keys["-key-a"]; ok {
			t.Fatal("retire kept the leading-dash key")
		}
	})

	t.Run("unknown flag", func(t *testing.T) {
		command := &cli{}
		code, _, stderr := runCommand(t, command,
			"instance-preview-keys", "rotate", "--frobnicate", "key-a")
		if code != 2 || !strings.Contains(stderr, "flag provided but not defined") {
			t.Fatalf("unknown flag = %d, %q; want exit 2 naming the flag", code, stderr)
		}
	})

	t.Run("extra argument after separator", func(t *testing.T) {
		command := &cli{}
		code, _, stderr := runCommand(t, command,
			"instance-preview-keys", "rotate", "--", "-key-a", "key-b")
		if code != 2 || !strings.Contains(stderr, "needs exactly one key ID") {
			t.Fatalf("extra argument = %d, %q; want exit 2 naming the key ID count", code, stderr)
		}
	})
}

// TestPreviewKeys__rotateBackfillsAnUnfinishedSwitch pins the resend rule: the
// previous ID completes the missing retirement record without a second key.
func TestPreviewKeys__rotateBackfillsAnUnfinishedSwitch(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	document := map[string]any{
		"active": "key-b",
		"keys":   map[string]any{"key-a": keyBase64(0xa1), "key-b": keyBase64(0xb2)},
		"retiring": map[string]any{
			"key-a": nil,
		},
		"lastRotation": map[string]any{
			"from": "key-a", "to": "key-b", "retireAfter": nil,
		},
	}
	fakes := newPreviewKeysCommand(t, now, previewSecretObject(t, document))

	code, stdout, stderr := runCommand(t, fakes.command,
		"instance-preview-keys", "rotate", "key-a", "--namespace", install.DefaultNamespace)
	if code != 0 {
		t.Fatalf("rotate backfill = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "active: key-b\n") || !strings.Contains(stdout, "previous: key-a\n") {
		t.Fatalf("backfill output = %q, want active key-b and previous key-a", stdout)
	}
	parsed := storedPreviewRing(t, fakes)
	if len(parsed.Keys) != 2 || parsed.Active != "key-b" {
		t.Fatalf("backfill changed the keys: %+v", parsed)
	}
	if parsed.Retiring["key-a"] == nil {
		t.Fatal("backfill did not record the retirement time")
	}
}

// TestPreviewKeys__retireRefusesBeforeTheDeadline pins the refusal: a key may
// not be removed before the recorded earliest retirement time.
func TestPreviewKeys__retireRefusesBeforeTheDeadline(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	fakes := newPreviewKeysCommand(t, deadline.Add(-time.Second), previewSecretObject(t, rotatedPreviewDocument(deadline)))
	baseline := baselineOf(fakes)

	code, _, stderr := runCommand(t, fakes.command,
		"instance-preview-keys", "retire", "key-a", "--namespace", install.DefaultNamespace)
	if code != 1 || !strings.Contains(stderr, "earliest retirement time has not been reached") {
		t.Fatalf("retire before deadline = %d, %q; want the refusal", code, stderr)
	}
	baseline.assertNothingWritten(t, fakes, "retire before the deadline")
	if _, ok := storedPreviewRing(t, fakes).Keys["key-a"]; !ok {
		t.Fatal("a refused retirement removed the key")
	}
}

// TestPreviewKeys__retireRemovesTheKeyAtTheDeadline pins the success and resend
// rules: at the deadline the key is removed, and resending the same ID changes
// nothing.
func TestPreviewKeys__retireRemovesTheKeyAtTheDeadline(t *testing.T) {
	deadline := time.Date(2026, 12, 22, 10, 5, 4, 0, time.UTC)
	fakes := newPreviewKeysCommand(t, deadline, previewSecretObject(t, rotatedPreviewDocument(deadline)))

	code, stdout, stderr := runCommand(t, fakes.command,
		"instance-preview-keys", "retire", "key-a", "--namespace", install.DefaultNamespace)
	if code != 0 {
		t.Fatalf("retire = %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"retired: key-a\n", "active: key-b\n", "secretUID: uid-1\n", "secretVersion: "} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("retire output = %q, want %q", stdout, want)
		}
	}
	if strings.Contains(stdout, keyBase64(0xb2)) {
		t.Fatal("retire printed key material")
	}
	parsed := storedPreviewRing(t, fakes)
	if _, ok := parsed.Keys["key-a"]; ok {
		t.Fatal("retired key is still in the ring")
	}
	if len(parsed.Keys) != 1 || parsed.Active != "key-b" {
		t.Fatalf("ring after retirement = %+v", parsed)
	}

	baseline := baselineOf(fakes)
	code, _, stderr = runCommand(t, fakes.command,
		"instance-preview-keys", "retire", "key-a", "--namespace", install.DefaultNamespace)
	if code != 0 {
		t.Fatalf("resend retire = %d, stderr %q", code, stderr)
	}
	baseline.assertNothingWritten(t, fakes, "resending a removed key")
}

// TestPreviewKeys__refusesActiveKeyAndMissingSecret pins the remaining
// refusals the command reports without writing.
func TestPreviewKeys__refusesActiveKeyAndMissingSecret(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	t.Run("active key", func(t *testing.T) {
		fakes := newPreviewKeysCommand(t, now, previewSecretObject(t, freshPreviewDocument()))
		baseline := baselineOf(fakes)
		code, _, stderr := runCommand(t, fakes.command,
			"instance-preview-keys", "retire", "key-a", "--namespace", install.DefaultNamespace)
		if code != 1 || !strings.Contains(stderr, "active key cannot be retired") {
			t.Fatalf("retire active = %d, %q; want the refusal", code, stderr)
		}
		baseline.assertNothingWritten(t, fakes, "retiring the active key")
	})

	t.Run("missing Secret", func(t *testing.T) {
		fakes := newPreviewKeysCommand(t, now)
		code, _, stderr := runCommand(t, fakes.command,
			"instance-preview-keys", "rotate", "key-a", "--namespace", install.DefaultNamespace)
		if code != 1 || !strings.Contains(stderr, "key ring Secret does not exist") {
			t.Fatalf("rotate without Secret = %d, %q; want the missing-Secret refusal", code, stderr)
		}
	})

	t.Run("unknown key", func(t *testing.T) {
		fakes := newPreviewKeysCommand(t, now, previewSecretObject(t, freshPreviewDocument()))
		baseline := baselineOf(fakes)
		code, _, stderr := runCommand(t, fakes.command,
			"instance-preview-keys", "rotate", "key-z", "--namespace", install.DefaultNamespace)
		if code != 1 || !strings.Contains(stderr, "matches neither the active key nor the latest rotation") {
			t.Fatalf("rotate unknown = %d, %q; want the unknown-key refusal", code, stderr)
		}
		baseline.assertNothingWritten(t, fakes, "rotating an unknown key")
	})
}

// TestPreviewKeys__usageErrorsExitTwo pins the command surface: missing and
// unknown actions and missing key IDs are usage errors before any client call.
func TestPreviewKeys__usageErrorsExitTwo(t *testing.T) {
	command := &cli{}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no action", []string{"instance-preview-keys"}, "needs an action"},
		{"unknown action", []string{"instance-preview-keys", "frobnicate"}, "unknown instance-preview-keys action"},
		{"rotate without id", []string{"instance-preview-keys", "rotate"}, "needs exactly one key ID"},
		{"retire with extra argument", []string{"instance-preview-keys", "retire", "key-a", "key-b"}, "needs exactly one key ID"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			code, _, stderr := runCommand(t, command, testCase.args...)
			if code != 2 || !strings.Contains(stderr, testCase.want) {
				t.Fatalf("%v = %d, %q; want exit 2 naming %q", testCase.args, code, stderr, testCase.want)
			}
		})
	}

	code, stdout, _ := runCommand(t, command, "instance-preview-keys", "help")
	if code != 0 || !strings.Contains(stdout, "Usage:") {
		t.Fatalf("help = %d, %q; want the key-ring usage", code, stdout)
	}
}
