package service

import (
	"context"
	"testing"

	"github.com/huponx/gocommon/authn"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"google.golang.org/grpc/codes"
)

// the limit for everybody is one row shared by the whole database: the test restores what it found
func (e *env) keepGlobalLimit() {
	e.t.Helper()
	before, err := e.svc.st.GlobalFamilies(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.svc.st.SetGlobalFamilies(context.Background(), before, "") })
	if err := e.svc.st.SetGlobalFamilies(context.Background(), 0, ""); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) create(ctx context.Context, name string) error {
	_, err := e.svc.CreateWorkspace(ctx, &workspacev1.CreateWorkspaceRequest{Name: name})
	return err
}

func TestUserLimitOverridesGlobalOverridesDefault(t *testing.T) {
	e := newEnv(t)
	e.keepGlobalLimit()
	admin, adminCtx := e.user("admin")
	_ = admin
	u, ctx := e.user("limited")

	eff := func() int32 {
		r, err := e.svc.GetUserLimit(adminCtx, &workspacev1.GetUserLimitRequest{UserId: u})
		if err != nil {
			t.Fatal(err)
		}
		return r.EffectiveMaxFamilies
	}
	if got := eff(); got != 3 {
		t.Fatalf("the start-up default is 3 in this test, effective %d", got)
	}
	if _, err := e.svc.SetWorkspaceLimits(adminCtx, &workspacev1.SetWorkspaceLimitsRequest{MaxFamilies: 1}); err != nil {
		t.Fatal(err)
	}
	if got := eff(); got != 1 {
		t.Fatalf("global 1: effective %d", got)
	}
	if err := e.create(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	e.wantCode(e.create(ctx, "second"), codes.FailedPrecondition, "a second family under the global limit of 1")

	// an own limit above the global one lets this user in; nobody else
	if _, err := e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: u, MaxFamilies: 2}); err != nil {
		t.Fatal(err)
	}
	if got := eff(); got != 2 {
		t.Fatalf("own limit 2: effective %d", got)
	}
	if err := e.create(ctx, "second"); err != nil {
		t.Fatalf("a second family under their own limit of 2: %v", err)
	}
	e.wantCode(e.create(ctx, "third"), codes.FailedPrecondition, "a third family under their own limit of 2")
	_, otherCtx := e.user("other")
	if err := e.create(otherCtx, "o1"); err != nil {
		t.Fatal(err)
	}
	e.wantCode(e.create(otherCtx, "o2"), codes.FailedPrecondition, "somebody else keeps the global limit")

	// lowering below what the user has removes nothing: it only stops the next one
	if _, err := e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: u, MaxFamilies: 1}); err != nil {
		t.Fatal(err)
	}
	r, _ := e.svc.GetUserLimit(adminCtx, &workspacev1.GetUserLimitRequest{UserId: u})
	if r.Limit.Used != 2 || r.EffectiveMaxFamilies != 1 {
		t.Fatalf("used %d effective %d, want 2 and 1", r.Limit.Used, r.EffectiveMaxFamilies)
	}
	e.wantCode(e.create(ctx, "fourth"), codes.FailedPrecondition, "a family above a lowered limit")

	// removing the own limit goes back to the global one; removing that goes back to the default
	if _, err := e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: u, MaxFamilies: 0}); err != nil {
		t.Fatal(err)
	}
	if got := eff(); got != 1 {
		t.Fatalf("own limit removed: effective %d, want the global 1", got)
	}
	if _, err := e.svc.SetWorkspaceLimits(adminCtx, &workspacev1.SetWorkspaceLimitsRequest{MaxFamilies: 0}); err != nil {
		t.Fatal(err)
	}
	if got := eff(); got != 3 {
		t.Fatalf("global removed: effective %d, want the default 3", got)
	}
}

func TestLimitsValidateAndList(t *testing.T) {
	e := newEnv(t)
	e.keepGlobalLimit()
	_, adminCtx := e.user("admin2")
	u, _ := e.user("listed")
	for _, n := range []int32{-1, 101, 1000} {
		_, err := e.svc.SetWorkspaceLimits(adminCtx, &workspacev1.SetWorkspaceLimitsRequest{MaxFamilies: n})
		e.wantCode(err, codes.InvalidArgument, "global limit out of range")
		_, err = e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: u, MaxFamilies: n})
		e.wantCode(err, codes.InvalidArgument, "user limit out of range")
	}
	_, err := e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: "00000000-0000-0000-0000-000000000000", MaxFamilies: 2})
	e.wantCode(err, codes.NotFound, "an unknown user")
	if _, err := e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: u, MaxFamilies: 5}); err != nil {
		t.Fatal(err)
	}
	var found bool
	token := ""
	for {
		page, err := e.svc.ListUserLimits(adminCtx, &workspacev1.ListUserLimitsRequest{PageSize: 2, PageToken: token})
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range page.Limits {
			if l.UserId == u {
				found = l.MaxFamilies == 5 && l.Email == e.email("listed")
			}
		}
		if page.NextPageToken == "" {
			break
		}
		token = page.NextPageToken
	}
	if !found {
		t.Fatal("the user with a limit is not in the list")
	}
	if _, err := e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: u, MaxFamilies: 0}); err != nil {
		t.Fatal(err)
	}
	g, err := e.svc.GetWorkspaceLimits(adminCtx, &workspacev1.GetWorkspaceLimitsRequest{})
	if err != nil || g.MaxFamilies != 0 || g.DefaultMaxFamilies != 3 || g.EffectiveMaxFamilies != 3 {
		t.Fatalf("%+v %v", g, err)
	}
}

func TestAcceptInviteUsesTheUserLimit(t *testing.T) {
	e := newEnv(t)
	e.keepGlobalLimit()
	_, adminCtx := e.user("admin3")
	owner, ownerCtx := e.user("owner")
	_ = owner
	guest, guestCtx := e.user("guest")
	ws, err := e.svc.CreateWorkspace(ownerCtx, &workspacev1.CreateWorkspaceRequest{Name: "Home"})
	if err != nil {
		t.Fatal(err)
	}
	// the guest may be in no family at all (a limit of 1 with one already)
	if err := e.create(guestCtx, "mine"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: guest, MaxFamilies: 1}); err != nil {
		t.Fatal(err)
	}
	inv, err := e.svc.CreateInvite(ownerCtx, &workspacev1.CreateInviteRequest{WorkspaceId: ws.Workspace.Id, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.AcceptInvite(guestCtx, &workspacev1.AcceptInviteRequest{Token: tokenOf(inv.Link)})
	e.wantCode(err, codes.FailedPrecondition, "accepting above the own limit")
	if _, err := e.svc.SetUserLimit(adminCtx, &workspacev1.SetUserLimitRequest{UserId: guest, MaxFamilies: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AcceptInvite(guestCtx, &workspacev1.AcceptInviteRequest{Token: tokenOf(inv.Link)}); err != nil {
		t.Fatalf("accepting under the raised limit: %v", err)
	}
}

var _ = authn.WithPrincipal
