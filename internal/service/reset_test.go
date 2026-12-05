package service

import (
	"context"
	"errors"
	"testing"

	"github.com/huponx/gocommon/billingclient"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/integrationclient"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"google.golang.org/grpc/codes"
)

// resetEnv wires three fake services that write the order of their calls into one list.
type resetEnv struct {
	*env
	fin   *financeclient.FakeResetter
	bill  *billingclient.FakeResetter
	integ *integrationclient.FakeResetter
	order []string
}

func newResetEnv(t *testing.T) *resetEnv {
	e := &resetEnv{env: newEnv(t), fin: financeclient.NewFakeResetter(), bill: billingclient.NewFakeResetter(), integ: integrationclient.NewFakeResetter()}
	e.fin.Hook = func(string) error { e.order = append(e.order, "finance"); return nil }
	e.bill.Hook = func(string) error { e.order = append(e.order, "billing"); return nil }
	e.integ.Hook = func(string) error { e.order = append(e.order, "integration"); return nil }
	e.svc.WithFinance(e.fin).WithBillingReset(e.bill).WithIntegration(e.integ)
	return e
}

func (e *resetEnv) personal(ctx context.Context) string {
	e.t.Helper()
	r, err := e.svc.ListWorkspaces(ctx, &workspacev1.ListWorkspacesRequest{})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, w := range r.Workspaces {
		if w.Kind == workspacev1.WorkspaceKind_WORKSPACE_KIND_PERSONAL {
			return w.Id
		}
	}
	e.t.Fatal("no personal workspace")
	return ""
}

func reset(e *resetEnv, ctx context.Context, ws, confirm string) error {
	_, err := e.svc.ResetWorkspace(ctx, &workspacev1.ResetWorkspaceRequest{WorkspaceId: ws, Confirm: confirm})
	return err
}

func (e *resetEnv) wantOrder(want ...string) {
	e.t.Helper()
	if len(e.order) != len(want) {
		e.t.Fatalf("calls %v, want %v", e.order, want)
	}
	for i := range want {
		if e.order[i] != want[i] {
			e.t.Fatalf("calls %v, want %v", e.order, want)
		}
	}
}

func TestResetWorkspaceRefusals(t *testing.T) {
	e := newResetEnv(t)
	_, ctx := e.user("owner")
	_, stranger := e.user("stranger")
	ws := e.personal(ctx)
	fam := e.family(ctx, "Home")

	e.wantCode(reset(e, ctx, fam, "RESET"), codes.FailedPrecondition, "a family")
	e.wantCode(reset(e, ctx, ws, ""), codes.InvalidArgument, "no confirmation")
	e.wantCode(reset(e, ctx, ws, "reset"), codes.InvalidArgument, "wrong confirmation")
	e.wantCode(reset(e, stranger, ws, "RESET"), codes.NotFound, "not a member")
	e.wantOrder() // nothing was called

	// a service that is not configured: refused, nothing called, so a reset never clears only a part
	e.svc.WithFinance(nil)
	e.wantCode(reset(e, ctx, ws, "RESET"), codes.FailedPrecondition, "finance not configured")
	e.wantOrder()
}

func TestResetWorkspaceCallsTheServicesInOrder(t *testing.T) {
	e := newResetEnv(t)
	_, ctx := e.user("owner")
	ws := e.personal(ctx)
	if err := reset(e, ctx, ws, "RESET"); err != nil {
		t.Fatal(err)
	}
	e.wantOrder("integration", "billing", "finance")
	for _, c := range [][]string{e.fin.Calls(), e.bill.Calls(), e.integ.Calls()} {
		if len(c) != 1 || c[0] != ws {
			t.Errorf("calls %v, want [%s]", c, ws)
		}
	}
	// the workspace and its membership stay
	if got := e.personal(ctx); got != ws {
		t.Errorf("personal workspace %s, want %s", got, ws)
	}
}

func TestResetWorkspaceStepFailsAndRunsAgain(t *testing.T) {
	e := newResetEnv(t)
	_, ctx := e.user("owner")
	ws := e.personal(ctx)
	e.bill.Err = errors.New("billing down")
	if err := reset(e, ctx, ws, "RESET"); err == nil {
		t.Fatal("want the error of billing")
	}
	e.wantOrder("integration", "billing") // finance is not called after a failed step
	e.bill.Err = nil
	if err := reset(e, ctx, ws, "RESET"); err != nil {
		t.Fatalf("second run: %v", err)
	}
	e.wantOrder("integration", "billing", "integration", "billing", "finance")
}
