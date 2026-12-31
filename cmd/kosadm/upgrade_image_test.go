package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosd/pkg/approval"
)

func upgradeImageDigest(character string) string {
	return "sha256:" + strings.Repeat(character, 64)
}

func upgradeImageBaseArgs() []string {
	return []string{
		"upgrade", "platform",
		"--definitions", "definitions",
		"--installed-framework", "kos.tsic.top/v1beta1",
	}
}

// upgradeImageGuardCommand wires a command whose cluster inputs fail if they
// are touched, so a case can prove an input error was decided before reading.
func upgradeImageGuardCommand(t *testing.T) (*cli, *int) {
	t.Helper()
	touches := 0
	command := &cli{
		loadConfig: func(string) (*rest.Config, error) {
			touches++
			return nil, errors.New("kubeconfig read before the image input was judged")
		},
		newClients: func(*rest.Config) (clients, error) {
			touches++
			return clients{}, errors.New("clients built before the image input was judged")
		},
		definitions: func(string) (install.DefinitionSource, error) {
			touches++
			return nil, errors.New("definitions read before the image input was judged")
		},
		capabilityIndex: func() install.CapabilityIndex {
			touches++
			return install.CapabilityIndex{}
		},
	}
	return command, &touches
}

const upgradeExternalControlPlaneKubeconfig = "control-plane.kubeconfig"

var platformUpgradeImageCodes = []string{
	install.PlatformUpgradeImageRequired,
	install.PlatformUpgradeImageInvalid,
	install.PlatformUpgradeImageDigestRequired,
}

// upgradeImageFixtureCounters records every input a platform upgrade can read
// before the approval preflight, including both clusters of the external form.
type upgradeImageFixtureCounters struct {
	managedLoads     int
	managedClients   int
	definitionsReads int
	indexReads       int
	controlLoads     int
	controlRequests  int
	controlWrites    int
}

// newUpgradeImageFixture wires the real command over one fake managed cluster
// and, for the external form, an HTTP control-plane cluster. The control-plane
// cluster answers NewCluster's discovery and ServedDatabase's read-only
// deployment lookup, so a valid external image can reach its preflight while
// an input error leaves both clusters untouched.
func newUpgradeImageFixture(t *testing.T, external bool) (*commandFakes, *upgradeImageFixtureCounters) {
	t.Helper()
	fakes := newRunCommand(t)
	if !external {
		seedUpgradeIdentityState(t, fakes)
	}
	counters := &upgradeImageFixtureCounters{}
	var controlServer *httptest.Server
	if external {
		controlServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counters.controlRequests++
			if r.Method != http.MethodGet {
				counters.controlWrites++
				http.Error(w, "unexpected write to the control-plane cluster", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/apis/apiextensions.k8s.io/v1/customresourcedefinitions":
				_, _ = w.Write([]byte(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinitionList","items":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"not found","reason":"NotFound","code":404}`))
			}
		}))
		t.Cleanup(controlServer.Close)
	}
	originalLoad := fakes.command.loadConfig
	fakes.command.loadConfig = func(path string) (*rest.Config, error) {
		if external && path == upgradeExternalControlPlaneKubeconfig {
			counters.controlLoads++
			return &rest.Config{Host: controlServer.URL}, nil
		}
		counters.managedLoads++
		return originalLoad(path)
	}
	originalClients := fakes.command.newClients
	fakes.command.newClients = func(config *rest.Config) (clients, error) {
		counters.managedClients++
		return originalClients(config)
	}
	originalDefinitions := fakes.command.definitions
	fakes.command.definitions = func(path string) (install.DefinitionSource, error) {
		counters.definitionsReads++
		return originalDefinitions(path)
	}
	fakes.command.capabilityIndex = func() install.CapabilityIndex {
		counters.indexReads++
		return install.ParseCapabilityIndex([]byte("{"))
	}
	return fakes, counters
}

func upgradeImageArgsForForm(external bool, imageArgs ...string) []string {
	args := upgradeImageBaseArgs()
	if external {
		args = append(args, "--external", "--control-plane-kubeconfig", upgradeExternalControlPlaneKubeconfig)
	}
	return append(args, imageArgs...)
}

func assertUpgradeImageInputsUntouched(t *testing.T, counters *upgradeImageFixtureCounters, fakes *commandFakes, actionsBefore int) {
	t.Helper()
	if *counters != (upgradeImageFixtureCounters{}) {
		t.Fatalf("the refused image touched inputs: %+v, want none", *counters)
	}
	if got := totalActions(fakes); got != actionsBefore {
		t.Fatalf("the refused image made %d API calls, want none", got-actionsBefore)
	}
}

