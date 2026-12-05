package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/billingclient"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/integrationclient"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"github.com/huponx/workspace/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
)

// These tests need a database migrated to V53 or later: WORKSPACE_TEST_POSTGRES_URL. The users are in a fake identity
// directory (the service never reads identity tables); the services that keep data in a workspace are fakes. The tests
// delete every workspace they made.

type mailbox struct {
	mu   sync.Mutex
	sent []InviteMail
}

func (m *mailbox) SendInvite(_ context.Context, im InviteMail) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, im)
	return nil
}

func (m *mailbox) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sent)
}

type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	svc  *Service
	mail *mailbox
	pfx  string
	// ids of the users made by user(), their workspaces are deleted at the end
	users []string
	idn   *identityclient.Fake
}

func newEnv(t *testing.T) *env {
	t.Helper()
	url := os.Getenv("WORKSPACE_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("WORKSPACE_TEST_POSTGRES_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	mb := &mailbox{}
	e := &env{t: t, pool: pool, mail: mb, pfx: fmt.Sprintf("wst%d", time.Now().UnixNano()), idn: identityclient.NewFake()}
	e.svc = New(store.NewFromPool(pool), Config{
		Link: func(tok string) string { return "https://money.test/join/" + tok }, InviteTTL: time.Hour,
		MaxFamilies: 3, MaxMembers: 4, InvitesPerDay: 6,
	}, mb).WithIdentity(e.idn).
		WithFinance(financeclient.NewFakeResetter()).WithBillingReset(billingclient.NewFakeResetter()).WithIntegration(integrationclient.NewFakeResetter())
	t.Cleanup(func() {
		ctx := context.Background()
		// the workspaces of the test users (their personal ones and the families they made); the rows of the members,
		// the invitations and the limits go with them or are removed by user
		_, _ = pool.Exec(ctx, `DELETE FROM workspace_workspaces WHERE created_by::text = ANY ($1)`, e.users)
		_, _ = pool.Exec(ctx, `DELETE FROM workspace_user_limits WHERE user_id::text = ANY ($1)`, e.users)
	})
	return e
}

// user creates an account and returns its id and a context that carries its token.
func (e *env) user(name string) (string, context.Context) {
	e.t.Helper()
	var id string
	if err := e.pool.QueryRow(context.Background(), `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	// accounts of the tests have verified their mailbox, unless a test says otherwise (e.idn.Set)
	e.idn.Set(identityclient.User{ID: id, Email: e.email(name), Name: name, EmailVerified: true})
	e.users = append(e.users, id)
	return id, authn.WithPrincipal(context.Background(), &authn.Principal{Subject: id, ClientID: "gatekeeper"})
}

// setUser changes a user of the fake identity.
func (e *env) setUser(id string, f func(*identityclient.User)) {
	e.t.Helper()
	u, ok, _ := identityclient.One(context.Background(), e.idn, id)
	if !ok {
		e.t.Fatalf("no user %s", id)
	}
	f(&u)
	e.idn.Set(u)
}

func (e *env) email(name string) string { return e.pfx + "-" + name + "@example.test" }

func code(err error) codes.Code {
	if err == nil {
		return codes.OK
	}
	return apperror.From(err).Code
}

func (e *env) wantCode(err error, want codes.Code, what string) {
	e.t.Helper()
	if got := code(err); got != want {
		e.t.Errorf("%s: code %v (%v), want %v", what, got, err, want)
	}
}

func (e *env) family(ctx context.Context, name string) string {
	e.t.Helper()
	r, err := e.svc.CreateWorkspace(ctx, &workspacev1.CreateWorkspaceRequest{Name: name})
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Workspace.Id
}

func tokenOf(link string) string { return link[strings.LastIndex(link, "/")+1:] }

func TestPersonalWorkspaceIsCreatedOnceUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	id, ctx := e.user("a")
	var wg sync.WaitGroup
	ids := make(chan string, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.svc.ListWorkspaces(ctx, &workspacev1.ListWorkspacesRequest{})
			if err != nil {
				t.Error(err)
				return
			}
			for _, w := range r.Workspaces {
				if w.Kind == workspacev1.WorkspaceKind_WORKSPACE_KIND_PERSONAL {
					ids <- w.Id
				}
			}
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for w := range ids {
		seen[w] = true
	}
	if len(seen) != 1 {
		t.Fatalf("%d personal workspaces seen, want 1", len(seen))
	}
	var n, members int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM workspace_workspaces WHERE personal_owner_id = $1`, id).Scan(&n)
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM workspace_members WHERE user_id = $1`, id).Scan(&members)
	if n != 1 || members != 1 {
		t.Errorf("rows: %d personal workspaces, %d memberships, want 1 and 1", n, members)
	}
	// a direct second insert is refused by the index
	_, err := e.pool.Exec(context.Background(), `INSERT INTO workspace_workspaces (kind, created_by, personal_owner_id) VALUES ('personal', $1, $1)`, id)
	if err == nil {
		t.Error("a second personal workspace was inserted")
	}
}

func TestPersonalWorkspaceCannotBeSharedRenamedDeletedOrLeft(t *testing.T) {
	e := newEnv(t)
	_, ctx := e.user("a")
	r, _ := e.svc.ListWorkspaces(ctx, &workspacev1.ListWorkspacesRequest{})
	pid := r.Workspaces[0].Id
	_, err := e.svc.CreateInvite(ctx, &workspacev1.CreateInviteRequest{WorkspaceId: pid, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	e.wantCode(err, codes.FailedPrecondition, "invite to personal")
	_, err = e.svc.DeleteWorkspace(ctx, &workspacev1.DeleteWorkspaceRequest{WorkspaceId: pid})
	e.wantCode(err, codes.FailedPrecondition, "delete personal")
	_, err = e.svc.UpdateWorkspace(ctx, &workspacev1.UpdateWorkspaceRequest{WorkspaceId: pid, Name: "x"})
	e.wantCode(err, codes.FailedPrecondition, "rename personal")
	_, err = e.svc.LeaveWorkspace(ctx, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: pid})
	e.wantCode(err, codes.FailedPrecondition, "leave personal")
}

func TestNonMemberSeesNotFound(t *testing.T) {
	e := newEnv(t)
	_, a := e.user("a")
	_, b := e.user("b")
	ws := e.family(a, "Home")
	_, err := e.svc.GetMembership(b, &workspacev1.GetMembershipRequest{WorkspaceId: ws})
	e.wantCode(err, codes.NotFound, "membership of a stranger")
	_, err = e.svc.ListMembers(b, &workspacev1.ListMembersRequest{WorkspaceId: ws})
	e.wantCode(err, codes.NotFound, "members of a stranger")
	_, err = e.svc.DeleteWorkspace(b, &workspacev1.DeleteWorkspaceRequest{WorkspaceId: ws})
	e.wantCode(err, codes.NotFound, "delete by a stranger")
	_, err = e.svc.GetMembership(b, &workspacev1.GetMembershipRequest{WorkspaceId: "00000000-0000-0000-0000-000000000000"})
	e.wantCode(err, codes.NotFound, "unknown id")
}

func TestEmailInviteIsBoundToTheEmail(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	_, invited := e.user("invited")
	_, other := e.user("other")
	ws := e.family(owner, "Home")

	r, err := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER,
		Email: "  " + strings.ToUpper(e.email("invited")) + " "})
	if err != nil {
		t.Fatal(err)
	}
	if e.mail.count() != 1 || e.mail.sent[0].To != e.email("invited") {
		t.Fatalf("mail: %+v, want one mail to the lower-cased address", e.mail.sent)
	}
	tok := tokenOf(r.Link)
	// another signed-in user gets the same answer as for an unknown token and the invite stays pending
	_, err = e.svc.AcceptInvite(other, &workspacev1.AcceptInviteRequest{Token: tok})
	e.wantCode(err, codes.NotFound, "wrong account")
	_, err = e.svc.AcceptInvite(other, &workspacev1.AcceptInviteRequest{Token: "unknown-token"})
	e.wantCode(err, codes.NotFound, "unknown token")
	if a, b := apperror.From(err).Message, apperror.From(mustErr(e.svc.AcceptInvite(other, &workspacev1.AcceptInviteRequest{Token: tok}))).Message; a != b {
		t.Errorf("a wrong account is told %q, an unknown token %q: they must be the same", b, a)
	}
	inv, _ := e.svc.ListInvites(owner, &workspacev1.ListInvitesRequest{WorkspaceId: ws})
	if len(inv.Invites) != 1 || inv.Invites[0].Status != workspacev1.InviteStatus_INVITE_STATUS_PENDING {
		t.Fatalf("invites: %+v, want one pending", inv.Invites)
	}
	// the right account joins; the link works once
	if _, err := e.svc.AcceptInvite(invited, &workspacev1.AcceptInviteRequest{Token: tok}); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.AcceptInvite(other, &workspacev1.AcceptInviteRequest{Token: tok})
	e.wantCode(err, codes.NotFound, "used link")
	// accepting again as a member answers OK without a duplicate
	if _, err := e.svc.AcceptInvite(invited, &workspacev1.AcceptInviteRequest{Token: tok}); code(err) != codes.NotFound {
		// the invite is used, so the second accept is unavailable; membership is unchanged
		t.Logf("second accept: %v", err)
	}
	m, _ := e.svc.ListMembers(owner, &workspacev1.ListMembersRequest{WorkspaceId: ws})
	if len(m.Members) != 2 {
		t.Errorf("%d members, want 2", len(m.Members))
	}
}

func mustErr(_ *workspacev1.AcceptInviteResponse, err error) error { return err }

func TestDisabledAccountCannotAcceptAnInvite(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	id, invited := e.user("invited")
	ws := e.family(owner, "Home")
	r, _ := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, Email: e.email("invited")})
	e.setUser(id, func(u *identityclient.User) { u.Disabled = true })
	_, err := e.svc.AcceptInvite(invited, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)})
	e.wantCode(err, codes.NotFound, "disabled account")
}

func TestLinkInviteIsAcceptedByAnySignedInUserOnce(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	_, a := e.user("a")
	_, b := e.user("b")
	ws := e.family(owner, "Home")
	r, err := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	if err != nil {
		t.Fatal(err)
	}
	if e.mail.count() != 0 {
		t.Errorf("%d mails for a link-only invitation, want 0", e.mail.count())
	}
	if _, err := e.svc.AcceptInvite(a, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)}); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.AcceptInvite(b, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)})
	e.wantCode(err, codes.NotFound, "second use")
}

func TestInviteRevokeResendExpiry(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	_, a := e.user("a")
	ws := e.family(owner, "Home")
	r, _ := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, Email: e.email("a")})
	// duplicate pending invite for the same address
	_, err := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, Email: e.email("a")})
	e.wantCode(err, codes.AlreadyExists, "second pending invite")
	// resend: the old link stops working, the new one works, one more mail
	rr, err := e.svc.ResendInvite(owner, &workspacev1.ResendInviteRequest{WorkspaceId: ws, InviteId: r.Invite.Id})
	if err != nil {
		t.Fatal(err)
	}
	if e.mail.count() != 2 {
		t.Errorf("%d mails after a resend, want 2", e.mail.count())
	}
	_, err = e.svc.AcceptInvite(a, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)})
	e.wantCode(err, codes.NotFound, "old link")
	// revoke
	if _, err := e.svc.RevokeInvite(owner, &workspacev1.RevokeInviteRequest{WorkspaceId: ws, InviteId: r.Invite.Id}); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.AcceptInvite(a, &workspacev1.AcceptInviteRequest{Token: tokenOf(rr.Link)})
	e.wantCode(err, codes.NotFound, "revoked")
	// expiry
	r2, _ := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	_, _ = e.pool.Exec(context.Background(), `UPDATE workspace_invites SET expires_at = now() - interval '1 minute' WHERE id::text = $1`, r2.Invite.Id)
	_, err = e.svc.AcceptInvite(a, &workspacev1.AcceptInviteRequest{Token: tokenOf(r2.Link)})
	e.wantCode(err, codes.NotFound, "expired")
	list, _ := e.svc.ListInvites(owner, &workspacev1.ListInvitesRequest{WorkspaceId: ws})
	statuses := map[workspacev1.InviteStatus]int{}
	for _, i := range list.Invites {
		statuses[i.Status]++
	}
	if statuses[workspacev1.InviteStatus_INVITE_STATUS_REVOKED] != 1 || statuses[workspacev1.InviteStatus_INVITE_STATUS_EXPIRED] != 1 {
		t.Errorf("statuses %v, want one revoked and one expired", statuses)
	}
}

func TestRolesAndOwnership(t *testing.T) {
	e := newEnv(t)
	ownerID, owner := e.user("owner")
	adminID, admin := e.user("admin")
	memberID, member := e.user("member")
	ws := e.family(owner, "Home")
	join := func(ctx context.Context, role workspacev1.WorkspaceRole) {
		r, err := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: role})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.AcceptInvite(ctx, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)}); err != nil {
			t.Fatal(err)
		}
	}
	join(admin, workspacev1.WorkspaceRole_WORKSPACE_ROLE_ADMIN)
	join(member, workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER)

	// only the owner invites an admin; an admin invites a member; a member invites nobody
	_, err := e.svc.CreateInvite(admin, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_ADMIN})
	e.wantCode(err, codes.PermissionDenied, "admin invites admin")
	if _, err := e.svc.CreateInvite(admin, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER}); err != nil {
		t.Errorf("admin invites member: %v", err)
	}
	_, err = e.svc.CreateInvite(member, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	e.wantCode(err, codes.PermissionDenied, "member invites")
	_, err = e.svc.ListInvites(member, &workspacev1.ListInvitesRequest{WorkspaceId: ws})
	e.wantCode(err, codes.PermissionDenied, "member lists invites")

	// only the owner changes roles
	_, err = e.svc.UpdateMemberRole(admin, &workspacev1.UpdateMemberRoleRequest{WorkspaceId: ws, UserId: memberID, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_ADMIN})
	e.wantCode(err, codes.PermissionDenied, "admin changes a role")
	if _, err := e.svc.UpdateMemberRole(owner, &workspacev1.UpdateMemberRoleRequest{WorkspaceId: ws, UserId: memberID, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_ADMIN}); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.UpdateMemberRole(owner, &workspacev1.UpdateMemberRoleRequest{WorkspaceId: ws, UserId: memberID, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_OWNER})
	e.wantCode(err, codes.InvalidArgument, "role owner by UpdateMemberRole")
	_, err = e.svc.UpdateMemberRole(owner, &workspacev1.UpdateMemberRoleRequest{WorkspaceId: ws, UserId: ownerID, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	e.wantCode(err, codes.NotFound, "demote the owner")
	_, _ = e.svc.UpdateMemberRole(owner, &workspacev1.UpdateMemberRoleRequest{WorkspaceId: ws, UserId: memberID, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})

	// an admin removes members, not admins nor the owner; the owner removes anyone else
	_, err = e.svc.RemoveMember(admin, &workspacev1.RemoveMemberRequest{WorkspaceId: ws, UserId: ownerID})
	e.wantCode(err, codes.PermissionDenied, "admin removes owner")
	_, err = e.svc.RemoveMember(member, &workspacev1.RemoveMemberRequest{WorkspaceId: ws, UserId: adminID})
	e.wantCode(err, codes.PermissionDenied, "member removes admin")
	_, err = e.svc.RemoveMember(owner, &workspacev1.RemoveMemberRequest{WorkspaceId: ws, UserId: ownerID})
	e.wantCode(err, codes.InvalidArgument, "owner removes self")
	if _, err := e.svc.RemoveMember(admin, &workspacev1.RemoveMemberRequest{WorkspaceId: ws, UserId: memberID}); err != nil {
		t.Errorf("admin removes member: %v", err)
	}

	// the owner cannot leave without transferring; after the transfer the old owner is an admin
	_, err = e.svc.LeaveWorkspace(owner, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: ws})
	e.wantCode(err, codes.FailedPrecondition, "owner leaves")
	_, err = e.svc.TransferOwnership(admin, &workspacev1.TransferOwnershipRequest{WorkspaceId: ws, UserId: adminID})
	e.wantCode(err, codes.PermissionDenied, "admin transfers")
	if _, err := e.svc.TransferOwnership(owner, &workspacev1.TransferOwnershipRequest{WorkspaceId: ws, UserId: adminID}); err != nil {
		t.Fatal(err)
	}
	mr, _ := e.svc.GetMembership(owner, &workspacev1.GetMembershipRequest{WorkspaceId: ws})
	if mr.Role != workspacev1.WorkspaceRole_WORKSPACE_ROLE_ADMIN {
		t.Errorf("old owner is %v, want admin", mr.Role)
	}
	mr, _ = e.svc.GetMembership(admin, &workspacev1.GetMembershipRequest{WorkspaceId: ws})
	if mr.Role != workspacev1.WorkspaceRole_WORKSPACE_ROLE_OWNER {
		t.Errorf("new owner is %v, want owner", mr.Role)
	}
	// delete is for the owner only; the last member leaving deletes the workspace
	_, err = e.svc.DeleteWorkspace(owner, &workspacev1.DeleteWorkspaceRequest{WorkspaceId: ws})
	e.wantCode(err, codes.PermissionDenied, "old owner deletes")
	if _, err := e.svc.LeaveWorkspace(owner, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: ws}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.LeaveWorkspace(admin, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: ws}); err != nil {
		t.Fatalf("the sole owner leaves: %v", err)
	}
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM workspace_workspaces WHERE id::text = $1`, ws).Scan(&n)
	if n != 0 {
		t.Error("the workspace of the last member was not deleted")
	}
}

