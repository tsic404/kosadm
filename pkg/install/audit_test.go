package install

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosd/api/v1beta1"
)

// auditFixture is one audit.k8s.io/v1 event reduced to the fields the window
// reads. Zero values select the shape a plain successful write has.
type auditFixture struct {
	stage       string
	verb        string
	user        string
	as          string
	group       string
	version     string
	resource    string
	namespace   string
	name        string
	subresource string
	at          time.Time
}

// auditLine renders one audit log line.
func auditLine(t *testing.T, fixture auditFixture) string {
	t.Helper()
	if fixture.stage == "" {
		fixture.stage = "ResponseComplete"
	}
	if fixture.verb == "" {
		fixture.verb = "create"
	}
	if fixture.user == "" {
		fixture.user = "system:serviceaccount:kos-system:kos-installer"
	}
	if fixture.version == "" {
		fixture.version = "v1"
	}
	object := map[string]any{
		"resource":   fixture.resource,
		"namespace":  fixture.namespace,
		"name":       fixture.name,
		"apiGroup":   fixture.group,
		"apiVersion": fixture.version,
	}
	if fixture.subresource != "" {
		object["subresource"] = fixture.subresource
	}
	record := map[string]any{
		"kind":           "Event",
		"apiVersion":     "audit.k8s.io/v1",
		"stage":          fixture.stage,
		"verb":           fixture.verb,
		"user":           map[string]any{"username": fixture.user},
		"objectRef":      object,
		"stageTimestamp": fixture.at.UTC().Format(time.RFC3339),
	}
	if fixture.as != "" {
		record["impersonatedUser"] = map[string]any{"username": fixture.as}
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("encode an audit record: %v", err)
	}
	return string(encoded)
}

// auditKinds resolves the resources the fixtures name.
func auditKinds(apiVersion, resource string) (schema.GroupKind, bool) {
	switch apiVersion + " " + resource {
	case "/v1 configmaps":
		return schema.GroupKind{Kind: "ConfigMap"}, true
	case "apps/v1 deployments":
		return schema.GroupKind{Group: "apps", Kind: "Deployment"}, true
	case "/v1 persistentvolumes":
		return schema.GroupKind{Kind: "PersistentVolume"}, true
	}
	return schema.GroupKind{}, false
}

// writeAuditLog writes the lines to a temporary log and returns its reader.
func writeAuditLog(t *testing.T, lines ...string) *AuditLog {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write the audit log: %v", err)
	}
	return &AuditLog{Path: path, Kinds: auditKinds}
}

// TestAuditLog__decodesObjectWritesAndNamesTheRequester pins the window's input:
// only ResponseComplete object writes inside the range are read, the object
// resolves to its group and kind, and an impersonated request is judged as the
// impersonated identity (C-15).
func TestAuditLog__decodesObjectWritesAndNamesTheRequester(t *testing.T) {
	from := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Minute)
	const installer = "system:serviceaccount:kos-system:kos-installer"
	logf := writeAuditLog(t,
		auditLine(t, auditFixture{verb: "create", resource: "configmaps", namespace: "kube-system", name: "probe", at: from.Add(10 * time.Second)}),
		auditLine(t, auditFixture{verb: "create", group: "apps", version: "v1", resource: "deployments", namespace: "default", name: "shop", user: "system:serviceaccount:kos-system:kos-control-plane", at: from.Add(20 * time.Second)}),
		auditLine(t, auditFixture{verb: "get", resource: "configmaps", namespace: "kube-system", name: "probe", at: from.Add(30 * time.Second)}),
		auditLine(t, auditFixture{verb: "create", resource: "configmaps", namespace: "kube-system", name: "early", at: from.Add(-time.Second)}),
		auditLine(t, auditFixture{verb: "create", resource: "configmaps", namespace: "kube-system", name: "late", at: to.Add(time.Second)}),
		auditLine(t, auditFixture{verb: "create", resource: "configmaps", namespace: "kube-system", name: "exec", subresource: "exec", at: from.Add(40 * time.Second)}),
		auditLine(t, auditFixture{verb: "update", resource: "configmaps", namespace: "kube-system", name: "status", subresource: "status", at: from.Add(50 * time.Second)}),
		auditLine(t, auditFixture{stage: "RequestReceived", verb: "create", resource: "configmaps", namespace: "kube-system", name: "pre", at: from.Add(15 * time.Second)}),
		auditLine(t, auditFixture{verb: "create", resource: "configmaps", namespace: "kube-system", name: "as", user: "system:admin", as: installer, at: from.Add(5 * time.Second)}),
	)
	ctx := context.Background()
	events, err := logf.Events(ctx, from, to)
	if err != nil {
		t.Fatalf("read the audit log: %v", err)
	}
	if len(events) != 4 {
		t.Fatalf("events = %+v, want the four object writes inside the range", events)
	}
	if events[0].Object != (v1beta1.ObjectRef{Version: "v1", Kind: "ConfigMap", Namespace: "kube-system", Name: "as"}) {
		t.Fatalf("first event = %+v, want the impersonated write ordered by time", events[0])
	}
	if events[0].User != installer {
		t.Fatalf("impersonated event user = %q, want %q", events[0].User, installer)
	}
	if events[1].Object != (v1beta1.ObjectRef{Version: "v1", Kind: "ConfigMap", Namespace: "kube-system", Name: "probe"}) {
		t.Fatalf("second event = %+v, want the core ConfigMap write", events[1])
	}
	if events[2].Object.Group != "apps" || events[2].Object.Kind != "Deployment" || events[2].Object.Version != "v1" {
		t.Fatalf("third event = %+v, want the apps Deployment resolved from discovery", events[2])
	}
	if events[3].Object.Name != "status" {
		t.Fatalf("fourth event = %+v, want the status subresource write", events[3])
	}
	for index := 1; index < len(events); index++ {
		if events[index].At.Before(events[index-1].At) {
			t.Fatalf("events are not ordered by time: %+v", events)
		}
	}
}