func TestRunUpgradePlatform__imageInputsFailWithTheirOwnFixedCodes(t *testing.T) {
	digest := upgradeImageDigest("a")
	valid := "ghcr.io/kos/kos-control-plane@" + digest
	validOther := "ghcr.io/kos/kos-control-plane:other@" + digest
	longTagOnly := "ghcr.io/" + strings.Repeat("a", 150) + ":" + strings.Repeat("b", 100)
	atLimitRepository := "ghcr.io/" + strings.Repeat("a", 255)
	overLimitRepository := "ghcr.io/" + strings.Repeat("a", 256)
	cases := []struct {
		name     string
		imageArg []string
		wantCode string
	}{
		{name: "omitted", wantCode: install.PlatformUpgradeImageRequired},
		{name: "empty separate value", imageArg: []string{"--image", ""}, wantCode: install.PlatformUpgradeImageRequired},
		{name: "empty assigned value", imageArg: []string{"--image="}, wantCode: install.PlatformUpgradeImageRequired},
		{name: "bare option", imageArg: []string{"--image"}, wantCode: install.PlatformUpgradeImageRequired},
		{name: "repository only", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane"}, wantCode: install.PlatformUpgradeImageDigestRequired},
		{name: "tag only", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane:v1.2.3"}, wantCode: install.PlatformUpgradeImageDigestRequired},
		{name: "long legal tag only", imageArg: []string{"--image", longTagOnly}, wantCode: install.PlatformUpgradeImageDigestRequired},
		{name: "repository path at length limit with registry", imageArg: []string{"--image", atLimitRepository}, wantCode: install.PlatformUpgradeImageDigestRequired},
		{name: "tagged repository path at length limit with registry", imageArg: []string{"--image", atLimitRepository + ":v1"}, wantCode: install.PlatformUpgradeImageDigestRequired},
		{name: "invalid repository without digest", imageArg: []string{"--image", "ghcr.io/KOS/kos-control-plane"}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "invalid repository with digest", imageArg: []string{"--image", "ghcr.io/KOS/kos-control-plane@" + digest}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "empty repository", imageArg: []string{"--image", "@" + digest}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "whitespace value", imageArg: []string{"--image", "   "}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "whitespace inside reference", imageArg: []string{"--image", "ghcr.io/kos /kos-control-plane@" + digest}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "multiple at signs", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane@" + digest + "@" + digest}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "empty digest", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane@"}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "non sha256 algorithm", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane@sha512:" + strings.Repeat("a", 64)}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "63 hex digits", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("a", 63)}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "65 hex digits", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("a", 65)}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "uppercase hex digest", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("A", 64)}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "non hex digest", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane@sha256:" + strings.Repeat("a", 63) + "g"}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "repository name over length limit", imageArg: []string{"--image", overLimitRepository}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "repository name over length limit with digest", imageArg: []string{"--image", overLimitRepository + "@" + digest}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "tagged repository name over length limit", imageArg: []string{"--image", overLimitRepository + ":v1"}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "invalid tag character", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane:bad!tag"}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "invalid tag character with digest", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane:bad!tag@" + digest}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "tag over length limit", imageArg: []string{"--image", "ghcr.io/kos/kos-control-plane:" + strings.Repeat("b", 129)}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "repeated valid values", imageArg: []string{"--image", valid, "--image", validOther}, wantCode: install.PlatformUpgradeImageInvalid},
		{name: "repeated with empty value", imageArg: []string{"--image", valid, "--image="}, wantCode: install.PlatformUpgradeImageInvalid},
	}
	for _, form := range []struct {
		name     string
		external bool
	}{
		{name: "same cluster"},
		{name: "external", external: true},
	} {
		for _, testCase := range cases {
			t.Run(form.name+"/"+testCase.name, func(t *testing.T) {
				fakes, counters := newUpgradeImageFixture(t, form.external)
				actionsBefore := totalActions(fakes)
				args := upgradeImageArgsForForm(form.external, testCase.imageArg...)
				code, stdout, stderr := runCommand(t, fakes.command, args...)
				if code != 2 {
					t.Fatalf("upgrade = %d, stdout %q, stderr %q; want exit 2", code, stdout, stderr)
				}
				if !strings.Contains(stderr, testCase.wantCode) || !strings.Contains(stderr, "--image") {
					t.Fatalf("stderr = %q, want %s and --image", stderr, testCase.wantCode)
				}
				for _, other := range platformUpgradeImageCodes {
					if other != testCase.wantCode && strings.Contains(stderr, other) {
						t.Fatalf("stderr = %q carries %s too; want only the first code %s", stderr, other, testCase.wantCode)
					}
				}
				assertUpgradeImageInputsUntouched(t, counters, fakes, actionsBefore)
			})
		}
	}
}

