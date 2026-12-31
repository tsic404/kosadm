package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	discoveryfake "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
)

// auditKinds resolves the resources the audit fixtures name.
func auditKinds(apiVersion, resource string) (schema.GroupKind, bool) {
	switch apiVersion + "/" + resource {
	case "/v1/configmaps":
		return schema.GroupKind{Kind: "ConfigMap"}, true
	case "kos.tsic.top/v1beta1/applications":
		return schema.GroupKind{Group: "kos.tsic.top", Kind: "Application"}, true
	default:
		return schema.GroupKind{}, false
	}
}

// writeAuditLog writes one audit log file and returns its path.
func writeAuditLog(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write audit log: %v", err)
	}
	return path
}

// TestAuditLog__namesTheRequesterOfEachObjectWrite pins the audit reading: only
// finished write requests on persisted objects inside the window become events,
// an impersonated request is attributed to the impersonated identity, and the
// stage timestamp decides the event time unless it is absent.
func TestAuditLog__namesTheRequesterOfEachObjectWrite(t *testing.T) {
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	from := start.Add(-time.Minute)
	to := start.Add(time.Minute)
	path := writeAuditLog(t,
		`{"stage":"ResponseComplete","verb":"create","user":{"username":"alice"},"objectRef":{"resource":"configmaps","namespace":"shop","name":"first","apiVersion":"v1"},"stageTimestamp":"`+start.Format(time.RFC3339)+`"}`,
		`{"stage":"ResponseComplete","verb":"update","user":{"username":"system:admin"},"impersonatedUser":{"username":"bob"},"objectRef":{"resource":"applications","namespace":"shop","name":"shop","apiGroup":"kos.tsic.top","apiVersion":"v1beta1"},"stageTimestamp":"`+start.Add(time.Second).Format(time.RFC3339)+`"}`,
		`{"stage":"ResponseComplete","verb":"create","user":{"username":"carol"},"objectRef":{"resource":"configmaps","namespace":"shop","name":"later","apiVersion":"v1"},"requestReceivedTimestamp":"`+start.Add(2*time.Second).Format(time.RFC3339)+`"}`,
		// A read is not a write C-15 judges.
		`{"stage":"ResponseComplete","verb":"get","user":{"username":"alice"},"objectRef":{"resource":"configmaps","namespace":"shop","name":"read","apiVersion":"v1"},"stageTimestamp":"`+start.Format(time.RFC3339)+`"}`,
		// A request on a subresource that touches no object state is skipped.
		`{"stage":"ResponseComplete","verb":"create","user":{"username":"alice"},"objectRef":{"resource":"pods","namespace":"shop","name":"pod","apiVersion":"v1","subresource":"exec"},"stageTimestamp":"`+start.Format(time.RFC3339)+`"}`,
		// An unfinished request is skipped.
		`{"stage":"RequestReceived","verb":"create","user":{"username":"alice"},"objectRef":{"resource":"configmaps","namespace":"shop","name":"pending","apiVersion":"v1"},"stageTimestamp":"`+start.Format(time.RFC3339)+`"}`,
		// A permission preflight answers a question without creating an object.
		`{"stage":"ResponseComplete","verb":"create","user":{"username":"alice"},"objectRef":{"resource":"selfsubjectaccessreviews","apiGroup":"authorization.k8s.io","apiVersion":"authorization.k8s.io/v1"},"stageTimestamp":"`+start.Format(time.RFC3339)+`"}`,
		`{"stage":"ResponseComplete","verb":"create","user":{"username":"alice"},"objectRef":{"resource":"selfsubjectrulesreviews","apiGroup":"authorization.k8s.io","apiVersion":"authorization.k8s.io/v1"},"stageTimestamp":"`+start.Format(time.RFC3339)+`"}`,
		// A write outside the window is skipped.
		`{"stage":"ResponseComplete","verb":"delete","user":{"username":"alice"},"objectRef":{"resource":"configmaps","namespace":"shop","name":"old","apiVersion":"v1"},"stageTimestamp":"`+from.Add(-time.Second).Format(time.RFC3339)+`"}`,
		`{"stage":"ResponseComplete","verb":"patch","user":{"username":"alice"},"objectRef":{"resource":"configmaps","namespace":"shop","name":"too-late","apiVersion":"v1"},"stageTimestamp":"`+to.Add(time.Second).Format(time.RFC3339)+`"}`,
		"",
	)
	log := &AuditLog{Path: path, Kinds: auditKinds}
	events, err := log.Events(context.Background(), from, to)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("events = %+v, want three writes in the window", events)
	}
	want := []struct {
		verb, user, kind, name string
		at                     time.Time
	}{
		{verb: "create", user: "alice", kind: "ConfigMap", name: "first", at: start},
		{verb: "update", user: "bob", kind: "Application", name: "shop", at: start.Add(time.Second)},
		{verb: "create", user: "carol", kind: "ConfigMap", name: "later", at: start.Add(2 * time.Second)},
	}
	for index, expected := range want {
		event := events[index]
		if event.Verb != expected.verb || event.User != expected.user || event.Object.Kind != expected.kind || event.Object.Name != expected.name {
			t.Fatalf("event %d = %+v, want %+v", index, event, expected)
		}
		if !event.At.Equal(expected.at) {
			t.Fatalf("event %d at %s, want %s", index, event.At, expected.at)
		}
		if event.Object.Namespace != "shop" {
			t.Fatalf("event %d namespace = %q, want shop", index, event.Object.Namespace)
		}
	}
	if group := events[1].Object.Group; group != "kos.tsic.top" {
		t.Fatalf("event namespace group = %q, want kos.tsic.top", group)
	}
}

