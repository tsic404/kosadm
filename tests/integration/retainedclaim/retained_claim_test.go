// Package retainedclaim verifies reinstallation of the external-control-plane form
// when the uninstall kept the control-plane database: the reinstallation
// neither opens a new claim window nor creates a second first Owner (ADM-AC-63,
// ADM-TC-130). An owner that was never claimed stays unable to log in; an owner
// whose password was changed signs in with the new password while the one-time
// password is refused.
package retainedclaim

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/tsic404/kosd/pkg/controlplane"
	"github.com/tsic404/kosd/pkg/identity"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosadm/tests/integration/harness"
)

// TestTC130UnclaimedReinstallLeavesTheOwnerClosed covers the installation whose
// window expired without a claim: the uninstall keeps the control-plane
// database, the reinstallation reuses the recorded window, and the first Owner
// stays without a usable password.
func TestFirstOwnerClaim__UnclaimedReinstallLeavesOwnerClosed(t *testing.T) {
	ctx, control, managed, accounts := newExternalInstallation(t)

	// The installation opened a window and prepared the first Owner, but no
	// password was delivered: the install output carries none (C-68).
	opened, err := accounts.Store.BootstrapWindow(ctx)
	if err != nil {
		t.Fatalf("read the claim window: %v", err)
	}
	if opened.OpenedAt.IsZero() || !opened.Open(accounts.Clock.Now()) || !opened.ClaimedAt.IsZero() {
		t.Fatalf("claim window after the installation = %+v, want an open unclaimed one", opened)
	}
	owner, err := accounts.Store.FirstOwner(ctx)
	if err != nil {
		t.Fatalf("read the first Owner: %v", err)
	}
	if owner.Username != "owner" {
		t.Fatalf("first Owner = %q, want the account the installation prepared", owner.Username)
	}

	// The window expires without a claim.
	accounts.Clock.Advance(identity.BootstrapWindowLength + time.Minute)
	if _, err := accounts.Service.ClaimFirstOwner(ctx); !errors.Is(err, identity.ErrBootstrapClosed) {
		t.Fatalf("claim on the expired window = %v, want a closed window", err)
	}

	retained := reinstallKeepingDatabase(t, ctx, managed, control, accounts)

	// The reinstallation reused the recorded window: a kept database neither
	// opens a new one nor moves its deadline (C-68).
	after, err := retained.Store.BootstrapWindow(ctx)
	if err != nil {
		t.Fatalf("read the window after the reinstallation: %v", err)
	}
	if !after.OpenedAt.Equal(opened.OpenedAt) || !after.Deadline.Equal(opened.Deadline) || !after.ClaimedAt.IsZero() {
		t.Fatalf("the reinstallation changed the window from %+v to %+v", opened, after)
	}
	if after.Open(retained.Clock.Now()) {
		t.Fatalf("the reinstallation window %+v is open, want it closed", after)
	}

	// The bootstrap endpoint does not serve the reinstallation.
	assertClaimRefused(t, ctx, retained)

	// No password was ever delivered, so no login can succeed: the closed claim
	// window is the only path that could have handed one out (C-68).
	for _, candidate := range []string{"owner", ""} {
		if _, err := retained.Service.Login(ctx, "owner", candidate); !errors.Is(err, identity.ErrLoginFailed) {
			t.Fatalf("login with %q on the never-claimed owner = %v, want a failed login", candidate, err)
		}
	}

	// The reinstallation did not create a second first Owner: the account is the
	// one the first installation left in the database, and it is the only one.
	reused, err := retained.Store.FirstOwner(ctx)
	if err != nil {
		t.Fatalf("read the first Owner after the reinstallation: %v", err)
	}
	if reused.ID != owner.ID || !reused.CreatedAt.Equal(owner.CreatedAt) {
		t.Fatalf("the reinstallation replaced the first Owner: %+v, want %+v", reused, owner)
	}
	users, err := retained.Store.ListUsers(ctx)
	if err != nil {
		t.Fatalf("list the accounts after the reinstallation: %v", err)
	}
	if len(users) != 1 {
		t.Fatalf("the reinstallation holds %d accounts, want only the retained first Owner", len(users))
	}
}