func TestRunUpgradePlatform__imageValidationRunsAfterShapeAndBeforeApprovalClusterOrIndexInputs(t *testing.T) {
	digest := upgradeImageDigest("a")
	validImage := "ghcr.io/kos/kos-control-plane@" + digest
	validOther := "ghcr.io/kos/kos-control-plane:other@" + digest
	invalidTagOnly := "ghcr.io/kos/kos-control-plane:v1.2.3"
	// A repeated --image is refused by ADM-C-72 yet leaves the last value as
	// a valid digest-pinned target, so a run that skipped the image check
	// would reach the downstream ledger, approval-file and index reads. The
	// paired fixtures below use it as the invalid control.
	invalidRepeated := []string{"--image", validImage, "--image", validOther}
	validSingle := []string{"--image", validImage}

	t.Run("command shape check precedes the image check", func(t *testing.T) {
		command, touches := upgradeImageGuardCommand(t)
		code, _, stderr := runCommand(t, command, "upgrade", "platform", "--image", invalidTagOnly)
		if code != 2 || !strings.Contains(stderr, "--definitions is required") || strings.Contains(stderr, "PlatformUpgradeImage") {
			t.Fatalf("command = %d, stderr %q; want the shape error before the image error", code, stderr)
		}
		if *touches != 0 {
			t.Fatalf("the refused shape touched %d inputs", *touches)
		}
	})

	t.Run("flag syntax error precedes the image check", func(t *testing.T) {
		command, touches := upgradeImageGuardCommand(t)
		args := append(upgradeImageBaseArgs(), "--image", invalidTagOnly, "--not-a-flag")
		code, _, stderr := runCommand(t, command, args...)
		if code != 2 || !strings.Contains(stderr, "not-a-flag") || strings.Contains(stderr, "PlatformUpgradeImage") {
			t.Fatalf("command = %d, stderr %q; want the syntax error before the image error", code, stderr)
		}
		if *touches != 0 {
			t.Fatalf("the refused syntax touched %d inputs", *touches)
		}
	})

	t.Run("bare ordinary options keep their missing-argument error before the image check", func(t *testing.T) {
		cases := []struct {
			name     string
			external bool
			args     []string
		}{
			{
				name: "same-cluster valid image with bare kubeconfig",
				args: append(upgradeImageBaseArgs(), "--image", validImage, "--kubeconfig"),
			},
			{
				name: "same-cluster invalid image with bare kubeconfig",
				args: append(upgradeImageBaseArgs(), "--image", invalidTagOnly, "--kubeconfig"),
			},
			{
				name:     "external invalid image with bare control-plane-kubeconfig",
				external: true,
				args: []string{
					"upgrade", "platform",
					"--definitions", "definitions",
					"--installed-framework", "kos.tsic.top/v1beta1",
					"--external",
					"--image", invalidTagOnly,
					"--control-plane-kubeconfig",
				},
			},
		}
		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				fakes, counters := newUpgradeImageFixture(t, testCase.external)
				actionsBefore := totalActions(fakes)
				code, _, stderr := runCommand(t, fakes.command, testCase.args...)
				if code != 2 || !strings.Contains(stderr, "kubeconfig") || !strings.Contains(stderr, "argument") {
					t.Fatalf("command = %d, stderr %q; want the missing-argument syntax error", code, stderr)
				}
				for _, imageCode := range platformUpgradeImageCodes {
					if strings.Contains(stderr, imageCode) {
						t.Fatalf("stderr = %q carries %s; want the syntax error first", stderr, imageCode)
					}
				}
				if strings.Contains(stderr, approval.CodeInvalid) {
					t.Fatalf("stderr = %q carries %s; want the syntax error first", stderr, approval.CodeInvalid)
				}
				assertUpgradeImageInputsUntouched(t, counters, fakes, actionsBefore)
			})
		}
	})

	t.Run("image error precedes the C-71 approval flag check", func(t *testing.T) {
		command, touches := upgradeImageGuardCommand(t)
		args := append(upgradeImageBaseArgs(), "--image", invalidTagOnly, "--shared-class-delete-approvals")
		code, _, stderr := runCommand(t, command, args...)
		if code != 2 || !strings.Contains(stderr, install.PlatformUpgradeImageDigestRequired) || strings.Contains(stderr, approval.CodeInvalid) {
			t.Fatalf("command = %d, stderr %q; want the image code before %s", code, stderr, approval.CodeInvalid)
		}
		if *touches != 0 {
			t.Fatalf("the refused image touched %d inputs", *touches)
		}
	})

	t.Run("the C-71 approval flag check runs once the image is valid", func(t *testing.T) {
		command, touches := upgradeImageGuardCommand(t)
		args := append(upgradeImageBaseArgs(), "--image", validImage, "--shared-class-delete-approvals")
		code, _, stderr := runCommand(t, command, args...)
		if code == 0 || !strings.Contains(stderr, approval.CodeInvalid) {
			t.Fatalf("command = %d, stderr %q; want %s for the bare approval option", code, stderr, approval.CodeInvalid)
		}
		for _, imageCode := range platformUpgradeImageCodes {
			if strings.Contains(stderr, imageCode) {
				t.Fatalf("stderr = %q carries %s after a valid image", stderr, imageCode)
			}
		}
		if strings.Contains(stderr, "needs an argument") {
			t.Fatalf("stderr = %q is the parser's missing-value error, want %s", stderr, approval.CodeInvalid)
		}
		if *touches != 0 {
			t.Fatalf("the refused approval option touched %d inputs", *touches)
		}
	})

	t.Run("image error precedes unavailable cluster config on a paired fixture", func(t *testing.T) {
		fakes, counters := newUpgradeImageFixture(t, false)
		fakes.command.loadConfig = func(string) (*rest.Config, error) {
			counters.managedLoads++
			return nil, errors.New("cluster config is unavailable")
		}
		actionsBefore := totalActions(fakes)
		code, _, stderr := runCommand(t, fakes.command, upgradeImageArgsForForm(false, invalidRepeated...)...)
		if code != 2 || !strings.Contains(stderr, install.PlatformUpgradeImageInvalid) || strings.Contains(stderr, "cluster config is unavailable") {
			t.Fatalf("upgrade = %d, stderr %q; want the image code before the unavailable config", code, stderr)
		}
		assertUpgradeImageInputsUntouched(t, counters, fakes, actionsBefore)

		code, _, stderr = runCommand(t, fakes.command, upgradeImageArgsForForm(false, validSingle...)...)
		if code == 0 || !strings.Contains(stderr, "cluster config is unavailable") {
			t.Fatalf("fixed-image upgrade = %d, stderr %q; want the unavailable config reached", code, stderr)
		}
		if counters.managedLoads != 1 || counters.indexReads != 0 || totalActions(fakes) != actionsBefore {
			t.Fatalf("fixed image counters = %+v, API calls %d; want the config read and nothing else", *counters, totalActions(fakes)-actionsBefore)
		}
	})

	t.Run("image error precedes invalid ledger reads on a paired fixture", func(t *testing.T) {
		fakes, counters := newUpgradeImageFixture(t, false)
		seedUpgradeImageRegistration(t, fakes, corruptApprovalRegistration())
		actionsAfterSeed := totalActions(fakes)
		ledgerReadsBefore := configMapGets(fakes)
		before := baselineOf(fakes)

		code, _, stderr := runCommand(t, fakes.command, upgradeImageArgsForForm(false, invalidRepeated...)...)
		if code != 2 || !strings.Contains(stderr, install.PlatformUpgradeImageInvalid) {
			t.Fatalf("upgrade = %d, stderr %q; want %s before the ledger", code, stderr, install.PlatformUpgradeImageInvalid)
		}
		for _, other := range []string{install.PlatformUpgradeImageRequired, install.PlatformUpgradeImageDigestRequired, approval.CodeInvalid} {
			if strings.Contains(stderr, other) {
				t.Fatalf("stderr = %q carries %s too; want only %s", stderr, other, install.PlatformUpgradeImageInvalid)
			}
		}
		if got := totalActions(fakes); got != actionsAfterSeed || configMapGets(fakes) != ledgerReadsBefore {
			t.Fatalf("the refused image made %d API calls and read the ledger %d times, want none", got-actionsAfterSeed, configMapGets(fakes)-ledgerReadsBefore)
		}
		if *counters != (upgradeImageFixtureCounters{}) {
			t.Fatalf("the refused image touched inputs: %+v, want none", *counters)
		}

		code, _, stderr = runCommand(t, fakes.command, upgradeImageArgsForForm(false, validSingle...)...)
		if code == 0 || !strings.Contains(stderr, approval.CodeInvalid) {
			t.Fatalf("fixed-image upgrade = %d, stderr %q; want %s from the ledger", code, stderr, approval.CodeInvalid)
		}
		for _, imageCode := range platformUpgradeImageCodes {
			if strings.Contains(stderr, imageCode) {
				t.Fatalf("stderr = %q carries %s after fixing the image", stderr, imageCode)
			}
		}
		if configMapGets(fakes) == ledgerReadsBefore {
			t.Fatal("the fixed image never reached the ledger read")
		}
		before.assertNothingWritten(t, fakes, "paired ledger upgrade")
	})

	t.Run("image error precedes an unreadable approval file on a paired fixture", func(t *testing.T) {
		fakes, counters := newUpgradeImageFixture(t, false)
		seedUpgradeImageRegistration(t, fakes, upgradeZeroLedger(t))
		absent := filepath.Join(t.TempDir(), "absent.json")
		actionsAfterSeed := totalActions(fakes)
		ledgerReadsBefore := configMapGets(fakes)
		before := baselineOf(fakes)

		invalidArgs := append(upgradeImageArgsForForm(false, invalidRepeated...), "--shared-class-delete-approvals", absent)
		code, _, stderr := runCommand(t, fakes.command, invalidArgs...)
		if code != 2 || !strings.Contains(stderr, install.PlatformUpgradeImageInvalid) {
			t.Fatalf("upgrade = %d, stderr %q; want %s before the approval file", code, stderr, install.PlatformUpgradeImageInvalid)
		}
		for _, other := range []string{install.PlatformUpgradeImageRequired, install.PlatformUpgradeImageDigestRequired, approval.CodeUnreadable} {
			if strings.Contains(stderr, other) {
				t.Fatalf("stderr = %q carries %s too; want only %s", stderr, other, install.PlatformUpgradeImageInvalid)
			}
		}
		if got := totalActions(fakes); got != actionsAfterSeed || configMapGets(fakes) != ledgerReadsBefore {
			t.Fatalf("the refused image made %d API calls and read the ledger %d times, want none", got-actionsAfterSeed, configMapGets(fakes)-ledgerReadsBefore)
		}
		if *counters != (upgradeImageFixtureCounters{}) {
			t.Fatalf("the refused image touched inputs: %+v, want none", *counters)
		}

		validArgs := append(upgradeImageArgsForForm(false, validSingle...), "--shared-class-delete-approvals", absent)
		code, _, stderr = runCommand(t, fakes.command, validArgs...)
		if code == 0 || !strings.Contains(stderr, approval.CodeUnreadable) {
			t.Fatalf("fixed-image upgrade = %d, stderr %q; want %s from the approval file", code, stderr, approval.CodeUnreadable)
		}
		for _, imageCode := range platformUpgradeImageCodes {
			if strings.Contains(stderr, imageCode) {
				t.Fatalf("stderr = %q carries %s after fixing the image", stderr, imageCode)
			}
		}
		if configMapGets(fakes) == ledgerReadsBefore {
			t.Fatal("the fixed image never reached the approval-file preflight")
		}
		before.assertNothingWritten(t, fakes, "paired approval-file upgrade")
	})

	t.Run("image error precedes an unusable capability index on a paired fixture", func(t *testing.T) {
		fakes, counters := newUpgradeImageFixture(t, false)
		seedUpgradeImageRegistration(t, fakes, upgradeZeroLedger(t))
		actionsAfterSeed := totalActions(fakes)
		ledgerReadsBefore := configMapGets(fakes)
		before := baselineOf(fakes)

		code, _, stderr := runCommand(t, fakes.command, upgradeImageArgsForForm(false, invalidRepeated...)...)
		if code != 2 || !strings.Contains(stderr, install.PlatformUpgradeImageInvalid) {
			t.Fatalf("upgrade = %d, stderr %q; want %s before the index", code, stderr, install.PlatformUpgradeImageInvalid)
		}
		for _, other := range []string{install.PlatformUpgradeImageRequired, install.PlatformUpgradeImageDigestRequired, approval.CodeUnsupported} {
			if strings.Contains(stderr, other) {
				t.Fatalf("stderr = %q carries %s too; want only %s", stderr, other, install.PlatformUpgradeImageInvalid)
			}
		}
		if got := totalActions(fakes); got != actionsAfterSeed || configMapGets(fakes) != ledgerReadsBefore {
			t.Fatalf("the refused image made %d API calls and read the ledger %d times, want none", got-actionsAfterSeed, configMapGets(fakes)-ledgerReadsBefore)
		}
		if *counters != (upgradeImageFixtureCounters{}) {
			t.Fatalf("the refused image touched inputs: %+v, want none", *counters)
		}

		code, _, stderr = runCommand(t, fakes.command, upgradeImageArgsForForm(false, validSingle...)...)
		if code == 0 || !strings.Contains(stderr, approval.CodeUnsupported) {
			t.Fatalf("fixed-image upgrade = %d, stderr %q; want %s from the capability index", code, stderr, approval.CodeUnsupported)
		}
		for _, imageCode := range platformUpgradeImageCodes {
			if strings.Contains(stderr, imageCode) {
				t.Fatalf("stderr = %q carries %s after fixing the image", stderr, imageCode)
			}
		}
		if counters.indexReads == 0 || configMapGets(fakes) == ledgerReadsBefore {
			t.Fatalf("the fixed image index reads = %d, ledger reads = %d; want both reached", counters.indexReads, configMapGets(fakes)-ledgerReadsBefore)
		}
		before.assertNothingWritten(t, fakes, "paired capability-index upgrade")
	})

	t.Run("external image error precedes its cluster and approval-file reads on a paired fixture", func(t *testing.T) {
		fakes, counters := newUpgradeImageFixture(t, true)
		absent := filepath.Join(t.TempDir(), "absent.json")
		actionsBefore := totalActions(fakes)

		invalidArgs := append(upgradeImageArgsForForm(true, invalidRepeated...), "--shared-class-delete-approvals", absent)
		code, _, stderr := runCommand(t, fakes.command, invalidArgs...)
		if code != 2 || !strings.Contains(stderr, install.PlatformUpgradeImageInvalid) {
			t.Fatalf("upgrade = %d, stderr %q; want %s before the external clusters", code, stderr, install.PlatformUpgradeImageInvalid)
		}
		for _, other := range []string{install.PlatformUpgradeImageRequired, install.PlatformUpgradeImageDigestRequired, approval.CodeUnreadable} {
			if strings.Contains(stderr, other) {
				t.Fatalf("stderr = %q carries %s too; want only %s", stderr, other, install.PlatformUpgradeImageInvalid)
			}
		}
		assertUpgradeImageInputsUntouched(t, counters, fakes, actionsBefore)

		validArgs := append(upgradeImageArgsForForm(true, validSingle...), "--shared-class-delete-approvals", absent)
		code, _, stderr = runCommand(t, fakes.command, validArgs...)
		if code == 0 || !strings.Contains(stderr, approval.CodeUnreadable) {
			t.Fatalf("fixed-image external upgrade = %d, stderr %q; want %s from the approval file", code, stderr, approval.CodeUnreadable)
		}
		for _, imageCode := range platformUpgradeImageCodes {
			if strings.Contains(stderr, imageCode) {
				t.Fatalf("stderr = %q carries %s after fixing the image", stderr, imageCode)
			}
		}
		if counters.managedLoads != 1 || counters.managedClients != 1 || counters.definitionsReads != 1 || counters.controlLoads != 1 {
			t.Fatalf("fixed external image inputs = %+v; want both clusters and definitions read once", *counters)
		}
		if counters.controlRequests == 0 || counters.controlWrites != 0 {
			t.Fatalf("fixed external image control requests = %d, writes = %d; want cluster reads and no writes", counters.controlRequests, counters.controlWrites)
		}
		if got := totalActions(fakes); got != actionsBefore {
			t.Fatalf("fixed external image made %d managed-cluster API calls, want none before the approval refusal", got-actionsBefore)
		}
	})
}

