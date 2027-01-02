// Package previewkeys owns the instance preview key ring the installation
// provisions in the control-plane namespace (KOSD-C-140).
package previewkeys

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/instance"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"
)

// The installation-owned Secret and the key inside it (KOSD-C-140).
const (
	// SecretName is the dedicated Secret every installation provisions in the
	// control-plane namespace.
	SecretName = instance.PreviewKeysSecretName
	// DataKey is the Secret entry that carries the JSON key ring.
	DataKey = instance.PreviewKeysDataKey
	// RetireDelay is the minimum time a rotated-out key stays usable.
	RetireDelay = 5 * time.Minute
	// ClockMargin is the extra allowance for clock skew between the install
	// side and the control-plane replicas.
	ClockMargin = 4 * time.Second
	// keyBytes is the fixed HMAC key length the ring carries.
	keyBytes = 32
	// keyIDBytes is the entropy of one generated key ID.
	keyIDBytes = 16
)

// Errors that separate the refusal causes the CLI and the tests distinguish.
var (
	// ErrSecretMissing reports that the installation's preview key Secret does
	// not exist.
	ErrSecretMissing = errors.New("preview keys: the key ring Secret does not exist")
	// ErrInvalidRing reports a Secret whose keyring.json cannot be used.
	ErrInvalidRing = errors.New("preview keys: the key ring is invalid")
	// ErrUnknownKey reports an ID that is neither the active key nor the
	// previous key of the latest rotation.
	ErrUnknownKey = errors.New("preview keys: the key ID matches neither the active key nor the latest rotation")
	// ErrUnfinishedRotation reports a switch whose retirement time has not
	// been recorded yet; it must be completed before a new rotation starts.
	ErrUnfinishedRotation = errors.New("preview keys: the previous rotation has not recorded its retirement time")
	// ErrActiveKey reports an attempt to retire the active key.
	ErrActiveKey = errors.New("preview keys: the active key cannot be retired")
	// ErrRetireTimeUnset reports a key whose earliest retirement time is null.
	ErrRetireTimeUnset = errors.New("preview keys: the key has no earliest retirement time")
	// ErrRetireTooEarly reports a retire request before the recorded time.
	ErrRetireTooEarly = errors.New("preview keys: the earliest retirement time has not been reached")
	// ErrConflict reports that a conditional write lost the version race and
	// the authoritative read-back did not show the write landing.
	ErrConflict = errors.New("preview keys: the key ring changed concurrently")
	// ErrSecretUnowned reports an existing Secret with the preview ring's name
	// that this installation did not create; it is never adopted or overwritten.
	ErrSecretUnowned = errors.New("preview keys: the existing Secret is not managed by this installation")
)

// secretResource is the core Secret resource every read and write addresses.
var secretResource = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// rotation records the most recent switch in the ring (KOSD-C-140).
type rotation struct {
	From        string     `json:"from"`
	To          string     `json:"to"`
	RetireAfter *time.Time `json:"retireAfter"`
}

// ring is the keyring.json document of one installation (KOSD-C-140). The
// fields are always written, including an empty retiring map and a null
// lastRotation, because the reader requires all four keys.
type ring struct {
	Active       string                `json:"active"`
	Keys         map[string]string     `json:"keys"`
	Retiring     map[string]*time.Time `json:"retiring"`
	LastRotation *rotation             `json:"lastRotation"`
}

// RotateResult is what a successful rotation reports: only key IDs, the
// Secret's identity and the retirement deadline, never key material.
type RotateResult struct {
	// Active is the new active key ID.
	Active string
	// Previous is the key ID that was active before the rotation.
	Previous string
	// SecretUID is the UID of the Secret the read-back observed.
	SecretUID string
	// SecretVersion is the resourceVersion of the Secret the read-back observed.
	SecretVersion string
	// RetireAfter is the earliest moment the previous key may be retired.
	RetireAfter time.Time
}

// RetireResult is what a successful retirement reports.
type RetireResult struct {
	// Retired is the key ID that is no longer in the ring.
	Retired string
	// Active is the key ID the ring signs with.
	Active string
	// SecretUID is the UID of the Secret the read-back observed.
	SecretUID string
	// SecretVersion is the resourceVersion of the Secret the read-back observed.
	SecretVersion string
}

