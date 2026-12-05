package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/huponx/gocommon/identityclient"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"google.golang.org/grpc/codes"
)

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) join(owner context.Context, ws string, member context.Context) {
	e.t.Helper()
	l, err := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.svc.AcceptInvite(member, &workspacev1.AcceptInviteRequest{Token: tokenOf(l.Link)}); err != nil {
		e.t.Fatal(err)
	}
}

func del(e *resetEnv, ctx context.Context, ws string) error {
	_, err := e.svc.DeleteWorkspace(ctx, &workspacev1.DeleteWorkspaceRequest{WorkspaceId: ws})
	return err
}

func TestDeleteWorkspaceFansOutBeforeDeletingTheRow(t *testing.T) {
	e := newResetEnv(t)
	_, ctx := e.user("owner")
	ws := e.family(ctx, "Home")
	// the row still exists while each service deletes its data
	rowAtStep := map[string]int{}
	for name, hook := range map[string]*func(string) error{"integration": &e.integ.Hook, "billing": &e.bill.Hook, "finance": &e.fin.Hook} {
		name := name
		*hook = func(id string) error {
			e.order = append(e.order, name)
			rowAtStep[name] = e.count(`SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, id)
			return nil
		}
	}
	if err := del(e, ctx, ws); err != nil {
		t.Fatal(err)
	}
	e.wantOrder("integration", "billing", "finance")
	for name, n := range rowAtStep {
		if n != 1 {
			t.Errorf("%s ran after the workspace row was deleted", name)
		}
	}
	for _, c := range [][]string{e.fin.Deleted(), e.bill.Deleted(), e.integ.Deleted()} {
		if len(c) != 1 || c[0] != ws {
			t.Errorf("deleted %v, want [%s]", c, ws)
		}
	}
	if n := e.count(`SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, ws); n != 0 {
		t.Error("the workspace row stayed")
	}
	if n := e.count(`SELECT count(*) FROM workspace_members WHERE workspace_id::text = $1`, ws); n != 0 {
		t.Error("the members stayed")
	}
}

func TestDeleteWorkspaceStepFailsAndRunsAgain(t *testing.T) {
	e := newResetEnv(t)
	_, ctx := e.user("owner")
	ws := e.family(ctx, "Home")
	e.bill.Err = errors.New("billing down")
	if err := del(e, ctx, ws); err == nil {
		t.Fatal("want the error of billing")
	}
	e.wantOrder("integration", "billing") // finance not called
	if n := e.count(`SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, ws); n != 1 {
		t.Fatal("the workspace was deleted although a service failed")
	}
	e.bill.Err = nil
	e.order = nil
	if err := del(e, ctx, ws); err != nil {
		t.Fatal(err)
	}
	e.wantOrder("integration", "billing", "finance")
	if n := e.count(`SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, ws); n != 0 {
		t.Error("the workspace stayed after the retry")
	}
}

func TestDeleteWorkspaceRefusedWhenAServiceIsNotConfigured(t *testing.T) {
	e := newResetEnv(t)
	_, ctx := e.user("owner")
	ws := e.family(ctx, "Home")
	e.svc.WithIntegration(nil)
	e.wantCode(del(e, ctx, ws), codes.FailedPrecondition, "integration not configured")
	e.wantOrder()
	if n := e.count(`SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, ws); n != 1 {
		t.Error("the workspace was deleted")
	}
}

func TestLastMemberLeavingFansOut(t *testing.T) {
	e := newResetEnv(t)
	_, ctx := e.user("owner")
	ws := e.family(ctx, "Home")
	if _, err := e.svc.LeaveWorkspace(ctx, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: ws}); err != nil {
		t.Fatal(err)
	}
	e.wantOrder("integration", "billing", "finance")
	if n := e.count(`SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, ws); n != 0 {
		t.Error("the workspace stayed")
	}
}

func TestMembersWithoutAnIdentityAreListedEmpty(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	gone, gctx := e.user("gone")
	ws := e.family(octx, "Home")
	e.join(octx, ws, gctx)
	e.idn.Remove(gone)
	r, err := e.svc.ListMembers(octx, &workspacev1.ListMembersRequest{WorkspaceId: ws})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Members) != 2 {
		t.Fatalf("%d members, want 2", len(r.Members))
	}
	for _, m := range r.Members {
		switch m.UserId {
		case owner:
			if m.Email != e.email("owner") || m.DisplayName != "owner" {
				t.Errorf("owner %q %q", m.Email, m.DisplayName)
			}
		case gone:
			if m.Email != "" || m.DisplayName != "" {
				t.Errorf("unknown user %q %q, want empty", m.Email, m.DisplayName)
			}
		}
	}
	if e.idn.Calls() < 1 {
		t.Error("identity was not asked")
	}
}

func TestSetUserLimitNeedsALiveIdentityUser(t *testing.T) {
	e := newEnv(t)
	_, admin := e.user("admin")
	id, _ := e.user("target")
	if _, err := e.svc.SetUserLimit(admin, &workspacev1.SetUserLimitRequest{UserId: id, MaxFamilies: 2}); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.ListUserLimits(admin, &workspacev1.ListUserLimitsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, l := range r.Limits {
		if l.UserId == id {
			found = l.Email == e.email("target") && l.MaxFamilies == 2
		}
	}
	if !found {
		t.Error("the limit is not listed with the e-mail from identity")
	}
	e.idn.Remove(id)
	_, err = e.svc.SetUserLimit(admin, &workspacev1.SetUserLimitRequest{UserId: id, MaxFamilies: 3})
	e.wantCode(err, codes.NotFound, "unknown user")
	_, err = e.svc.GetUserLimit(admin, &workspacev1.GetUserLimitRequest{UserId: id})
	e.wantCode(err, codes.NotFound, "unknown user")
}

func TestPurgeDeletedUsers(t *testing.T) {
	e := newResetEnv(t)
	gone, gctx := e.user("gone")
	_, octx := e.user("owner")
	keepID, kctx := e.user("keep")
	personal := e.personal(gctx)
	owned := e.family(gctx, "Mine")
	e.join(gctx, owned, kctx) // another member is in a family the deleted user owns: it goes anyway
	other := e.family(octx, "Theirs")
	e.join(octx, other, gctx)
	// a pending invitation of the deleted user, a limit of their own and a limit they set
	if _, err := e.svc.CreateInvite(gctx, &workspacev1.CreateInviteRequest{WorkspaceId: owned, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CreateInvite(octx, &workspacev1.CreateInviteRequest{WorkspaceId: other, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO workspace_user_limits (user_id, max_families, set_by) VALUES ($1::uuid, 2, $1::uuid)`, gone); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO workspace_user_limits (user_id, max_families, set_by) VALUES ($1::uuid, 2, $2::uuid)`, keepID, gone); err != nil {
		t.Fatal(err)
	}
	e.order = nil

	p := identityclient.NewFakePurger()
	p.Delete(gone, time.Now())
	n, err := e.svc.PurgeDeletedUsers(context.Background(), p, 10, 3)
	if err != nil || n != 1 {
		t.Fatalf("purged %d, %v; want 1", n, err)
	}
	if !p.Marked(PurgeService, gone) {
		t.Error("the user was not marked purged")
	}
	for _, ws := range []string{personal, owned} {
		if c := e.count(`SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, ws); c != 0 {
			t.Errorf("workspace %s of the deleted user stayed", ws)
		}
	}
	if got := e.fin.Deleted(); len(got) != 2 {
		t.Errorf("finance deleted %v, want the two workspaces of the user", got)
	}
	if c := e.count(`SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, other); c != 1 {
		t.Error("a family of somebody else was deleted")
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM workspace_members WHERE user_id::text = $1`:                                                  0,
		`SELECT count(*) FROM workspace_user_limits WHERE user_id::text = $1`:                                              0,
		`SELECT count(*) FROM workspace_user_limits WHERE set_by IS NULL AND user_id::text = '` + keepID + `' AND $1 = $1`: 1,
		`SELECT count(*) FROM workspace_invites WHERE created_by::text = $1 AND revoked_at IS NULL`:                        0,
	} {
		if c := e.count(q, gone); c != want {
			t.Errorf("%s: %d, want %d", q, c, want)
		}
	}
	// the invitation of the other family is still pending
	if c := e.count(`SELECT count(*) FROM workspace_invites WHERE workspace_id::text = $1 AND revoked_at IS NULL AND used_at IS NULL`, other); c != 1 {
		t.Errorf("%d pending invitations in the other family, want 1", c)
	}
	// nothing left to do: a second run marks nobody
	if n, err := e.svc.PurgeDeletedUsers(context.Background(), p, 10, 3); err != nil || n != 0 {
		t.Errorf("second run: %d, %v", n, err)
	}
}

func TestPurgeDeletedUsersRetriesAFailedUser(t *testing.T) {
	e := newResetEnv(t)
	gone, gctx := e.user("gone")
	e.personal(gctx)
	p := identityclient.NewFakePurger()
	p.Delete(gone, time.Now())
	e.fin.Err = errors.New("finance down")
	n, err := e.svc.PurgeDeletedUsers(context.Background(), p, 10, 3)
	if err != nil || n != 0 {
		t.Fatalf("%d, %v; want 0 and no error (the user is retried later)", n, err)
	}
	if p.Marked(PurgeService, gone) {
		t.Fatal("marked purged although finance failed")
	}
	e.fin.Err = nil
	if n, err := e.svc.PurgeDeletedUsers(context.Background(), p, 10, 3); err != nil || n != 1 {
		t.Fatalf("retry: %d, %v", n, err)
	}
}