func TestRunUpgradePlatform__capabilityUsesTheRenderedTargetNotTheRunningDeployment(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	hostName = func() (string, error) { return "kos-a", nil }

	supported := upgradeImageDigest("a")
	unsupported := upgradeImageDigest("b")
	missing := upgradeImageDigest("d")
	index := install.ParseCapabilityIndex([]byte(`[{"digest":"` + supported + `","shared-class-delete-approvals/v1":true},{"digest":"` + unsupported + `","shared-class-delete-approvals/v1":false}]`))
	currentUnsupported := "ghcr.io/kos/kos-control-plane@" + unsupported
	currentSupported := "ghcr.io/kos/kos-control-plane@" + supported
	targetSupported := "ghcr.io/kos/kos-control-plane:v2.0.0@" + supported
	targetMissing := "ghcr.io/kos/kos-control-plane@" + missing
	targetUnsupported := "ghcr.io/kos/kos-control-plane@" + unsupported

	approvalsFile := filepath.Join(t.TempDir(), "approvals.json")
	entry := approval.Entry{
		Component: "demo-widgets", PackageDigest: supported,
		Controller: "widgets", Group: "widgets.example.test", Resource: "widgets", Namespace: "shop",
	}
	encoded, err := json.Marshal([]approval.Entry{entry})
	if err != nil {
		t.Fatalf("encode approvals: %v", err)
	}
	if err := os.WriteFile(approvalsFile, encoded, 0o600); err != nil {
		t.Fatalf("write approvals: %v", err)
	}

	run := func(t *testing.T, fakes *commandFakes, image string, extra ...string) (int, string, string) {
		t.Helper()
		args := append(upgradeImageBaseArgs(), "--image", image)
		args = append(args, extra...)
		return runCommand(t, fakes.command, args...)
	}

	t.Run("unsupported running image with a supported target passes and commits the target", func(t *testing.T) {
		fakes := newRunCommand(t)
		seedUpgradeImageCluster(t, fakes, currentUnsupported, upgradeValidLedger(t))
		fakes.command.capabilityIndex = func() install.CapabilityIndex { return index }
		status, err := install.ReadInstallationStatus(context.Background(), fakes.kube, fakes.dynamic, install.DefaultNamespace, index)
		if err != nil {
			t.Fatalf("read status before upgrade: %v", err)
		}
		if status.State != install.ApprovalStateReady || status.ControllerImageDigest != unsupported || status.ControllerSupport != install.ControllerUnsupported {
			t.Fatalf("status before upgrade = %+v, want ready with the running digest %s unsupported", status, unsupported)
		}
		code, stdout, stderr := run(t, fakes, targetSupported)
		if code != 0 {
			t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		if got := renderedControlPlaneImage(t, fakes); got != targetSupported {
			t.Fatalf("control-plane image = %q, want the target reference %q verbatim", got, targetSupported)
		}
		argument, found := renderedApprovalArgument(t, fakes)
		if !found || argument != `{"revision":"1","entries":[]}` {
			t.Fatalf("approval argument = %q (%t), want the revision 1 argument rendered for the supported target", argument, found)
		}
	})

	for _, testCase := range []struct {
		name  string
		image string
	}{
		{name: "target missing from the index", image: targetMissing},
		{name: "target explicitly unsupported", image: targetUnsupported},
	} {
		t.Run("supported running image refuses a "+testCase.name+" even without approvals", func(t *testing.T) {
			fakes := newRunCommand(t)
			seedUpgradeImageCluster(t, fakes, currentSupported, upgradeZeroLedger(t))
			fakes.command.capabilityIndex = func() install.CapabilityIndex { return index }
			before := baselineOf(fakes)
			code, stdout, stderr := run(t, fakes, testCase.image)
			if code == 0 || !strings.Contains(stderr, approval.CodeUnsupported) {
				t.Fatalf("upgrade = %d, stdout %q, stderr %q; want %s", code, stdout, stderr, approval.CodeUnsupported)
			}
			before.assertNothingWritten(t, fakes, testCase.name+" without approvals")
		})

		t.Run("supported running image refuses a "+testCase.name+" when an approval argument renders", func(t *testing.T) {
			fakes := newRunCommand(t)
			seedUpgradeImageCluster(t, fakes, currentSupported, upgradeZeroLedger(t))
			fakes.command.capabilityIndex = func() install.CapabilityIndex { return index }
			before := baselineOf(fakes)
			code, stdout, stderr := run(t, fakes, testCase.image, "--shared-class-delete-approvals", approvalsFile)
			if code == 0 || !strings.Contains(stderr, approval.CodeUnsupported) {
				t.Fatalf("upgrade = %d, stdout %q, stderr %q; want %s", code, stdout, stderr, approval.CodeUnsupported)
			}
			before.assertNothingWritten(t, fakes, testCase.name+" with approvals")
		})
	}

	t.Run("switching back to a supported target passes", func(t *testing.T) {
		fakes := newRunCommand(t)
		seedUpgradeImageCluster(t, fakes, currentSupported, upgradeZeroLedger(t))
		fakes.command.capabilityIndex = func() install.CapabilityIndex { return index }
		code, stdout, stderr := run(t, fakes, targetSupported)
		if code != 0 {
			t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		if got := renderedControlPlaneImage(t, fakes); got != targetSupported {
			t.Fatalf("control-plane image = %q, want %q", got, targetSupported)
		}
	})
}

func TestRunUpgradePlatform__longTaggedDigestTargetPassesAndKeepsTheReference(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	hostName = func() (string, error) { return "kos-a", nil }

	supported := upgradeImageDigest("a")
	index := install.ParseCapabilityIndex([]byte(`[{"digest":"` + supported + `","shared-class-delete-approvals/v1":true}]`))
	target := "ghcr.io/" + strings.Repeat("a", 150) + ":" + strings.Repeat("b", 100) + "@" + supported

	fakes := newRunCommand(t)
	seedUpgradeImageCluster(t, fakes, "ghcr.io/kos/kos-control-plane@"+supported, upgradeZeroLedger(t))
	fakes.command.capabilityIndex = func() install.CapabilityIndex { return index }
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", target,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1")
	if code != 0 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if got := renderedControlPlaneImage(t, fakes); got != target {
		t.Fatalf("control-plane image = %q, want the long tagged digest reference %q verbatim", got, target)
	}
}

func TestRunUpgradePlatform__longRepositoryPathWithRegistryPassesAndKeepsTheReference(t *testing.T) {
	original := hostName
	t.Cleanup(func() { hostName = original })
	hostName = func() (string, error) { return "kos-a", nil }

	supported := upgradeImageDigest("a")
	index := install.ParseCapabilityIndex([]byte(`[{"digest":"` + supported + `","shared-class-delete-approvals/v1":true}]`))
	target := "ghcr.io/" + strings.Repeat("a", 255) + "@" + supported

	fakes := newRunCommand(t)
	seedUpgradeImageCluster(t, fakes, "ghcr.io/kos/kos-control-plane@"+supported, upgradeZeroLedger(t))
	fakes.command.capabilityIndex = func() install.CapabilityIndex { return index }
	code, stdout, stderr := runCommand(t, fakes.command,
		"upgrade", "platform",
		"--image", target,
		"--definitions", t.TempDir(),
		"--installed-framework", "kos.tsic.top/v1beta1")
	if code != 0 {
		t.Fatalf("upgrade = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if got := renderedControlPlaneImage(t, fakes); got != target {
		t.Fatalf("control-plane image = %q, want the 255-character repository path reference %q verbatim", got, target)
	}
}

func TestUpgradePlatformHelp__requiresTheExplicitDigestImage(t *testing.T) {
	code, stdout, stderr := runCommand(t, &cli{}, "upgrade", "platform", "--help")
	if code != 0 {
		t.Fatalf("upgrade platform --help = %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"--image", "@sha256:", "64", "lowercase hex", "Omitting --image is rejected"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("help output %q does not carry %q", stdout, want)
		}
	}
	code, stdout, _ = runCommand(t, &cli{}, "upgrade", "help")
	if code != 0 || !strings.Contains(stdout, "--image") || !strings.Contains(stdout, "omitting it") {
		t.Fatalf("upgrade help = %d, %q; want the --image requirement", code, stdout)
	}
	set := flag.NewFlagSet("upgrade platform", flag.ContinueOnError)
	var flags platformFlags
	flags.register(set)
	image := set.Lookup("image")
	if image == nil {
		t.Fatal("the platform upgrade declares no --image flag")
	}
	for _, want := range []string{"--image", "@sha256:", "64 lowercase hex", "omitting --image is rejected"} {
		if !strings.Contains(image.Usage, want) {
			t.Fatalf("--image usage = %q, does not carry %q", image.Usage, want)
		}
	}
}

func seedUpgradeImageRegistration(t *testing.T, fakes *commandFakes, data map[string]string) {
	t.Helper()
	values := map[string]any{}
	for key, value := range data {
		values[key] = value
	}
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      install.ControllerRuntimeConfigMap,
			"namespace": install.DefaultNamespace,
		},
		"data": values,
	}}
	if _, err := fakes.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace(install.DefaultNamespace).Create(context.Background(), object, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed run registration: %v", err)
	}
}

