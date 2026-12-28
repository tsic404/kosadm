package releasepair

import (
	"encoding/json"
	"strings"
	"testing"
)

func validPairDocument() map[string]any {
	return map[string]any{
		"schemaVersion":     1,
		"releaseId":         "v0.1.0",
		"controlPlaneImage": "ghcr.io/tsic404/kos-control-plane@" + digestFilled("a"),
		"indexSha256":       hexFilled("b"),
		"cli": []any{map[string]any{
			"goos":   "linux",
			"goarch": "amd64",
			"asset":  "kosadm-v0.1.0-linux-amd64",
			"sha256": hexFilled("c"),
		}},
	}
}

func marshalDocument(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal document: %v", err)
	}
	return raw
}

func TestParsePair__acceptsTheFixedDocumentAndRoundTrips(t *testing.T) {
	raw := marshalDocument(t, validPairDocument())
	pair, err := ParsePair(raw)
	if err != nil {
		t.Fatalf("ParsePair: %v", err)
	}
	if pair.SchemaVersion != 1 || pair.ReleaseID != "v0.1.0" || pair.IndexSHA256 != hexFilled("b") {
		t.Fatalf("parsed pair = %+v", pair)
	}
	if got, ok := pair.Platform("linux", "amd64"); !ok || got.Asset != "kosadm-v0.1.0-linux-amd64" {
		t.Fatalf("pair platform lookup = %+v, %v", got, ok)
	}
	if _, ok := pair.Platform("linux", "arm64"); ok {
		t.Fatal("pair reports an undeclared platform")
	}
	if platforms := pair.Platforms(); len(platforms) != 1 || platforms[0] != linuxAMD64() {
		t.Fatalf("pair platforms = %v", platforms)
	}
	encoded, err := MarshalPair(pair)
	if err != nil {
		t.Fatalf("MarshalPair: %v", err)
	}
	reparsed, err := ParsePair(encoded)
	if err != nil {
		t.Fatalf("reparse marshalled pair: %v", err)
	}
	if reparsed.ReleaseID != pair.ReleaseID || reparsed.IndexSHA256 != pair.IndexSHA256 || len(reparsed.CLI) != 1 {
		t.Fatalf("round-tripped pair = %+v", reparsed)
	}
}