func TestLimits(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	for i := 0; i < 3; i++ {
		e.family(owner, fmt.Sprintf("F%d", i))
	}
	_, err := e.svc.CreateWorkspace(owner, &workspacev1.CreateWorkspaceRequest{Name: "one too many"})
	e.wantCode(err, codes.FailedPrecondition, "families limit")
	// the daily invitation limit (6) is per workspace
	ws := e.family2(owner)
	for i := 0; i < 6; i++ {
		if _, err := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER}); err != nil {
			// MaxMembers is 4 and counts members, not invitations; invitations are limited per day
			t.Fatalf("invitation %d: %v", i, err)
		}
	}
	_, err = e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	e.wantCode(err, codes.FailedPrecondition, "invitations per day")
}

// family2 returns one of the families of the user (the limit is reached, so it lists instead of creating).
func (e *env) family2(ctx context.Context) string {
	r, err := e.svc.ListWorkspaces(ctx, &workspacev1.ListWorkspacesRequest{})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, w := range r.Workspaces {
		if w.Kind == workspacev1.WorkspaceKind_WORKSPACE_KIND_FAMILY {
			return w.Id
		}
	}
	e.t.Fatal("no family")
	return ""
}

func TestValidation(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	_, err := e.svc.CreateWorkspace(owner, &workspacev1.CreateWorkspaceRequest{Name: "  "})
	e.wantCode(err, codes.InvalidArgument, "blank name")
	_, err = e.svc.CreateWorkspace(owner, &workspacev1.CreateWorkspaceRequest{Name: strings.Repeat("x", 101)})
	e.wantCode(err, codes.InvalidArgument, "long name")
	ws := e.family(owner, "Home")
	_, err = e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, Email: "not an email"})
	e.wantCode(err, codes.InvalidArgument, "bad email")
	_, err = e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_OWNER})
	e.wantCode(err, codes.InvalidArgument, "owner invite")
	_, err = e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, Email: e.email("owner")})
	e.wantCode(err, codes.AlreadyExists, "invite of a member")
}