// EnsureResult reports what provisioning the key ring did.
type EnsureResult struct {
	// Created is true when this call created the Secret.
	Created bool
	// UID is the UID the create response carried for the Secret this call
	// created. It is empty when the ring already existed or the server answered
	// the create without a UID.
	UID string
	// Uncertain is true when the create failed without an AlreadyExists answer,
	// so the server may still have stored the Secret. A caller that keeps a
	// creation ledger must keep its intent and treat the object as possibly
	// present; only a confirmed absence lets it drop the intent.
	Uncertain bool
}

// Ensure creates the installation's preview key Secret when it is absent and
// leaves an existing one untouched, so a re-run, an upgrade or a replica
// change keeps the ring (KOSD-C-140). Only a Secret carrying the installation's
// managed-by marker counts as existing: a same-name Secret someone else wrote
// is a conflict, never taken over. It reports whether it created the Secret.
func Ensure(ctx context.Context, client dynamic.Interface, namespace string, labels map[string]string) (EnsureResult, error) {
	if client == nil {
		return EnsureResult{}, errors.New("preview keys: provisioning needs a cluster client")
	}
	namespace = namespaceOrDefault(namespace)
	document, err := newRingDocument()
	if err != nil {
		return EnsureResult{}, err
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return EnsureResult{}, fmt.Errorf("preview keys: encode the initial key ring: %w", err)
	}
	// The installation owns the ring it creates, so a caller that passes no
	// labels still leaves a Secret uninstall and re-runs can attribute to it.
	stamped := make(map[string]any, len(labels)+1)
	for key, value := range labels {
		stamped[key] = value
	}
	stamped[markers.ManagedBy] = write.ManagedByValue
	metadata := map[string]any{
		"name":      SecretName,
		"namespace": namespace,
		"labels":    stamped,
	}
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   metadata,
		"type":       "Opaque",
		"data": map[string]any{
			DataKey: base64.StdEncoding.EncodeToString(raw),
		},
	}}
	resource := client.Resource(secretResource).Namespace(namespace)
	for attempt := 0; attempt < 2; attempt++ {
		created, err := resource.Create(ctx, object, metav1.CreateOptions{FieldManager: "kosadm"})
		switch {
		case err == nil:
			uid := ""
			if created != nil {
				uid = string(created.GetUID())
			}
			return EnsureResult{Created: true, UID: uid}, nil
		case !apierrors.IsAlreadyExists(err):
			return EnsureResult{Uncertain: createOutcomeUncertain(err)}, fmt.Errorf("preview keys: create the key ring Secret: %w", err)
		}
		existing, readErr := resource.Get(ctx, SecretName, metav1.GetOptions{})
		if apierrors.IsNotFound(readErr) {
			// The object vanished between the refused create and the read; try
			// once more rather than leaving the installation without a ring.
			continue
		}
		if readErr != nil {
			return EnsureResult{}, fmt.Errorf("preview keys: read the existing Secret: %w", readErr)
		}
		if existing.GetLabels()[markers.ManagedBy] != write.ManagedByValue {
			return EnsureResult{}, fmt.Errorf("%w: Secret %s/%s lacks the %q=%q marker",
				ErrSecretUnowned, namespace, SecretName, markers.ManagedBy, write.ManagedByValue)
		}
		return EnsureResult{}, nil
	}
	return EnsureResult{}, fmt.Errorf("%w: Secret %s/%s kept reappearing while provisioning", ErrConflict, namespace, SecretName)
}

// createOutcomeUncertain reports whether a failed create may still have stored
// the Secret. An HTTP answer the server produced is a definitive refusal
// unless it is a server-side failure or a timeout; anything else (a dropped
// connection, an unanswered request) leaves the outcome unknown.
func createOutcomeUncertain(err error) bool {
	if err == nil || apierrors.IsAlreadyExists(err) {
		return false
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return true
	}
	code := status.Status().Code
	return code >= 500 || code == 408
}