// TestAuditLog__readsTheRangeBoundariesInclusively keeps an event recorded at
// the window's first or last instant: the window is closed at both ends.
func TestAuditLog__readsTheRangeBoundariesInclusively(t *testing.T) {
	from := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Minute)
	logf := writeAuditLog(t,
		auditLine(t, auditFixture{resource: "configmaps", namespace: "kube-system", name: "first", at: from}),
		auditLine(t, auditFixture{resource: "configmaps", namespace: "kube-system", name: "last", at: to}),
	)
	events, err := logf.Events(context.Background(), from, to)
	if err != nil {
		t.Fatalf("read the audit log: %v", err)
	}
	if len(events) != 2 || events[0].Object.Name != "first" || events[1].Object.Name != "last" {
		t.Fatalf("events = %+v, want both boundary writes", events)
	}
}

// TestAuditLog__judgesEveryWriteVerb keeps the four writes C-15 judges besides
// update and drops the read verbs.
func TestAuditLog__judgesEveryWriteVerb(t *testing.T) {
	from := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Minute)
	lines := make([]string, 0, 8)
	for index, verb := range []string{"create", "update", "patch", "delete", "deletecollection", "get", "list", "watch"} {
		lines = append(lines, auditLine(t, auditFixture{
			verb: verb, resource: "configmaps", namespace: "kube-system", name: verb,
			at: from.Add(time.Duration(index) * time.Second),
		}))
	}
	events, err := writeAuditLog(t, lines...).Events(context.Background(), from, to)
	if err != nil {
		t.Fatalf("read the audit log: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("events = %+v, want the five write verbs", events)
	}
	for _, event := range events {
		switch event.Verb {
		case "create", "update", "patch", "delete", "deletecollection":
		default:
			t.Fatalf("read verb %q was judged as a write", event.Verb)
		}
	}
}

// TestAuditLog__skipsSubresourcesThatTouchNoObjectState keeps a write on the
// persisted object (no subresource, status, scale) and drops the request
// channels that leave object state alone.
func TestAuditLog__skipsSubresourcesThatTouchNoObjectState(t *testing.T) {
	from := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Minute)
	kept := []string{"", "status", "scale"}
	skipped := []string{"exec", "proxy", "portforward", "log", "attach"}
	lines := make([]string, 0, len(kept)+len(skipped))
	for index, subresource := range kept {
		lines = append(lines, auditLine(t, auditFixture{
			verb: "update", resource: "configmaps", namespace: "kube-system",
			name: "kept-" + subresource, subresource: subresource,
			at: from.Add(time.Duration(index) * time.Second),
		}))
	}
	for index, subresource := range skipped {
		lines = append(lines, auditLine(t, auditFixture{
			verb: "update", resource: "configmaps", namespace: "kube-system",
			name: "skipped-" + subresource, subresource: subresource,
			at: from.Add(time.Duration(index+len(kept)) * time.Second),
		}))
	}
	events, err := writeAuditLog(t, lines...).Events(context.Background(), from, to)
	if err != nil {
		t.Fatalf("read the audit log: %v", err)
	}
	if len(events) != len(kept) {
		t.Fatalf("events = %+v, want only the persisted-object writes", events)
	}
	for _, event := range events {
		if !strings.HasPrefix(event.Object.Name, "kept-") {
			t.Fatalf("event %+v came from a request channel that touches no object state", event)
		}
	}
}