// TestTC130ChangedPasswordSurvivesReinstall covers the installation whose
// password was already changed: the uninstall keeps the control-plane database,
// the reinstallation reuses the same first Owner, and that owner signs in with
// the changed password only.
func TestUninstallReinstall__ChangedPasswordSurvives(t *testing.T) {
	ctx, control, managed, accounts := newExternalInstallation(t)

	// The first claim delivers the password, the first login must replace it,
	// and the owner changes it.
	bootstrap, err := accounts.Service.ClaimFirstOwner(ctx)
	if err != nil {
		t.Fatalf("claim the first Owner's password: %v", err)
	}
	if bootstrap.Username != "owner" || bootstrap.OneTimePassword == "" {
		t.Fatalf("claim answered %+v, want the first Owner and a password", bootstrap)
	}
	first, err := accounts.Service.Login(ctx, bootstrap.Username, bootstrap.OneTimePassword)
	if err != nil {
		t.Fatalf("sign the first Owner in with the claimed password: %v", err)
	}
	if !first.Session.MustChangePassword {
		t.Fatal("the first login was not required to change the one-time password")
	}
	const changedPassword = "owner-changed-password"
	if err := accounts.Service.ChangePassword(ctx, first.Token, bootstrap.OneTimePassword, changedPassword); err != nil {
		t.Fatalf("change the first Owner's password: %v", err)
	}
	claimed, err := accounts.Store.BootstrapWindow(ctx)
	if err != nil {
		t.Fatalf("read the window after the claim: %v", err)
	}
	if claimed.ClaimedAt.IsZero() {
		t.Fatalf("claim window after the claim = %+v, want it recorded as claimed", claimed)
	}
	owner, err := accounts.Store.FirstOwner(ctx)
	if err != nil {
		t.Fatalf("read the first Owner: %v", err)
	}

	// The window is long past its deadline when the uninstall keeps the
	// database; the ownership and the changed password are what must survive.
	accounts.Clock.Advance(2 * identity.BootstrapWindowLength)
	retained := reinstallKeepingDatabase(t, ctx, managed, control, accounts)

	// The reinstallation neither reopens nor moves the recorded window (C-68).
	after, err := retained.Store.BootstrapWindow(ctx)
	if err != nil {
		t.Fatalf("read the window after the reinstallation: %v", err)
	}
	if !after.OpenedAt.Equal(claimed.OpenedAt) || !after.Deadline.Equal(claimed.Deadline) ||
		!after.ClaimedAt.Equal(claimed.ClaimedAt) {
		t.Fatalf("the reinstallation changed the window from %+v to %+v", claimed, after)
	}
	assertClaimRefused(t, ctx, retained)

	// The changed password signs the same first Owner in; the password it
	// replaced is refused.
	signedIn, err := retained.Service.Login(ctx, "owner", changedPassword)
	if err != nil {
		t.Fatalf("sign in with the changed password after the reinstallation: %v", err)
	}
	if signedIn.Session.MustChangePassword {
		t.Fatal("the changed password was still treated as a one-time password")
	}
	if _, err := retained.Service.Login(ctx, "owner", bootstrap.OneTimePassword); !errors.Is(err, identity.ErrLoginFailed) {
		t.Fatalf("sign in with the replaced one-time password = %v, want a failed login", err)
	}

	// The reinstallation did not create a second first Owner.
	reused, err := retained.Store.FirstOwner(ctx)
	if err != nil {
		t.Fatalf("read the first Owner after the reinstallation: %v", err)
	}
	if reused.ID != owner.ID || !reused.CreatedAt.Equal(owner.CreatedAt) {
		t.Fatalf("the reinstallation replaced the first Owner: %+v, want %+v", reused, owner)
	}
	users, err := retained.Store.ListUsers(ctx)
	if err != nil {
		t.Fatalf("list the accounts after the reinstallation: %v", err)
	}
	if len(users) != 1 {
		t.Fatalf("the reinstallation holds %d accounts, want only the retained first Owner", len(users))
	}
}