// Rotate switches the active key to a newly generated one, moves the previous
// active ID into retiring and records the earliest retirement time after an
// authoritative read-back (KOSD-C-140).
//
// Resending the previous ID while the switch is persisted but its retirement
// time is still null completes that switch without generating a second key.
func Rotate(ctx context.Context, client dynamic.Interface, namespace, activeID string, now func() time.Time) (RotateResult, error) {
	if client == nil {
		return RotateResult{}, errors.New("preview keys: rotation needs a cluster client")
	}
	namespace = namespaceOrDefault(namespace)
	if strings.TrimSpace(activeID) == "" {
		return RotateResult{}, fmt.Errorf("%w: the active key ID is empty", ErrUnknownKey)
	}
	clock := clockOrDefault(now)

	current, secret, err := readRing(ctx, client, namespace)
	if err != nil {
		return RotateResult{}, err
	}
	uid := string(secret.GetUID())

	if unfinishedRotation(current) {
		if activeID != current.LastRotation.From {
			return RotateResult{}, fmt.Errorf("%w: finish rotation %s -> %s by passing %q before starting another",
				ErrUnfinishedRotation, current.LastRotation.From, current.LastRotation.To, current.LastRotation.From)
		}
		return completeRotation(ctx, client, namespace, uid, current, secret, activeID, current.Active, clock)
	}

	if activeID == current.Active {
		return startRotation(ctx, client, namespace, uid, current, secret, activeID, clock)
	}

	if current.LastRotation != nil && activeID == current.LastRotation.From && current.LastRotation.To == current.Active {
		if current.LastRotation.RetireAfter != nil {
			if _, inRing := current.Keys[activeID]; !inRing {
				// The previous key was already retired, so replaying the
				// rotation that retired it changes nothing.
				return resultFromRead(current, uid, secret.GetResourceVersion(), activeID, current.LastRotation.RetireAfter.UTC()), nil
			}
			deadline, ok := recordedRotationDeadline(current, activeID, current.Active)
			if !ok {
				return RotateResult{}, fmt.Errorf("%w: %q is in the ring without a retirement record matching the latest rotation", ErrInvalidRing, activeID)
			}
			return resultFromRead(current, uid, secret.GetResourceVersion(), activeID, deadline), nil
		}
		return completeRotation(ctx, client, namespace, uid, current, secret, activeID, current.Active, clock)
	}

	return RotateResult{}, fmt.Errorf("%w: %q is neither the active key %q nor the previous key of the latest rotation",
		ErrUnknownKey, activeID, current.Active)
}

// Retire removes one old key from the ring once its earliest retirement time
// has arrived (KOSD-C-140). Success is decided by the authoritative read-back
// showing the ID absent, so resending an already removed ID changes nothing.
func Retire(ctx context.Context, client dynamic.Interface, namespace, keyID string, now func() time.Time) (RetireResult, error) {
	if client == nil {
		return RetireResult{}, errors.New("preview keys: retirement needs a cluster client")
	}
	namespace = namespaceOrDefault(namespace)
	if strings.TrimSpace(keyID) == "" {
		return RetireResult{}, fmt.Errorf("%w: the key ID is empty", ErrUnknownKey)
	}
	clock := clockOrDefault(now)

	var originalUID string
	var lastConflict error
	for attempt := 0; attempt < 3; attempt++ {
		current, secret, err := readRing(ctx, client, namespace)
		if err != nil {
			return RetireResult{}, err
		}
		uid := string(secret.GetUID())
		if attempt == 0 {
			originalUID = uid
		} else if uid != originalUID {
			// A same-name Secret with another UID is a different object; never
			// retire a key from a ring this call did not read first.
			return RetireResult{}, fmt.Errorf("%w: the Secret UID changed during retirement", ErrConflict)
		}
		if keyID == current.Active {
			return RetireResult{}, fmt.Errorf("%w: %q is the active key", ErrActiveKey, keyID)
		}
		retireAt, retiring := current.Retiring[keyID]
		if !retiring {
			if _, inRing := current.Keys[keyID]; !inRing {
				return RetireResult{Retired: keyID, Active: current.Active, SecretUID: uid, SecretVersion: secret.GetResourceVersion()}, nil
			}
			return RetireResult{}, fmt.Errorf("%w: %q is in the ring but not in retiring", ErrRetireTimeUnset, keyID)
		}
		if retireAt == nil {
			return RetireResult{}, fmt.Errorf("%w: %q waits for the installation to confirm its switch", ErrRetireTimeUnset, keyID)
		}
		if clock().Before(*retireAt) {
			return RetireResult{}, fmt.Errorf("%w: %q may not be retired before %s",
				ErrRetireTooEarly, keyID, retireAt.UTC().Format(time.RFC3339))
		}
		next := current.clone()
		delete(next.Keys, keyID)
		delete(next.Retiring, keyID)
		if err := writeRing(ctx, client, namespace, uid, secret, next); err != nil {
			if apierrors.IsConflict(err) {
				lastConflict = err
				continue
			}
			// The write outcome is unknown: read back before reporting failure.
			confirmed, confirmSecret, readErr := readRing(ctx, client, namespace)
			if readErr == nil && string(confirmSecret.GetUID()) == uid {
				if _, stillThere := confirmed.Keys[keyID]; !stillThere {
					if _, stillRetiring := confirmed.Retiring[keyID]; !stillRetiring {
						return RetireResult{Retired: keyID, Active: confirmed.Active, SecretUID: uid, SecretVersion: confirmSecret.GetResourceVersion()}, nil
					}
				}
			}
			return RetireResult{}, fmt.Errorf("preview keys: remove %q: %w", keyID, err)
		}
		confirmed, confirmSecret, err := readRing(ctx, client, namespace)
		if err != nil {
			return RetireResult{}, err
		}
		if string(confirmSecret.GetUID()) != uid {
			return RetireResult{}, fmt.Errorf("%w: the Secret UID changed during retirement", ErrConflict)
		}
		if _, stillThere := confirmed.Keys[keyID]; stillThere {
			return RetireResult{}, fmt.Errorf("%w: %q is still in the ring after removal", ErrConflict, keyID)
		}
		if _, stillRetiring := confirmed.Retiring[keyID]; stillRetiring {
			return RetireResult{}, fmt.Errorf("%w: %q is still retiring after removal", ErrConflict, keyID)
		}
		return RetireResult{Retired: keyID, Active: confirmed.Active, SecretUID: uid, SecretVersion: confirmSecret.GetResourceVersion()}, nil
	}
	return RetireResult{}, fmt.Errorf("%w: %v", ErrConflict, lastConflict)
}

