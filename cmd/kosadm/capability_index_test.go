package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/tsic404/kosadm/pkg/install"
)

// failingWriter refuses every write, so the command's output error path runs.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write refused")
}

// TestCapabilityIndex__writesTheEmbeddedDocumentBytesUnchanged pins ADM-C-73:
// the exported document is the raw embedded bytes, not a re-serialisation, and
// the command needs neither cluster access nor installation inputs.
func TestCapabilityIndex__writesTheEmbeddedDocumentBytesUnchanged(t *testing.T) {
	embeddedPath, err := filepath.Abs("../../pkg/install/capability_index.json")
	if err != nil {
		t.Fatalf("resolve embedded index path: %v", err)
	}
	embedded, err := os.ReadFile(embeddedPath)
	if err != nil {
		t.Fatalf("read embedded index: %v", err)
	}
	command := &cli{
		loadConfig: func(string) (*rest.Config, error) {
			t.Fatal("capability-index must not read kubeconfig")
			return nil, nil
		},
	}
	command.capabilityDocument = install.EmbeddedCapabilityIndexDocument

	code, stdout, stderr := runCommand(t, command, "capability-index", "--output", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("code = %d, stderr = %q, want success without stderr", code, stderr)
	}
	if stdout != string(embedded) {
		t.Fatalf("stdout differed from the embedded file bytes:\n got %q\nwant %q", stdout, string(embedded))
	}
	if !strings.HasPrefix(stdout, "[\n  {\n") || !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("stdout is not the original pretty-printed document with its newline: %q", stdout)
	}
	var records []map[string]any
	if err := json.Unmarshal([]byte(stdout), &records); err != nil {
		t.Fatalf("exported document is not JSON: %v", err)
	}
	if len(records) == 0 {
		t.Fatal("exported document carries no capability record")
	}
}

// TestCapabilityIndex__refusesOtherOutputShapes pins the command surface: only
// --output json writes anything.
func TestCapabilityIndex__refusesOtherOutputShapes(t *testing.T) {
	called := false
	command := &cli{capabilityDocument: func() ([]byte, error) {
		called = true
		return []byte("[]"), nil
	}}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"missing output", []string{"capability-index"}, "json"},
		{"unsupported output", []string{"capability-index", "--output", "yaml"}, "json"},
		{"positional argument", []string{"capability-index", "--output", "json", "extra"}, "no arguments"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			code, stdout, stderr := runCommand(t, command, testCase.args...)
			if code != 2 {
				t.Fatalf("code = %d, want 2", code)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want empty", stdout)
			}
			if !strings.Contains(stderr, testCase.want) {
				t.Fatalf("stderr = %q, want it to mention %q", stderr, testCase.want)
			}
		})
	}
	if called {
		t.Fatal("the command read the index despite an invalid command shape")
	}
}

// TestCapabilityIndex__reportsUnavailableWithEmptyStdout pins the failure
// shape ADM-C-73 names for a missing or unparseable embedded index.
func TestCapabilityIndex__reportsUnavailableWithEmptyStdout(t *testing.T) {
	command := &cli{capabilityDocument: func() ([]byte, error) {
		return nil, errors.New("embedded index missing")
	}}
	code, stdout, stderr := runCommand(t, command, "capability-index", "--output", "json")
	if code == 0 {
		t.Fatal("code = 0, want non-zero when the embedded index is unavailable")
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, install.CapabilityIndexUnavailable) {
		t.Fatalf("stderr = %q, want %s", stderr, install.CapabilityIndexUnavailable)
	}
}

// TestCapabilityIndex__ignoresAnExternalIndexFile pins the single authoritative
// source: a same-named file in the working directory or an environment pointer
// cannot change the exported document.
func TestCapabilityIndex__ignoresAnExternalIndexFile(t *testing.T) {
	embeddedPath, err := filepath.Abs("../../pkg/install/capability_index.json")
	if err != nil {
		t.Fatalf("resolve embedded index path: %v", err)
	}
	embedded, err := os.ReadFile(embeddedPath)
	if err != nil {
		t.Fatalf("read embedded index: %v", err)
	}
	directory := t.TempDir()
	external := []byte(`[{"digest":"sha256:` + strings.Repeat("a", 64) + `","shared-class-delete-approvals/v1":true}]`)
	if err := os.WriteFile(filepath.Join(directory, "capability_index.json"), external, 0o600); err != nil {
		t.Fatalf("write external index: %v", err)
	}
	t.Chdir(directory)
	t.Setenv("KOSADM_CAPABILITY_INDEX", filepath.Join(directory, "capability_index.json"))

	code, stdout, stderr := runCommand(t, newCLI(), "capability-index", "--output", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("code = %d, stderr = %q", code, stderr)
	}
	if stdout != string(embedded) {
		t.Fatalf("external index file changed the export:\n got %q\nwant %q", stdout, string(embedded))
	}
}

// TestCapabilityIndex__failsWhenStdoutCannotBeWritten keeps a broken stream
// from looking like a successful export.
func TestCapabilityIndex__failsWhenStdoutCannotBeWritten(t *testing.T) {
	command := &cli{capabilityDocument: func() ([]byte, error) { return []byte("[]"), nil }}
	var stderr bytes.Buffer
	code := command.main([]string{"capability-index", "--output", "json"}, failingWriter{}, &stderr)
	if code == 0 {
		t.Fatal("code = 0, want non-zero when stdout refuses the write")
	}
	if !strings.Contains(stderr.String(), "write capability index") {
		t.Fatalf("stderr = %q, want the write failure", stderr.String())
	}
}