// TestAuditLog__reportsAnUnknownResourceAsUnavailable pins the measurement
// condition: an event the resolver cannot name leaves the window unmeasured
// rather than silently dropping the write.
func TestAuditLog__reportsAnUnknownResourceAsUnavailable(t *testing.T) {
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	path := writeAuditLog(t,
		`{"stage":"ResponseComplete","verb":"create","user":{"username":"alice"},"objectRef":{"resource":"secrets","namespace":"shop","name":"s","apiVersion":"v1"},"stageTimestamp":"`+start.Format(time.RFC3339)+`"}`,
	)
	log := &AuditLog{Path: path, Kinds: auditKinds}
	_, err := log.Events(context.Background(), start.Add(-time.Minute), start.Add(time.Minute))
	if !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("error = %v, want ErrAuditUnavailable", err)
	}
	if !strings.Contains(err.Error(), "secrets") {
		t.Fatalf("error = %v, want the unknown resource named", err)
	}
}

func TestAuditLog__ignoresAnIncompleteTrailingLine(t *testing.T) {
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	path := writeAuditLog(t,
		`{"stage":"ResponseComplete","verb":"create","user":{"username":"alice"},"objectRef":{"resource":"configmaps","namespace":"shop","name":"first","apiVersion":"v1"},"stageTimestamp":"`+start.Format(time.RFC3339)+`"}`,
	)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open audit log: %v", err)
	}
	if _, err := file.WriteString(`{"stage":"ResponseComplete","verb":"create"`); err != nil {
		t.Fatalf("append partial audit record: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close audit log: %v", err)
	}
	events, err := (&AuditLog{Path: path, Kinds: auditKinds}).Events(context.Background(), start.Add(-time.Minute), start.Add(time.Minute))
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	if len(events) != 1 || events[0].Object.Name != "first" {
		t.Fatalf("events = %+v, want only the complete record", events)
	}
}

// TestAuditLog__reportsAMalformedOrUnreadableLogAsUnavailable pins the two ways
// the log cannot be read; both leave the window unmeasured.
func TestAuditLog__reportsAMalformedOrUnreadableLogAsUnavailable(t *testing.T) {
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	malformed := writeAuditLog(t, `{"stage":"ResponseComplete"`)
	log := &AuditLog{Path: malformed, Kinds: auditKinds}
	if _, err := log.Events(context.Background(), start, start.Add(time.Second)); err == nil || !strings.Contains(err.Error(), malformed) {
		t.Fatalf("error = %v, want the malformed file named", err)
	}

	missing := &AuditLog{Path: filepath.Join(t.TempDir(), "absent.log"), Kinds: auditKinds}
	if _, err := missing.Events(context.Background(), start, start.Add(time.Second)); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("error = %v, want ErrAuditUnavailable", err)
	}
	if _, err := (&AuditLog{}).Events(context.Background(), start, start.Add(time.Second)); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("error = %v, want ErrAuditUnavailable without a path", err)
	}
	var nilLog *AuditLog
	if _, err := nilLog.Events(context.Background(), start, start.Add(time.Second)); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatalf("error = %v, want ErrAuditUnavailable for a nil log", err)
	}
}