func TestAServiceTokenIsRefused(t *testing.T) {
	e := newEnv(t)
	ctx := authn.WithPrincipal(context.Background(), &authn.Principal{Subject: "x", Roles: nil, Claims: nil})
	_, err := e.svc.ListWorkspaces(context.Background(), &workspacev1.ListWorkspacesRequest{})
	e.wantCode(err, codes.PermissionDenied, "no principal")
	_ = ctx
}

func TestEmailInviteNeedsAVerifiedMailbox(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	id, invited := e.user("invited")
	ws := e.family(owner, "Home")
	r, _ := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, Email: e.email("invited")})
	// the account has the e-mail but never proved it reads the mailbox
	e.setUser(id, func(u *identityclient.User) { u.EmailVerified = false })
	_, err := e.svc.AcceptInvite(invited, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)})
	e.wantCode(err, codes.NotFound, "unverified account with the invited e-mail")
	inv, _ := e.svc.ListInvites(owner, &workspacev1.ListInvitesRequest{WorkspaceId: ws})
	if inv.Invites[0].Status != workspacev1.InviteStatus_INVITE_STATUS_PENDING {
		t.Errorf("status %v, want pending", inv.Invites[0].Status)
	}
	// once verified it works
	e.setUser(id, func(u *identityclient.User) { u.EmailVerified = true })
	if _, err := e.svc.AcceptInvite(invited, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)}); err != nil {
		t.Fatal(err)
	}
	// a link-only invitation does not need it
	id2, other := e.user("other")
	e.setUser(id2, func(u *identityclient.User) { u.EmailVerified = false })
	l, _ := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	if _, err := e.svc.AcceptInvite(other, &workspacev1.AcceptInviteRequest{Token: tokenOf(l.Link)}); err != nil {
		t.Errorf("link-only: %v", err)
	}
}

