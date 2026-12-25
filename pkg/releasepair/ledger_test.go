package releasepair

import (
	"errors"
	"strings"
	"testing"
)

func TestParseLedger__acceptsEmptyAndOrderedRecords(t *testing.T) {
	empty, err := ParseLedger([]byte(`{"schemaVersion":1,"releases":[]}`))
	if err != nil {
		t.Fatalf("ParseLedger empty: %v", err)
	}
	if len(empty.Releases) != 0 {
		t.Fatalf("empty ledger releases = %+v", empty.Releases)
	}
	if _, found := empty.Tip(); found {
		t.Fatal("empty ledger reports a tip")
	}
	if raw, err := MarshalLedger(empty); err != nil || string(raw) != `{"schemaVersion":1,"releases":[]}` {
		t.Fatalf("marshal empty ledger = %q, %v", raw, err)
	}

	raw := ledgerBytes(t,
		Release{ReleaseID: "v0.1.0", PairDigest: digestFilled("a")},
		Release{ReleaseID: "v0.2.0", PairDigest: digestFilled("b")},
	)
	ledger, err := ParseLedger(raw)
	if err != nil {
		t.Fatalf("ParseLedger: %v", err)
	}
	if len(ledger.Releases) != 2 {
		t.Fatalf("releases = %+v", ledger.Releases)
	}
	if bound, found := ledger.Find("v0.1.0"); !found || bound != digestFilled("a") {
		t.Fatalf("Find(v0.1.0) = %q, %v", bound, found)
	}
	if _, found := ledger.Find("missing"); found {
		t.Fatal("Find(missing) found a record")
	}
	if tip, found := ledger.Tip(); !found || tip.ReleaseID != "v0.2.0" || tip.PairDigest != digestFilled("b") {
		t.Fatalf("Tip() = %+v, %v", tip, found)
	}
}

func TestParseLedger__refusesMalformedOrAmbiguousRecords(t *testing.T) {
	valid := `{"schemaVersion":1,"releases":[{"releaseId":"v1","pairDigest":"` + digestFilled("a") + `"}]}`
	if _, err := ParseLedger([]byte(valid)); err != nil {
		t.Fatalf("valid ledger refused: %v", err)
	}
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"missing releases", `{"schemaVersion":1}`, "missing member"},
		{"extra member", `{"schemaVersion":1,"releases":[],"extra":true}`, "unexpected member"},
		{"schemaVersion two", `{"schemaVersion":2,"releases":[]}`, "integer 1"},
		{"releases not array", `{"schemaVersion":1,"releases":{}}`, "not an array"},
		{"entry missing digest", `{"schemaVersion":1,"releases":[{"releaseId":"v1"}]}`, "missing member"},
		{"entry extra field", `{"schemaVersion":1,"releases":[{"releaseId":"v1","pairDigest":"` + digestFilled("a") + `","tag":"x"}]}`, "unexpected member"},
		{"bad release id", `{"schemaVersion":1,"releases":[{"releaseId":"v 1","pairDigest":"` + digestFilled("a") + `"}]}`, "releaseId"},
		{"bad pair digest", `{"schemaVersion":1,"releases":[{"releaseId":"v1","pairDigest":"` + hexFilled("a") + `"}]}`, "pairDigest"},
		{"duplicate release id", `{"schemaVersion":1,"releases":[{"releaseId":"v1","pairDigest":"` + digestFilled("a") + `"},{"releaseId":"v1","pairDigest":"` + digestFilled("b") + `"}]}`, "more than once"},
		{"duplicate key", `{"schemaVersion":1,"schemaVersion":1,"releases":[]}`, "duplicate"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := ParseLedger([]byte(testCase.raw)); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("ParseLedger error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestAppendRelease__preservesEarlierEntriesAndDetectsConflicts(t *testing.T) {
	base, err := ParseLedger([]byte(`{"schemaVersion":1,"releases":[{"releaseId":"v0.1.0","pairDigest":"` + digestFilled("a") + `"}]}`))
	if err != nil {
		t.Fatalf("parse base ledger: %v", err)
	}
	next, changed, err := AppendRelease(base, "v0.2.0", digestFilled("b"))
	if err != nil || !changed {
		t.Fatalf("AppendRelease = %v, %v", changed, err)
	}
	if len(next.Releases) != 2 || next.Releases[0] != base.Releases[0] || next.Releases[1].ReleaseID != "v0.2.0" {
		t.Fatalf("appended ledger = %+v", next.Releases)
	}
	if len(base.Releases) != 1 {
		t.Fatal("AppendRelease mutated the input ledger")
	}

	same, changed, err := AppendRelease(next, "v0.1.0", digestFilled("a"))
	if err != nil || changed {
		t.Fatalf("idempotent append changed = %v, err = %v", changed, err)
	}
	if len(same.Releases) != 2 {
		t.Fatalf("idempotent append grew the ledger: %+v", same.Releases)
	}

	_, _, err = AppendRelease(next, "v0.1.0", digestFilled("c"))
	var conflict ReleaseIDConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("conflicting append error = %v, want ReleaseIDConflictError", err)
	}
	if conflict.ExistingDigest != digestFilled("a") || conflict.NewDigest != digestFilled("c") {
		t.Fatalf("conflict = %+v", conflict)
	}
	if !strings.Contains(err.Error(), "ReleaseIdConflict") {
		t.Fatalf("conflict message = %q", err.Error())
	}

	if _, _, err := AppendRelease(next, "bad id", digestFilled("d")); err == nil {
		t.Fatal("invalid releaseId accepted")
	}
	if _, _, err := AppendRelease(next, "v0.3.0", "not-a-digest"); err == nil {
		t.Fatal("invalid pairDigest accepted")
	}
}

func TestAppendRelease__preservesExistingEntrySerializationAndOrder(t *testing.T) {
	existing := `{ "pairDigest" : "` + digestFilled("a") + `" , "releaseId" : "v0.1.0" }`
	base, err := ParseLedger([]byte(`{"schemaVersion":1,"releases":[` + existing + `]}`))
	if err != nil {
		t.Fatalf("parse base ledger: %v", err)
	}
	next, changed, err := AppendRelease(base, "v0.2.0", digestFilled("b"))
	if err != nil || !changed {
		t.Fatalf("AppendRelease = %v, %v", changed, err)
	}
	marshalled, err := MarshalLedger(next)
	if err != nil {
		t.Fatalf("MarshalLedger: %v", err)
	}
	want := `{"schemaVersion":1,"releases":[` + existing + `,{"releaseId":"v0.2.0","pairDigest":"` + digestFilled("b") + `"}]}`
	if string(marshalled) != want {
		t.Fatalf("marshalled ledger = %s\nwant %s", marshalled, want)
	}
	parsed, err := ParseLedger(marshalled)
	if err != nil {
		t.Fatalf("parse appended ledger: %v", err)
	}
	if len(parsed.Releases) != 2 || parsed.Releases[0].ReleaseID != "v0.1.0" || parsed.Releases[1].ReleaseID != "v0.2.0" {
		t.Fatalf("appended releases = %+v", parsed.Releases)
	}
}