// startRotation performs the two conditional writes of one rotation.
func startRotation(ctx context.Context, client dynamic.Interface, namespace, uid string, current ring, secret *unstructured.Unstructured, previousID string, clock func() time.Time) (RotateResult, error) {
	newID, newKey, err := generateKey(current)
	if err != nil {
		return RotateResult{}, err
	}
	switched := current.clone()
	switched.Keys[newID] = base64.StdEncoding.EncodeToString(newKey)
	switched.Active = newID
	switched.Retiring[previousID] = nil
	switched.LastRotation = &rotation{From: previousID, To: newID, RetireAfter: nil}

	if err := writeRing(ctx, client, namespace, uid, secret, switched); err != nil {
		// The switch may have persisted even when the response was lost. Read
		// back authoritatively before deciding (KOSD-C-140).
		after, afterSecret, readErr := readRing(ctx, client, namespace)
		if readErr != nil || string(afterSecret.GetUID()) != uid || after.Active != newID ||
			after.LastRotation == nil || after.LastRotation.From != previousID || after.LastRotation.To != newID {
			return RotateResult{}, fmt.Errorf("preview keys: switch the active key: %w", err)
		}
		return completeRotation(ctx, client, namespace, uid, after, afterSecret, previousID, newID, clock)
	}

	readBack, readSecret, err := readRing(ctx, client, namespace)
	if err != nil {
		return RotateResult{}, err
	}
	if string(readSecret.GetUID()) != uid {
		return RotateResult{}, fmt.Errorf("%w: the Secret UID changed during rotation", ErrConflict)
	}
	if readBack.Active != newID {
		return RotateResult{}, fmt.Errorf("%w: the active key read back as %q, want %q", ErrConflict, readBack.Active, newID)
	}
	return completeRotation(ctx, client, namespace, uid, readBack, readSecret, previousID, newID, clock)
}

