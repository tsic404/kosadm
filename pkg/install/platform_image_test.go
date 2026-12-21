package install

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/tsic404/kosd/pkg/approval"
)

func TestClassifyImageReference__separatesInvalidUnpinnedAndPinned(t *testing.T) {
	digest := digestOf("a")
	cases := []struct {
		name       string
		reference  string
		wantKind   ImageReferenceKind
		wantDigest string
	}{
		{name: "tag and digest", reference: "ghcr.io/kos/kos-control-plane:v1.2.3@" + digest, wantKind: ImageReferencePinned, wantDigest: digest},
		{name: "digest only", reference: "ghcr.io/kos/kos-control-plane@" + digest, wantKind: ImageReferencePinned, wantDigest: digest},
		{name: "long legal tag and digest", reference: "ghcr.io/" + strings.Repeat("a", 150) + ":" + strings.Repeat("b", 100) + "@" + digest, wantKind: ImageReferencePinned, wantDigest: digest},
		{name: "repository only", reference: "ghcr.io/kos/kos-control-plane", wantKind: ImageReferenceUnpinned},
		{name: "tag only", reference: "ghcr.io/kos/kos-control-plane:v1.2.3", wantKind: ImageReferenceUnpinned},
		{name: "long legal tag only", reference: "ghcr.io/" + strings.Repeat("a", 150) + ":" + strings.Repeat("b", 100), wantKind: ImageReferenceUnpinned},
		{name: "uppercase tag only", reference: "ghcr.io/kos/kos-control-plane:V1.2.3", wantKind: ImageReferenceUnpinned},
		{name: "whitespace", reference: "ghcr.io/kos/kos-control-plane@" + digest + " ", wantKind: ImageReferenceInvalid},
		{name: "blank", reference: "   ", wantKind: ImageReferenceInvalid},
		{name: "empty repository", reference: "@" + digest, wantKind: ImageReferenceInvalid},
		{name: "multiple at signs", reference: "ghcr.io/a@" + digest + "@" + digest, wantKind: ImageReferenceInvalid},
		{name: "empty digest", reference: "ghcr.io/kos/kos-control-plane@", wantKind: ImageReferenceInvalid},
		{name: "non sha256 algorithm", reference: "ghcr.io/kos/kos-control-plane@sha512:" + strings.Repeat("a", 64), wantKind: ImageReferenceInvalid},
		{name: "63 hex digits", reference: "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("a", 63), wantKind: ImageReferenceInvalid},
		{name: "65 hex digits", reference: "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("a", 65), wantKind: ImageReferenceInvalid},
		{name: "uppercase hex", reference: "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("A", 64), wantKind: ImageReferenceInvalid},
		{name: "non hex", reference: "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("a", 63) + "g", wantKind: ImageReferenceInvalid},
		{name: "invalid repository without digest", reference: "ghcr.io/KOS/kos-control-plane", wantKind: ImageReferenceInvalid},
		{name: "invalid repository with digest", reference: "ghcr.io/KOS/kos-control-plane@" + digest, wantKind: ImageReferenceInvalid},
		{name: "repository path at length limit with registry", reference: "ghcr.io/" + strings.Repeat("a", 255), wantKind: ImageReferenceUnpinned},
		{name: "repository path at length limit with registry and digest", reference: "ghcr.io/" + strings.Repeat("a", 255) + "@" + digest, wantKind: ImageReferencePinned, wantDigest: digest},
		{name: "tagged repository path at length limit with registry", reference: "ghcr.io/" + strings.Repeat("a", 255) + ":v1", wantKind: ImageReferenceUnpinned},
		{name: "repository path over length limit with registry", reference: "ghcr.io/" + strings.Repeat("a", 256), wantKind: ImageReferenceInvalid},
		{name: "repository path over length limit with registry and digest", reference: "ghcr.io/" + strings.Repeat("a", 256) + "@" + digest, wantKind: ImageReferenceInvalid},
		{name: "tagged repository path over length limit with registry", reference: "ghcr.io/" + strings.Repeat("a", 256) + ":v1", wantKind: ImageReferenceInvalid},
		{name: "invalid tag character", reference: "ghcr.io/kos/kos-control-plane:bad!tag", wantKind: ImageReferenceInvalid},
		{name: "invalid tag character with digest", reference: "ghcr.io/kos/kos-control-plane:bad!tag@" + digest, wantKind: ImageReferenceInvalid},
		{name: "tag over length limit", reference: "ghcr.io/kos/kos-control-plane:" + strings.Repeat("b", 129), wantKind: ImageReferenceInvalid},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			kind, gotDigest := ClassifyImageReference(testCase.reference)
			if kind != testCase.wantKind || gotDigest != testCase.wantDigest {
				t.Fatalf("ClassifyImageReference(%q) = (%v, %q), want (%v, %q)",
					testCase.reference, kind, gotDigest, testCase.wantKind, testCase.wantDigest)
			}
			if got := ImageReferenceDigest(testCase.reference); got != testCase.wantDigest {
				t.Fatalf("ImageReferenceDigest(%q) = %q, want %q", testCase.reference, got, testCase.wantDigest)
			}
		})
	}
}

func TestUpgradeTargetImageDigest__readsTheRenderedControlPlaneTemplate(t *testing.T) {
	target := digestOf("a")
	plan := Plan{
		Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner",
		Image: "ghcr.io/kos/kos-control-plane:v1.2.3@" + target,
	}
	if got := UpgradeTargetImageDigest(plan); got != target {
		t.Fatalf("UpgradeTargetImageDigest = %q, want %q", got, target)
	}
	documents, err := Render(plan)
	if err != nil {
		t.Fatalf("render plan: %v", err)
	}
	var image string
	for _, document := range documents {
		if document.Object.GetKind() != "Deployment" || document.Object.GetName() != ControlPlaneName {
			continue
		}
		containers, found, err := unstructured.NestedSlice(document.Object.Object, "spec", "template", "spec", "containers")
		if err != nil || !found || len(containers) != 1 {
			t.Fatalf("control-plane containers = %v (%v), want one", containers, err)
		}
		container := containers[0].(map[string]any)
		if name, _ := container["name"].(string); name != ControlPlaneName {
			t.Fatalf("control-plane container name = %q, want %s", name, ControlPlaneName)
		}
		image, _ = container["image"].(string)
	}
	if image != plan.Image {
		t.Fatalf("rendered control-plane image = %q, want %q", image, plan.Image)
	}
	unpinned := plan
	unpinned.Image = "ghcr.io/kos/kos-control-plane:v1.2.3"
	if got := UpgradeTargetImageDigest(unpinned); got != "" {
		t.Fatalf("UpgradeTargetImageDigest(unpinned) = %q, want empty", got)
	}
}

func TestPreflightSharedClassDeleteApprovals__capabilityFollowsTheRenderedTarget(t *testing.T) {
	supported := digestOf("a")
	unsupported := digestOf("b")
	missing := digestOf("d")
	index := ParseCapabilityIndex(capabilitiesJSON(t,
		capabilityRecord(supported, true), capabilityRecord(unsupported, false)))
	validLedger := validLedgerData(t, "1", []approval.Entry{}, map[string]string{}, []approval.Diagnostic{})
	zeroLedger := validLedgerData(t, "0", []approval.Entry{}, map[string]string{}, []approval.Diagnostic{})
	entryFile := filepath.Join(t.TempDir(), "entry.json")
	entry := approvalEntry("shop", "demo-widgets", "widgets", "widgets", supported)
	encoded, err := json.Marshal([]approval.Entry{entry})
	if err != nil {
		t.Fatalf("encode entry: %v", err)
	}
	if err := os.WriteFile(entryFile, encoded, 0o600); err != nil {
		t.Fatalf("write entry file: %v", err)
	}
	emptyFile := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyFile, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}

	t.Run("unsupported running deployment with a supported target passes", func(t *testing.T) {
		kube, dynamic := approvalClients(t, approvalDeployment("ghcr.io/kos/kos-control-plane@"+unsupported), validLedger)
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/kos/kos-control-plane:v2@" + supported}
		got, status, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if status.ControllerImageDigest != unsupported || status.ControllerSupport != ControllerUnsupported {
			t.Fatalf("status = %+v, want the running deployment digest %s reported unsupported", status, unsupported)
		}
		if got.ApprovalArgument != `{"revision":"1","entries":[]}` {
			t.Fatalf("argument = %q, want the target-supported revision 1 argument", got.ApprovalArgument)
		}
	})

	for _, testCase := range []struct {
		name   string
		target string
	}{
		{name: "missing from the index", target: missing},
		{name: "explicitly unsupported", target: unsupported},
	} {
		t.Run("supported current refuses a target "+testCase.name+" even without approvals", func(t *testing.T) {
			kube, dynamic := approvalClients(t, approvalDeployment("ghcr.io/kos/kos-control-plane@"+supported), zeroLedger)
			kubeFrom, dynamicFrom := len(kube.Actions()), len(dynamic.Actions())
			plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/kos/kos-control-plane@" + testCase.target}
			_, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index)
			if err == nil || !strings.Contains(err.Error(), approval.CodeUnsupported) {
				t.Fatalf("target %s without approvals = %v, want %s", testCase.target, err, approval.CodeUnsupported)
			}
			if writes := clusterWrites(kube, dynamic, kubeFrom, dynamicFrom); writes != 0 {
				t.Fatalf("refused target wrote %d cluster objects", writes)
			}
		})
		t.Run("supported current refuses a target "+testCase.name+" when an argument would render", func(t *testing.T) {
			kube, dynamic := approvalClients(t, approvalDeployment("ghcr.io/kos/kos-control-plane@"+supported), zeroLedger)
			kubeFrom, dynamicFrom := len(kube.Actions()), len(dynamic.Actions())
			plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/kos/kos-control-plane@" + testCase.target, Applications: []string{"shop"}}
			_, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, true, entryFile, true, index)
			if err == nil || !strings.Contains(err.Error(), approval.CodeUnsupported) {
				t.Fatalf("target %s with approvals = %v, want %s", testCase.target, err, approval.CodeUnsupported)
			}
			if writes := clusterWrites(kube, dynamic, kubeFrom, dynamicFrom); writes != 0 {
				t.Fatalf("refused target wrote %d cluster objects", writes)
			}
		})
	}

	t.Run("switching back to a supported target passes", func(t *testing.T) {
		kube, dynamic := approvalClients(t, approvalDeployment("ghcr.io/kos/kos-control-plane@"+supported), zeroLedger)
		plan := Plan{Mode: ModeExisting, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/kos/kos-control-plane@" + supported}
		if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index); err != nil {
			t.Fatalf("supported target after refusal: %v", err)
		}
	})

	t.Run("external does not gate on a target missing from the index", func(t *testing.T) {
		kube, dynamic := approvalClients(t, nil, nil)
		kubeFrom, dynamicFrom := len(kube.Actions()), len(dynamic.Actions())
		plan := Plan{Mode: ModeExternal, Namespace: DefaultNamespace, Owner: "owner", Image: "ghcr.io/kos/kos-control-plane@" + missing, Applications: []string{"shop"}}
		if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, false, "", true, index); err != nil {
			t.Fatalf("external omitted approvals with a missing index target: %v", err)
		}
		if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, true, emptyFile, true, index); err != nil {
			t.Fatalf("external empty approvals with a missing index target: %v", err)
		}
		if _, _, err := PreflightSharedClassDeleteApprovals(context.Background(), kube, dynamic, plan, true, entryFile, true, index); err == nil || !strings.Contains(err.Error(), approval.CodeUnsupported) {
			t.Fatalf("external non-empty approvals = %v, want %s", err, approval.CodeUnsupported)
		}
		if writes := clusterWrites(kube, dynamic, kubeFrom, dynamicFrom); writes != 0 {
			t.Fatalf("external preflight wrote %d cluster objects", writes)
		}
	})
}