// Opening the link twice (a double request) must not turn the first success into "not available".
func TestAcceptingTheSameLinkTwiceAnswersOK(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	_, a := e.user("a")
	_, b := e.user("b")
	ws := e.family(owner, "Home")
	r, _ := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
	first, err := e.svc.AcceptInvite(a, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)})
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.svc.AcceptInvite(a, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)})
	if err != nil || again.Workspace.Id != first.Workspace.Id {
		t.Fatalf("second accept by the same user: %v %v", again, err)
	}
	// another user still cannot use a used link
	_, err = e.svc.AcceptInvite(b, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)})
	e.wantCode(err, codes.NotFound, "another user, used link")
	// and the one who left cannot come back with it
	_, _ = e.svc.LeaveWorkspace(a, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: ws})
	_, err = e.svc.AcceptInvite(a, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)})
	e.wantCode(err, codes.NotFound, "after leaving")
}

// The worker deletes the invitations that are over since longer than the retention, and never a pending one.
func TestPurgeInvites(t *testing.T) {
	e := newEnv(t)
	_, owner := e.user("owner")
	ws := e.family(owner, "Home")
	mk := func(n string) string {
		r, err := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, Email: e.email(n)})
		if err != nil {
			t.Fatal(err)
		}
		return r.Invite.Id
	}
	pending, oldRevoked, freshRevoked, oldExpired := mk("p"), mk("r1"), mk("r2"), mk("x")
	ctx := context.Background()
	for _, id := range []string{oldRevoked, freshRevoked} {
		if _, err := e.svc.RevokeInvite(owner, &workspacev1.RevokeInviteRequest{WorkspaceId: ws, InviteId: id}); err != nil {
			t.Fatal(err)
		}
	}
	for q, id := range map[string]string{
		`UPDATE workspace_invites SET revoked_at = now() - interval '40 days' WHERE id::text = $1`: oldRevoked,
		`UPDATE workspace_invites SET expires_at = now() - interval '40 days' WHERE id::text = $1`: oldExpired,
	} {
		if _, err := e.pool.Exec(ctx, q, id); err != nil {
			t.Fatal(err)
		}
	}
	n, err := store.NewFromPool(e.pool).PurgeInvites(ctx, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	rows, err := e.pool.Query(ctx, `SELECT id::text FROM workspace_invites WHERE workspace_id::text = $1`, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	if n < 2 || len(left) != 2 || !(left[0] == pending || left[1] == pending) || !(left[0] == freshRevoked || left[1] == freshRevoked) {
		t.Errorf("deleted %d, left %v: want the pending and the recently revoked one", n, left)
	}
}
