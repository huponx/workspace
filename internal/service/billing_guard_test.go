package service

import (
	"context"
	"errors"
	"testing"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/billingclient"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"google.golang.org/grpc/codes"
)

// guardBills needs no database: blocked, allowed when nothing is owned, fail-open on error, off when not configured.
func TestGuardBills(t *testing.T) {
	ctx := context.Background()
	fake := billingclient.NewFake()
	fake.Set("w", "bob", billingclient.Owned{SharedBills: 2, SharedTemplates: 1})
	s := (&Service{}).WithBilling(fake, nil)

	err := s.guardBills(ctx, "w", "bob")
	ae := apperror.From(err)
	if err == nil || ae.Code != codes.FailedPrecondition || ae.Reason != ReasonBillsMustTransfer || ae.Params["count"] != "3" {
		t.Fatalf("blocked: %v (%+v)", err, ae)
	}
	if err := s.guardBills(ctx, "w", "alice"); err != nil {
		t.Errorf("zero owned: %v", err)
	}
	// only shared templates block too
	fake.Set("w", "carol", billingclient.Owned{SharedTemplates: 1})
	if err := s.guardBills(ctx, "w", "carol"); apperror.From(err).Reason != ReasonBillsMustTransfer {
		t.Errorf("templates only: %v", err)
	}
	// billing down: fail open
	fake.Err = errors.New("unavailable")
	if err := s.guardBills(ctx, "w", "bob"); err != nil {
		t.Errorf("fail-open: %v", err)
	}
	// not configured
	if err := (&Service{}).guardBills(ctx, "w", "bob"); err != nil {
		t.Errorf("not configured: %v", err)
	}
	if err := (&Service{}).WithBilling(nil, nil).guardBills(ctx, "w", "bob"); err != nil {
		t.Errorf("nil counter: %v", err)
	}
}

// RemoveMember and LeaveWorkspace go through the guard (database needed).
func TestBillsMustTransferOnRemoveAndLeave(t *testing.T) {
	e := newEnv(t)
	ownerID, owner := e.user("owner")
	memberID, member := e.user("member")
	_, other := e.user("other")
	ws := e.family(owner, "Home")
	for _, c := range []struct {
		ctx context.Context
	}{{member}, {other}} {
		r, err := e.svc.CreateInvite(owner, &workspacev1.CreateInviteRequest{WorkspaceId: ws, Role: workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.AcceptInvite(c.ctx, &workspacev1.AcceptInviteRequest{Token: tokenOf(r.Link)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = ownerID
	fake := billingclient.NewFake()
	e.svc.WithBilling(fake, nil)
	fake.Set(ws, memberID, billingclient.Owned{SharedBills: 1})

	_, err := e.svc.RemoveMember(owner, &workspacev1.RemoveMemberRequest{WorkspaceId: ws, UserId: memberID})
	if apperror.From(err).Reason != ReasonBillsMustTransfer {
		t.Fatalf("remove: %v", err)
	}
	_, err = e.svc.LeaveWorkspace(member, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: ws})
	if apperror.From(err).Reason != ReasonBillsMustTransfer {
		t.Fatalf("leave: %v", err)
	}
	// handed over: the member may leave; billing down: the other one leaves anyway (fail-open)
	fake.Set(ws, memberID, billingclient.Owned{})
	if _, err := e.svc.LeaveWorkspace(member, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: ws}); err != nil {
		t.Fatalf("leave after transfer: %v", err)
	}
	fake.Err = errors.New("down")
	if _, err := e.svc.LeaveWorkspace(other, &workspacev1.LeaveWorkspaceRequest{WorkspaceId: ws}); err != nil {
		t.Fatalf("fail-open leave: %v", err)
	}
}