// TestDiscoveryKinds__resolvesServedResourcesAndRediscoversAMiss pins the
// resolver: both served versions of a resource resolve to the same kind, and a
// class the window installs after the resolver was built is discovered once.
func TestDiscoveryKinds__resolvesServedResourcesAndRediscoversAMiss(t *testing.T) {
	if _, err := DiscoveryKinds(nil); err == nil {
		t.Fatal("DiscoveryKinds(nil) succeeded, want a required-client error")
	}
	discovery := &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}}
	discovery.Resources = []*metav1.APIResourceList{
		{
			GroupVersion: "widgets.example.test/v1",
			APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget"}},
		},
		{
			GroupVersion: "kos.tsic.top/v1beta1",
			APIResources: []metav1.APIResource{{Name: "applications", Kind: "Application"}},
		},
	}
	resolve, err := DiscoveryKinds(discovery)
	if err != nil {
		t.Fatalf("build the resolver: %v", err)
	}
	if kind, ok := resolve("widgets.example.test/v1", "widgets"); !ok || kind.Kind != "Widget" {
		t.Fatalf("resolve widgets = %+v, %t, want Widget", kind, ok)
	}
	if kind, ok := resolve("v1", "applications"); ok {
		t.Fatalf("resolve v1/applications = %+v, want a miss", kind)
	}
	if kind, ok := resolve("kos.tsic.top/v1beta1", "applications"); !ok || kind.Group != "kos.tsic.top" || kind.Kind != "Application" {
		t.Fatalf("resolve applications = %+v, %t, want the Application kind", kind, ok)
	}

	// A class the window installed after the resolver was built: the first
	// lookup misses, the rediscovery finds it, the second lookup is cached.
	discovery.Resources = append(discovery.Resources, &metav1.APIResourceList{
		GroupVersion: "gadgets.example.test/v1",
		APIResources: []metav1.APIResource{{Name: "gadgets", Kind: "Gadget"}},
	})
	if kind, ok := resolve("gadgets.example.test/v1", "gadgets"); !ok || kind.Kind != "Gadget" {
		t.Fatalf("resolve a newly installed class = %+v, %t, want Gadget", kind, ok)
	}
	if kind, ok := resolve("gadgets.example.test/v1", "gadgets"); !ok || kind.Kind != "Gadget" {
		t.Fatalf("resolve a cached class = %+v, %t, want Gadget", kind, ok)
	}
}

// partialDiscovery is the shape a real server returns when one group fails:
// the served resources and the group failure together.
type partialDiscovery struct {
	*discoveryfake.FakeDiscovery
}

// ServerGroupsAndResources implements discovery.DiscoveryInterface.
func (p partialDiscovery) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	return nil, p.FakeDiscovery.Resources, &discovery.ErrGroupDiscoveryFailed{
		Groups: map[schema.GroupVersion]error{{Group: "broken.example.test", Version: "v1"}: errors.New("refused")},
	}
}

// TestDiscoveryKinds__keepsTheIndexWhenOneGroupFails pins the partial discovery
// case: a group the server refuses still leaves the served classes resolvable,
// while a total failure is reported.
func TestDiscoveryKinds__keepsTheIndexWhenOneGroupFails(t *testing.T) {
	partial := partialDiscovery{FakeDiscovery: &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}}}
	partial.Resources = []*metav1.APIResourceList{
		{GroupVersion: "kos.tsic.top/v1beta1", APIResources: []metav1.APIResource{{Name: "applications", Kind: "Application"}}},
	}
	resolve, err := DiscoveryKinds(partial)
	if err != nil {
		t.Fatalf("build the resolver from a partial discovery: %v", err)
	}
	if kind, ok := resolve("kos.tsic.top/v1beta1", "applications"); !ok || kind.Kind != "Application" {
		t.Fatalf("resolve applications = %+v, %t, want Application", kind, ok)
	}

	total := &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}}
	total.PrependReactor("get", "group", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("server unavailable")
	})
	if _, err := DiscoveryKinds(total); err == nil {
		t.Fatal("DiscoveryKinds succeeded on a failed discovery, want an error")
	}
}
