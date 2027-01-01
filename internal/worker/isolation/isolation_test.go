// SPDX-License-Identifier: AGPL-3.0-or-later

package isolation_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"testing"

	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/proctree"
)

func TestApplyNilCredentialLeavesCmdUnchanged(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "true")
	before := cmd.SysProcAttr

	if err := isolation.Apply(cmd, nil); err != nil {
		t.Fatalf("Apply(nil) = %v, want nil", err)
	}
	if cmd.SysProcAttr != before {
		t.Error("nil credential must leave SysProcAttr untouched (pre-isolation path)")
	}
}

// Apply must not discard SysProcAttr fields the caller already set. The
// executor sets Setpgid before calling Apply, and losing it means a canceled
// task leaks its process tree.
func TestApplyPreservesExistingSysProcAttr(t *testing.T) {
	p := isolation.NewFake(map[string]isolation.FakeAccount{
		"render-svc": {UID: 1001, GID: 2001},
	})
	cred, err := p.Resolve(context.Background(), isolation.Spec{User: "render-svc"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	cmd := exec.CommandContext(context.Background(), "true")
	proctree.Configure(cmd) // the executor's process-group setup

	if err := isolation.Apply(cmd, cred); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	assertProcessGroupStillSet(t, cmd)
}

func TestFakeProviderResolvesAndRefuses(t *testing.T) {
	p := isolation.NewFake(map[string]isolation.FakeAccount{
		"render-svc": {UID: 1001, GID: 2001},
	})

	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "render-svc"}); err != nil {
		t.Fatalf("Resolve(render-svc) = %v, want nil", err)
	}
	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "root"}); err == nil {
		t.Error("Resolve(root) must be refused even by the fake")
	}
	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "nope"}); err == nil {
		t.Error("Resolve of an unknown account must fail, never fall back")
	}
}

// TestFakeProviderValidatesGroup exercises the real provider's group policy
// (privileged-group refusal, membership verification) against the fake, so
// that tests written against the fake do not pass regardless of Group.
func TestFakeProviderValidatesGroup(t *testing.T) {
	p := isolation.NewFake(map[string]isolation.FakeAccount{
		"render-svc": {
			UID:    1001,
			GID:    2001,
			Groups: map[string]uint32{"render": 2010, "wheel": 0},
			Home:   "/home/render-svc",
		},
	})

	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "render-svc", Group: "render"}); err != nil {
		t.Errorf("Resolve with a group the account belongs to = %v, want nil", err)
	}
	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "render-svc", Group: "wheel"}); !errors.Is(err, isolation.ErrRefusedPrivileged) {
		t.Errorf("Resolve(group=wheel) = %v, want ErrRefusedPrivileged", err)
	}
	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "render-svc", Group: "not-a-member"}); err == nil {
		t.Error("Resolve with a group the account does not belong to must fail")
	}
}

// TestFakeProviderRejectsInvalidUsername: the real provider rejects a
// "-u"-shaped username before using it for anything
// (TestUnixProviderRejectsInvalidUsernameBeforeAnyLookup); the fake must
// reject the same shapes, or a test written against the fake would pass with
// a username that fails against the real provider.
func TestFakeProviderRejectsInvalidUsername(t *testing.T) {
	p := isolation.NewFake(map[string]isolation.FakeAccount{
		"-rf": {UID: 1001, GID: 2001},
	})
	for _, name := range []string{"", "-rf", "a\nb", "a\x00b"} {
		if _, err := p.Resolve(context.Background(), isolation.Spec{User: name}); err == nil {
			t.Errorf("fake Resolve(User=%q) = nil, want a validation error", name)
		}
	}
}

// TestFakeProviderRejectsInvalidGroup is the group-side counterpart of
// TestFakeProviderRejectsInvalidUsername.
func TestFakeProviderRejectsInvalidGroup(t *testing.T) {
	p := isolation.NewFake(map[string]isolation.FakeAccount{
		"render-svc": {UID: 1001, GID: 2001, Groups: map[string]uint32{"-rf": 2010}},
	})
	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "render-svc", Group: "-rf"}); err == nil {
		t.Error("fake Resolve(Group=\"-rf\") = nil, want a validation error")
	}
}

// TestFakeProviderRejectsPrimaryGIDZero mirrors the real provider's
// primary-gid-0 refusal (TestResolveGIDRefusesPrimaryGIDZero) in the fake, so
// a test written against the fake does not accept an account whose primary
// group is gid 0.
func TestFakeProviderRejectsPrimaryGIDZero(t *testing.T) {
	p := isolation.NewFake(map[string]isolation.FakeAccount{
		"render-svc": {UID: 1001, GID: 0},
	})
	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "render-svc"}); !errors.Is(err, isolation.ErrRefusedPrivileged) {
		t.Errorf("fake Resolve(primary gid=0) = %v, want ErrRefusedPrivileged", err)
	}
}

// TestFakeProviderAllowsOrdinaryPrimaryGID is the fake-provider companion to
// TestResolveGIDAllowsOrdinaryStaffStylePrimaryGID: the fake must not refuse
// an ordinary primary gid, as the real provider must not.
func TestFakeProviderAllowsOrdinaryPrimaryGID(t *testing.T) {
	p := isolation.NewFake(map[string]isolation.FakeAccount{
		"render-svc": {UID: 1001, GID: 2001},
	})
	if _, err := p.Resolve(context.Background(), isolation.Spec{User: "render-svc"}); err != nil {
		t.Errorf("fake Resolve(primary gid=2001) = %v, want nil", err)
	}
}

func TestFakeIncapable(t *testing.T) {
	incapable := isolation.NewFakeIncapable(map[string]isolation.FakeAccount{
		"render-svc": {UID: 1001, GID: 2001},
	})
	if err := incapable.Capable(); !errors.Is(err, isolation.ErrNotCapable) {
		t.Errorf("NewFakeIncapable.Capable() = %v, want ErrNotCapable", err)
	}

	capable := isolation.NewFake(map[string]isolation.FakeAccount{
		"render-svc": {UID: 1001, GID: 2001},
	})
	if err := capable.Capable(); err != nil {
		t.Errorf("NewFake.Capable() = %v, want nil", err)
	}
}

// An account the worker cannot become is an error. The fake's account exists on
// no host, so the real lookup must refuse it rather than use the worker's own
// rights, with which the candidate would be found.
func TestFindExecutable_NoFallbackToTheWorkersRights(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root can become any uid")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := isolation.NewFake(map[string]isolation.FakeAccount{"render": {UID: 54321, GID: 54321}})
	cred, err := p.Resolve(context.Background(), isolation.Spec{User: "render"})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*isolation.Credential{"fake": cred, "nil": nil} {
		if path, denied, err := isolation.FindExecutable(context.Background(), c, []string{self}); err == nil || path != "" || denied != nil {
			t.Errorf("%s credential: FindExecutable = %q, %q, %v; want only an error", name, path, denied, err)
		}
	}
}