// completeRotation records the earliest retirement time on both the retiring
// entry and lastRotation, then reports what the authoritative read-back shows.
// Every read it acts on must show this rotation's previousID -> newID pair and
// the same deadline in both places, so another completed rotation that landed
// in between is never reported as this one's success.
func completeRotation(ctx context.Context, client dynamic.Interface, namespace, uid string, current ring, secret *unstructured.Unstructured, previousID, newID string, clock func() time.Time) (RotateResult, error) {
	if !rotationMatches(current, previousID, newID) {
		return RotateResult{}, fmt.Errorf("%w: the latest rotation does not match %s -> %s", ErrInvalidRing, previousID, newID)
	}
	if current.LastRotation.RetireAfter != nil || current.Retiring[previousID] != nil {
		deadline, ok := recordedRotationDeadline(current, previousID, newID)
		if !ok {
			return RotateResult{}, fmt.Errorf("%w: the recorded retirement time does not belong to %s -> %s", ErrInvalidRing, previousID, newID)
		}
		return resultFromRead(current, uid, secret.GetResourceVersion(), previousID, deadline), nil
	}
	deadline := retireDeadline(clock())
	next := current.clone()
	next.Retiring[previousID] = &deadline
	next.LastRotation.RetireAfter = &deadline

	if err := writeRing(ctx, client, namespace, uid, secret, next); err != nil {
		after, afterSecret, readErr := readRing(ctx, client, namespace)
		if readErr != nil || string(afterSecret.GetUID()) != uid {
			return RotateResult{}, fmt.Errorf("preview keys: record the retirement time: %w", err)
		}
		recorded, ok := recordedRotationDeadline(after, previousID, newID)
		if !ok {
			return RotateResult{}, fmt.Errorf("preview keys: record the retirement time: %w", err)
		}
		return resultFromRead(after, uid, afterSecret.GetResourceVersion(), previousID, recorded), nil
	}

	readBack, readSecret, err := readRing(ctx, client, namespace)
	if err != nil {
		return RotateResult{}, err
	}
	if string(readSecret.GetUID()) != uid {
		return RotateResult{}, fmt.Errorf("%w: the Secret UID changed while recording the retirement time", ErrConflict)
	}
	recorded, ok := recordedRotationDeadline(readBack, previousID, newID)
	if !ok {
		return RotateResult{}, fmt.Errorf("%w: the read-back does not show the completed rotation %s -> %s", ErrConflict, previousID, newID)
	}
	return resultFromRead(readBack, uid, readSecret.GetResourceVersion(), previousID, recorded), nil
}

// rotationMatches reports whether the ring's latest rotation is exactly the
// switch previousID -> newID, with newID active.
func rotationMatches(current ring, previousID, newID string) bool {
	return current.LastRotation != nil &&
		current.LastRotation.From == previousID &&
		current.LastRotation.To == newID &&
		current.Active == newID
}

// recordedRotationDeadline reads the deadline of one completed rotation from an
// authoritative read. It reports ok only when the read shows this rotation's
// pair and both places carry the same non-nil deadline, so a read mixed with a
// later rotation is never attributed to this one.
func recordedRotationDeadline(current ring, previousID, newID string) (time.Time, bool) {
	if !rotationMatches(current, previousID, newID) || current.LastRotation.RetireAfter == nil {
		return time.Time{}, false
	}
	deadline := current.LastRotation.RetireAfter.UTC()
	retiring := current.Retiring[previousID]
	if retiring == nil || !retiring.Equal(deadline) {
		return time.Time{}, false
	}
	return deadline, true
}

// resultFromRead builds the rotation result from one authoritative read whose
// deadline was already verified to belong to this rotation.
func resultFromRead(current ring, uid, resourceVersion, previousID string, retireAfter time.Time) RotateResult {
	return RotateResult{
		Active:        current.Active,
		Previous:      previousID,
		SecretUID:     uid,
		SecretVersion: resourceVersion,
		RetireAfter:   retireAfter.UTC(),
	}
}

// unfinishedRotation reports a switch that has not recorded its retirement
// time yet. The old key may already have been retired after a completed
// rotation, so only lastRotation.retireAfter decides this.
func unfinishedRotation(current ring) bool {
	return current.LastRotation != nil &&
		current.LastRotation.To == current.Active &&
		current.LastRotation.RetireAfter == nil
}