// TestAuditLog__reportsAnUnreadableSource keeps an unavailable audit from
// passing as an empty window: no path, no file, and a resource discovery does
// not know are all unmeasured (C-15).
func TestAuditLog__reportsAnUnreadableSource(t *testing.T) {
	ctx := context.Background()
	from := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Minute)
	if _, err := (&AuditLog{}).Events(ctx, from, to); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("empty log error = %v, want ErrAuditUnavailable", err)
	}
	var missing *AuditLog
	if _, err := missing.Events(ctx, from, to); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("nil log error = %v, want ErrAuditUnavailable", err)
	}
	absent := &AuditLog{Path: filepath.Join(t.TempDir(), "absent.log"), Kinds: auditKinds}
	if _, err := absent.Events(ctx, from, to); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("absent file error = %v, want ErrAuditUnavailable", err)
	}
	unknown := writeAuditLog(t, auditLine(t, auditFixture{
		resource: "secrets", namespace: "kube-system", name: "unknown", at: from,
	}))
	unknown.Kinds = auditKinds
	if _, err := unknown.Events(ctx, from, to); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("unknown resource error = %v, want ErrAuditUnavailable", err)
	}
}

// TestAuditLog__rejectsAMalformedLine keeps a corrupt record from being read as
// an empty or partial window.
func TestAuditLog__rejectsAMalformedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte("{ this is not an audit record\n"), 0o600); err != nil {
		t.Fatalf("write the audit log: %v", err)
	}
	from := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	logf := &AuditLog{Path: path, Kinds: auditKinds}
	if _, err := logf.Events(context.Background(), from, from.Add(time.Minute)); err == nil {
		t.Fatal("a malformed audit record was accepted")
	}
}

// TestDiscoveryKinds__resolvesServedResourcesAndRefreshesOnAMiss pins the
// resolver the window uses for audit events: both a core and a grouped
// resource resolve, and a class the first discovery pass did not serve is
// found by the refresh (C-15).
func TestDiscoveryKinds__resolvesServedResourcesAndRefreshesOnAMiss(t *testing.T) {
	discovery := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{}}
	discovery.Resources = []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "configmaps", Kind: "ConfigMap", Namespaced: true}}},
		{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Kind: "Deployment", Namespaced: true}}},
	}
	resolve, err := DiscoveryKinds(discovery)
	if err != nil {
		t.Fatalf("build the resolver: %v", err)
	}
	if kind, ok := resolve("/v1", "configmaps"); !ok || kind != (schema.GroupKind{Kind: "ConfigMap"}) {
		t.Fatalf("core resource resolved to %+v (found %t), want ConfigMap", kind, ok)
	}
	if kind, ok := resolve("apps/v1", "deployments"); !ok || kind != (schema.GroupKind{Group: "apps", Kind: "Deployment"}) {
		t.Fatalf("grouped resource resolved to %+v (found %t), want apps/Deployment", kind, ok)
	}
	// A class installed inside the window rediscovers once.
	discovery.Resources = append(discovery.Resources, &metav1.APIResourceList{
		GroupVersion: "batch/v1", APIResources: []metav1.APIResource{{Name: "jobs", Kind: "Job", Namespaced: true}},
	})
	if kind, ok := resolve("batch/v1", "jobs"); !ok || kind.Kind != "Job" {
		t.Fatalf("late resource resolved to %+v (found %t), want Job after a rediscovery", kind, ok)
	}
}

// TestDiscoveryKinds__requiresDiscovery keeps a resolver without a source from
// being built.
func TestDiscoveryKinds__requiresDiscovery(t *testing.T) {
	if _, err := DiscoveryKinds(nil); err == nil {
		t.Fatal("a resolver was built without discovery")
	}
}
