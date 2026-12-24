package releasepair

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleasePairWorkflow__passesDispatchInputsThroughEnvNotShellText(t *testing.T) {
	path, err := filepath.Abs(filepath.Join("..", "..", ".github", "workflows", "release-pair.yml"))
	if err != nil {
		t.Fatalf("resolve workflow path: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read workflow: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	for index := 0; index < len(lines); index++ {
		trimmed := strings.TrimLeft(lines[index], " ")
		if !strings.HasPrefix(trimmed, "run:") {
			continue
		}
		runIndent := len(lines[index]) - len(trimmed)
		for cursor := index + 1; cursor < len(lines); cursor++ {
			line := lines[cursor]
			if strings.TrimSpace(line) == "" {
				continue
			}
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if indent <= runIndent {
				break
			}
			if strings.Contains(line, "${{") {
				t.Fatalf("workflow run block at line %d interpolates an expression into shell text: %q", index+1, line)
			}
		}
	}
	content := string(raw)
	for _, required := range []string{
		"RELEASE_ID: ${{ inputs.release_id }}",
		"CONTROL_PLANE_IMAGE: ${{ inputs.control_plane_image }}",
		"CANDIDATE_DIGEST: ${{ inputs.candidate_digest }}",
		"KOS_LEDGER_TOKEN: ${{ secrets.KOS_LEDGER_TOKEN }}",
		"--release-id \"$RELEASE_ID\"",
		"--control-plane-image \"$CONTROL_PLANE_IMAGE\"",
		"--candidate-digest \"$CANDIDATE_DIGEST\"",
		"fetch-depth: 0",
	} {
		if !strings.Contains(content, required) {
			t.Fatalf("workflow is missing %q", required)
		}
	}
	if strings.Count(content, "KOS_LEDGER_TOKEN: ${{ secrets.KOS_LEDGER_TOKEN }}") != 2 {
		t.Fatalf("workflow must pass KOS_LEDGER_TOKEN to both publish and promote")
	}
	if strings.Contains(content, "contents: write") {
		t.Fatal("workflow must not request contents write on the kosadm repository; the ledger uses KOS_LEDGER_TOKEN")
	}
}