// newExternalInstallation boots the two clusters the external form needs,
// installs it over an empty control-plane database and returns the account
// surface it wrote.
func newExternalInstallation(t *testing.T) (context.Context, *harness.Cluster, *harness.Cluster, *harness.Identity) {
	t.Helper()
	ctx := context.Background()
	control := harness.Start(t)
	managed := harness.StartBareAudited(t)
	installerIdentity := harness.InstallerIdentity()
	control.GrantClusterAdmin(t, installerIdentity)
	managed.GrantClusterAdmin(t, installerIdentity)
	accounts := harness.OpenIdentity(t, nil, nil)
	result, err := harness.ExternalInstaller(t, ctx, managed, control, accounts, nil).InstallExternal(ctx)
	if err != nil {
		t.Fatalf("install the external form: %v", err)
	}
	if !result.Completed {
		t.Fatalf("install completed = false, stopped at %q", result.StoppedAt)
	}
	if result.OneTimePassword != "" {
		t.Fatal("the external form put the first Owner's password in the install output")
	}
	return ctx, control, managed, accounts
}

// reinstallKeepingDatabase uninstalls the external form with its control-plane
// database retained (C-54), rather than discarding it, and installs it again
// over the database the uninstall kept. The account surface that comes back is
// served by a fresh service, the way the reinstallation starts the control
// plane (C-68).
func reinstallKeepingDatabase(t *testing.T, ctx context.Context, managed, control *harness.Cluster, accounts *harness.Identity) *harness.Identity {
	t.Helper()
	controlPlane, err := install.NewCluster(ctx, control.Impersonating(t, harness.InstallerIdentity()))
	if err != nil {
		t.Fatalf("build the control-plane cluster clients: %v", err)
	}
	clients := managed.InstallClients(t, harness.InstallerIdentity())
	before := databaseDigest(t, accounts.DatabasePath)
	uninstaller, err := install.NewUninstaller(install.UninstallConfig{
		Mode:                install.ModeExternal,
		RetainData:          true,
		Dynamic:             clients.Dynamic,
		Kube:                clients.Kube,
		APIExtensions:       clients.APIExtensions,
		Discovery:           clients.Kube.Discovery(),
		ControlPlaneCluster: controlPlane,
	})
	if err != nil {
		t.Fatalf("build the uninstaller: %v", err)
	}
	manifest, err := uninstaller.Uninstall(ctx)
	if err != nil {
		t.Fatalf("uninstall keeping the control-plane database: %v", err)
	}
	if manifest.GeneratedAt.IsZero() {
		t.Fatal("the uninstall returned no manifest")
	}
	// The retained database is the premise of the reinstallation: the uninstall
	// must leave it byte for byte in place.
	if after := databaseDigest(t, accounts.DatabasePath); after != before {
		t.Fatal("the uninstall changed the retained control-plane database")
	}

	retained := accounts.Restart(t)
	reinstalled := harness.ExternalInstaller(t, ctx, managed, control, retained, nil)
	result, err := reinstalled.InstallExternal(ctx)
	if err != nil {
		t.Fatalf("reinstall keeping the control-plane database: %v", err)
	}
	if !result.Completed {
		t.Fatalf("the reinstallation did not complete, stopped at %q", result.StoppedAt)
	}
	if result.OneTimePassword != "" {
		t.Fatal("the reinstallation returned a first-Owner password")
	}
	return retained
}

// assertClaimRefused checks both paths to the claim: the bootstrap endpoint
// answers with the stable closed code and no password, and the service itself
// refuses (C-68).
func assertClaimRefused(t *testing.T, ctx context.Context, accounts *harness.Identity) {
	t.Helper()
	accounts.Serve(t, nil)
	status, body := accounts.HTTP.Call(t, http.MethodPost, identity.BootstrapOwnerPath, nil, nil)
	if status != http.StatusForbidden {
		t.Fatalf("claim on the reinstallation = %d %v, want 403", status, body)
	}
	if _, found := body["oneTimePassword"]; found {
		t.Fatalf("the refused claim carried a password: %v", body)
	}
	failure, _ := body["error"].(map[string]any)
	if code, _ := failure["code"].(string); code != controlplane.CodeBootstrapClosed {
		t.Fatalf("claim failure code = %q, want %q", code, controlplane.CodeBootstrapClosed)
	}
	if _, err := accounts.Service.ClaimFirstOwner(ctx); !errors.Is(err, identity.ErrBootstrapClosed) {
		t.Fatalf("claim straight on the service = %v, want a closed window", err)
	}
}

// databaseDigest reads the control-plane database file, the artifact the
// retention option leaves for the next installation (C-54).
func databaseDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the control-plane database: %v", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