// readRing reads and parses the Secret's key ring from the API server.
func readRing(ctx context.Context, client dynamic.Interface, namespace string) (ring, *unstructured.Unstructured, error) {
	secret, err := client.Resource(secretResource).Namespace(namespace).Get(ctx, SecretName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ring{}, nil, fmt.Errorf("%w: Secret %s/%s", ErrSecretMissing, namespace, SecretName)
		}
		return ring{}, nil, fmt.Errorf("preview keys: read Secret %s/%s: %w", namespace, SecretName, err)
	}
	encoded, found, err := unstructured.NestedString(secret.Object, "data", DataKey)
	if err != nil || !found {
		return ring{}, nil, fmt.Errorf("%w: Secret %s/%s has no usable %s", ErrInvalidRing, namespace, SecretName, DataKey)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return ring{}, nil, fmt.Errorf("%w: %s is not base64", ErrInvalidRing, DataKey)
	}
	parsed, err := parseRing(raw)
	if err != nil {
		return ring{}, nil, err
	}
	return parsed, secret, nil
}

// writeRing replaces the ring in the Secret conditioned on the read version
// and UID (KOSD-C-140). Other fields the Secret carries stay as they are.
func writeRing(ctx context.Context, client dynamic.Interface, namespace, expectedUID string, object *unstructured.Unstructured, next ring) error {
	if object == nil {
		return errors.New("preview keys: no Secret to update")
	}
	if string(object.GetUID()) != expectedUID {
		return fmt.Errorf("%w: the Secret UID changed", ErrConflict)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("preview keys: encode the key ring: %w", err)
	}
	updated := object.DeepCopy()
	if err := unstructured.SetNestedField(updated.Object, base64.StdEncoding.EncodeToString(raw), "data", DataKey); err != nil {
		return fmt.Errorf("preview keys: set %s: %w", DataKey, err)
	}
	_, err = client.Resource(secretResource).Namespace(namespace).Update(ctx, updated, metav1.UpdateOptions{FieldManager: "kosadm"})
	return err
}

// parseRing decodes one keyring.json document and enforces the shape the
// control plane's reader relies on (KOSD-C-140).
func parseRing(raw []byte) (ring, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ring{}, fmt.Errorf("%w: keyring.json is not a JSON object", ErrInvalidRing)
	}
	for key := range fields {
		switch key {
		case "active", "keys", "retiring", "lastRotation":
		default:
			return ring{}, fmt.Errorf("%w: keyring.json carries unknown field %q", ErrInvalidRing, key)
		}
	}
	var parsed ring
	rawActive, ok := fields["active"]
	if !ok {
		return ring{}, fmt.Errorf("%w: keyring.json has no active key", ErrInvalidRing)
	}
	if err := json.Unmarshal(rawActive, &parsed.Active); err != nil || strings.TrimSpace(parsed.Active) == "" {
		return ring{}, fmt.Errorf("%w: active must be a non-empty string", ErrInvalidRing)
	}
	rawKeys, ok := fields["keys"]
	if !ok {
		return ring{}, fmt.Errorf("%w: keyring.json has no keys", ErrInvalidRing)
	}
	if err := json.Unmarshal(rawKeys, &parsed.Keys); err != nil || len(parsed.Keys) == 0 {
		return ring{}, fmt.Errorf("%w: keys must be a non-empty object", ErrInvalidRing)
	}
	for id, encoded := range parsed.Keys {
		if id == "" {
			return ring{}, fmt.Errorf("%w: a key ID is empty", ErrInvalidRing)
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(decoded) != keyBytes {
			return ring{}, fmt.Errorf("%w: key %q is not standard base64 of %d bytes", ErrInvalidRing, id, keyBytes)
		}
	}
	if _, ok := parsed.Keys[parsed.Active]; !ok {
		return ring{}, fmt.Errorf("%w: active key %q is not in keys", ErrInvalidRing, parsed.Active)
	}
	rawRetiring, ok := fields["retiring"]
	if !ok {
		return ring{}, fmt.Errorf("%w: keyring.json has no retiring object", ErrInvalidRing)
	}
	if err := json.Unmarshal(rawRetiring, &parsed.Retiring); err != nil {
		return ring{}, fmt.Errorf("%w: retiring must map key IDs to RFC 3339 or null", ErrInvalidRing)
	}
	if parsed.Retiring == nil {
		parsed.Retiring = map[string]*time.Time{}
	}
	for id := range parsed.Retiring {
		if _, ok := parsed.Keys[id]; !ok {
			return ring{}, fmt.Errorf("%w: retiring key %q is not in keys", ErrInvalidRing, id)
		}
		if id == parsed.Active {
			return ring{}, fmt.Errorf("%w: active key %q cannot be retiring", ErrInvalidRing, parsed.Active)
		}
	}
	rawRotation, ok := fields["lastRotation"]
	if !ok {
		return ring{}, fmt.Errorf("%w: keyring.json has no lastRotation", ErrInvalidRing)
	}
	if string(rawRotation) != "null" {
		var parsedRotation rotation
		if err := json.Unmarshal(rawRotation, &parsedRotation); err != nil {
			return ring{}, fmt.Errorf("%w: lastRotation is malformed", ErrInvalidRing)
		}
		if parsedRotation.From == "" || parsedRotation.To == "" {
			return ring{}, fmt.Errorf("%w: lastRotation needs from and to", ErrInvalidRing)
		}
		parsed.LastRotation = &parsedRotation
	}
	return parsed, nil
}