func TestParsePair__refusesMalformedOrIncompleteDocuments(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(document map[string]any)
		want   string
	}{
		{"missing schemaVersion", func(d map[string]any) { delete(d, "schemaVersion") }, "missing member"},
		{"extra member", func(d map[string]any) { d["extra"] = true }, "unexpected member"},
		{"schemaVersion two", func(d map[string]any) { d["schemaVersion"] = 2 }, "integer 1"},
		{"string schemaVersion", func(d map[string]any) { d["schemaVersion"] = "1" }, "not an integer"},
		{"fractional schemaVersion", func(d map[string]any) { d["schemaVersion"] = 1.5 }, "integer 1"},
		{"empty release id", func(d map[string]any) { d["releaseId"] = "" }, "releaseId"},
		{"release id with space", func(d map[string]any) { d["releaseId"] = "v 1" }, "releaseId"},
		{"control plane with tag", func(d map[string]any) {
			d["controlPlaneImage"] = "ghcr.io/tsic404/kos-control-plane:v0.1.0@" + digestFilled("a")
		}, "tag"},
		{"control plane in another repository", func(d map[string]any) {
			d["controlPlaneImage"] = "ghcr.io/attacker/kos-control-plane@" + digestFilled("a")
		}, "official control-plane repository"},
		{"control plane in a similarly named repository", func(d map[string]any) {
			d["controlPlaneImage"] = "ghcr.io/tsic404/kos-control-plane-other@" + digestFilled("a")
		}, "official control-plane repository"},
		{"control plane unpinned", func(d map[string]any) { d["controlPlaneImage"] = "ghcr.io/tsic404/kos-control-plane" }, "controlPlaneImage"},
		{"index sha uppercase", func(d map[string]any) { d["indexSha256"] = strings.ToUpper(hexFilled("b")) }, "indexSha256"},
		{"index sha short", func(d map[string]any) { d["indexSha256"] = hexFilled("b")[:63] }, "indexSha256"},
		{"empty cli", func(d map[string]any) { d["cli"] = []any{} }, "non-empty"},
		{"cli not array", func(d map[string]any) { d["cli"] = "linux" }, "non-empty"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			document := validPairDocument()
			testCase.mutate(document)
			if _, err := ParsePair(marshalDocument(t, document)); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("ParsePair error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestParsePair__refusesMalformedCLIEntries(t *testing.T) {
	cases := []struct {
		name  string
		entry map[string]any
		want  string
	}{
		{"missing asset", func() map[string]any {
			entry := validPairDocument()["cli"].([]any)[0].(map[string]any)
			delete(entry, "asset")
			return entry
		}(), "missing member"},
		{"extra member", func() map[string]any {
			entry := validPairDocument()["cli"].([]any)[0].(map[string]any)
			entry["size"] = 12
			return entry
		}(), "unexpected member"},
		{"unsupported platform", map[string]any{
			"goos": "windows", "goarch": "amd64", "asset": "kosadm-windows-amd64", "sha256": hexFilled("c"),
		}, "not supported"},
		{"asset path", map[string]any{
			"goos": "linux", "goarch": "amd64", "asset": "a/kosadm", "sha256": hexFilled("c"),
		}, "not an allowed"},
		{"reserved asset", map[string]any{
			"goos": "linux", "goarch": "amd64", "asset": "release-pair.json", "sha256": hexFilled("c"),
		}, "not an allowed"},
		{"short sha", map[string]any{
			"goos": "linux", "goarch": "amd64", "asset": "kosadm", "sha256": hexFilled("c")[:32],
		}, "sha256"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			document := validPairDocument()
			document["cli"] = []any{testCase.entry}
			if _, err := ParsePair(marshalDocument(t, document)); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("ParsePair error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestParsePair__refusesDuplicatePlatformsAndAssets(t *testing.T) {
	document := validPairDocument()
	document["cli"] = []any{
		map[string]any{"goos": "linux", "goarch": "amd64", "asset": "kosadm-a", "sha256": hexFilled("c")},
		map[string]any{"goos": "linux", "goarch": "amd64", "asset": "kosadm-b", "sha256": hexFilled("d")},
	}
	if _, err := ParsePair(marshalDocument(t, document)); err == nil || !strings.Contains(err.Error(), "duplicates platform") {
		t.Fatalf("duplicate platform error = %v", err)
	}
	document = validPairDocument()
	document["cli"] = []any{
		map[string]any{"goos": "linux", "goarch": "amd64", "asset": "kosadm-same", "sha256": hexFilled("c")},
		map[string]any{"goos": "linux", "goarch": "arm64", "asset": "kosadm-same", "sha256": hexFilled("d")},
	}
	if _, err := ParsePair(marshalDocument(t, document)); err == nil || !strings.Contains(err.Error(), "duplicates asset") {
		t.Fatalf("duplicate asset error = %v", err)
	}
}

func TestParsePair__refusesDuplicateAndTrailingJSON(t *testing.T) {
	raw := []byte(`{"schemaVersion":1,"schemaVersion":1,"releaseId":"v1","controlPlaneImage":"ghcr.io/tsic404/kos-control-plane@` + digestFilled("a") + `","indexSha256":"` + hexFilled("b") + `","cli":[]}`)
	if _, err := ParsePair(raw); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate key error = %v", err)
	}
	document := marshalDocument(t, validPairDocument())
	trailing := append(append([]byte(nil), document...), []byte(" []")...)
	if _, err := ParsePair(trailing); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatalf("trailing content error = %v", err)
	}
	if _, err := ParsePair([]byte{0xff}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("non-UTF8 error = %v", err)
	}
}

func TestControlPlaneDigest__acceptsOnlyTaglessPinnedReferences(t *testing.T) {
	if digest, err := ControlPlaneDigest("ghcr.io/tsic404/kos-control-plane@" + digestFilled("a")); err != nil || digest != digestFilled("a") {
		t.Fatalf("ControlPlaneDigest = %q, %v", digest, err)
	}
	cases := []string{
		"ghcr.io/tsic404/kos-control-plane:v0.1.0@" + digestFilled("a"),
		"ghcr.io/tsic404/kos-control-plane:v0.1.0",
		"ghcr.io/tsic404/kos-control-plane",
		"ghcr.io/tsic404/kos-control-plane@" + digestFilled("A"),
		"ghcr.io/tsic404/kos-control-plane@sha512:" + hexFilled("a"),
		"ghcr.io/tsic404/kos-control-plane@" + digestFilled("a") + "@" + digestFilled("b"),
		"ghcr.io/attacker/kos-control-plane@" + digestFilled("a"),
		"ghcr.io/tsic404/kos-control-plane-other@" + digestFilled("a"),
		"docker.io/tsic404/kos-control-plane@" + digestFilled("a"),
		"Not A Reference@" + digestFilled("a"),
	}
	for _, reference := range cases {
		if _, err := ControlPlaneDigest(reference); err == nil {
			t.Fatalf("ControlPlaneDigest(%q) succeeded, want error", reference)
		}
	}
}

func TestAssetName__includesReleaseAndPlatform(t *testing.T) {
	if got := AssetName("v0.1.0", linuxAMD64()); got != "kosadm-v0.1.0-linux-amd64" {
		t.Fatalf("AssetName = %q", got)
	}
	if got := AssetName("rc_1", linuxARM64()); got != "kosadm-rc_1-linux-arm64" {
		t.Fatalf("AssetName = %q", got)
	}
}