func seedUpgradeImageCluster(t *testing.T, fakes *commandFakes, currentImage string, registration map[string]string) {
	t.Helper()
	seedUpgradeIdentityState(t, fakes)
	deployments := []*appsv1.Deployment{
		{
			ObjectMeta: metav1.ObjectMeta{Name: install.ControlPlaneName, Namespace: install.DefaultNamespace},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: install.ControlPlaneName, Image: currentImage,
			}}}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: install.InstallerServiceAccount, Namespace: install.DefaultNamespace},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: install.InstallerServiceAccount, Args: []string{"--application", "shop"},
			}}}}},
		},
	}
	for _, deployment := range deployments {
		if _, err := fakes.kube.AppsV1().Deployments(install.DefaultNamespace).Create(context.Background(), deployment, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed deployment %s: %v", deployment.Name, err)
		}
	}
	seedUpgradeImageRegistration(t, fakes, registration)
}

func upgradeValidLedger(t *testing.T) map[string]string {
	t.Helper()
	return upgradeLedgerData(t, "1")
}

func upgradeZeroLedger(t *testing.T) map[string]string {
	t.Helper()
	return upgradeLedgerData(t, "0")
}

func upgradeLedgerData(t *testing.T, revision string) map[string]string {
	t.Helper()
	data, err := approval.LedgerData(approval.Ledger{
		LastAcceptedRevision: revision,
		Entries:              []approval.Entry{},
		States:               map[string]string{},
		Bindings:             []approval.Binding{},
	})
	if err != nil {
		t.Fatalf("render ledger: %v", err)
	}
	data[install.ControllerRuntimeConfigKey] = "[]"
	data[approval.DiagnosticsKey] = "[]"
	return data
}

func renderedControlPlaneImage(t *testing.T, fakes *commandFakes) string {
	t.Helper()
	deployment, err := fakes.dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).
		Namespace(install.DefaultNamespace).Get(context.Background(), install.ControlPlaneName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read control-plane deployment: %v", err)
	}
	containers, found, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || !found || len(containers) != 1 {
		t.Fatalf("control-plane containers = %v (%v), want one", containers, err)
	}
	container, _ := containers[0].(map[string]any)
	if name, _ := container["name"].(string); name != install.ControlPlaneName {
		t.Fatalf("control-plane container name = %q, want %s", name, install.ControlPlaneName)
	}
	image, _ := container["image"].(string)
	return image
}

func totalActions(fakes *commandFakes) int {
	return len(fakes.dynamic.Actions()) + len(fakes.kube.Clientset.Actions()) + len(fakes.extensions.Actions())
}

func configMapGets(fakes *commandFakes) int {
	count := 0
	for _, action := range fakes.dynamic.Actions() {
		if action.GetVerb() == "get" && action.GetResource().Resource == "configmaps" {
			count++
		}
	}
	return count
}