// clone copies the ring so a conditional write never mutates the read copy.
func (r ring) clone() ring {
	next := ring{
		Active:   r.Active,
		Keys:     make(map[string]string, len(r.Keys)),
		Retiring: make(map[string]*time.Time, len(r.Retiring)),
	}
	for id, encoded := range r.Keys {
		next.Keys[id] = encoded
	}
	for id, at := range r.Retiring {
		if at == nil {
			next.Retiring[id] = nil
			continue
		}
		value := at.UTC()
		next.Retiring[id] = &value
	}
	if r.LastRotation != nil {
		copied := *r.LastRotation
		if r.LastRotation.RetireAfter != nil {
			value := r.LastRotation.RetireAfter.UTC()
			copied.RetireAfter = &value
		}
		next.LastRotation = &copied
	}
	return next
}

// newRingDocument builds the fresh-install ring (KOSD-C-140).
func newRingDocument() (ring, error) {
	empty := ring{Retiring: map[string]*time.Time{}}
	id, key, err := generateKey(empty)
	if err != nil {
		return ring{}, err
	}
	return ring{
		Active:       id,
		Keys:         map[string]string{id: base64.StdEncoding.EncodeToString(key)},
		Retiring:     map[string]*time.Time{},
		LastRotation: nil,
	}, nil
}

// generateKey draws a key ID that is unused in the ring and a 32-byte key
// from the system's secure random source (KOSD-C-140).
func generateKey(current ring) (string, []byte, error) {
	for attempt := 0; attempt < 8; attempt++ {
		idRaw := make([]byte, keyIDBytes)
		if _, err := rand.Read(idRaw); err != nil {
			return "", nil, fmt.Errorf("preview keys: draw a key ID: %w", err)
		}
		id := base64.RawURLEncoding.EncodeToString(idRaw)
		if idUsed(current, id) {
			continue
		}
		key := make([]byte, keyBytes)
		if _, err := rand.Read(key); err != nil {
			return "", nil, fmt.Errorf("preview keys: draw a key: %w", err)
		}
		return id, key, nil
	}
	return "", nil, errors.New("preview keys: could not draw an unused key ID")
}

// idUsed reports whether an ID is present anywhere in the ring or its latest
// rotation record, so an installation never reuses one (KOSD-C-140).
func idUsed(current ring, id string) bool {
	if _, ok := current.Keys[id]; ok {
		return true
	}
	if _, ok := current.Retiring[id]; ok {
		return true
	}
	if current.LastRotation != nil && (current.LastRotation.From == id || current.LastRotation.To == id) {
		return true
	}
	return current.Active == id
}

// retireDeadline returns the earliest allowed retirement instant: the read-back
// time plus five minutes and the four-second clock margin, rounded up to a
// whole second so the stored RFC 3339 string never falls before the margin.
func retireDeadline(at time.Time) time.Time {
	deadline := at.UTC().Add(RetireDelay + ClockMargin)
	if deadline.Nanosecond() != 0 {
		deadline = deadline.Truncate(time.Second).Add(time.Second)
	}
	return deadline
}

// namespaceOrDefault selects the system namespace when none was named.
func namespaceOrDefault(namespace string) string {
	if strings.TrimSpace(namespace) == "" {
		return api.SystemNamespace
	}
	return namespace
}

// clockOrDefault uses the wall clock when no clock was injected.
func clockOrDefault(now func() time.Time) func() time.Time {
	if now != nil {
		return now
	}
	return time.Now
}
