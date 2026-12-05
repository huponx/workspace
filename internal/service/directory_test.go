package service

import (
	"strconv"
	"testing"

	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"google.golang.org/grpc/codes"
)

func TestDirectoryRPCs(t *testing.T) {
	e := newEnv(t)
	owner, ctx := e.user("owner")
	stranger, _ := e.user("stranger")
	ws := e.family(ctx, "Home")

	info, err := e.svc.GetWorkspaceInfo(ctx, &workspacev1.GetWorkspaceInfoRequest{WorkspaceId: ws})
	if err != nil || info.Name != "Home" || info.Kind != workspacev1.WorkspaceKind_WORKSPACE_KIND_FAMILY {
		t.Fatalf("info: %v %v", info, err)
	}
	_, err = e.svc.GetWorkspaceInfo(ctx, &workspacev1.GetWorkspaceInfoRequest{WorkspaceId: "00000000-0000-0000-0000-000000000000"})
	e.wantCode(err, codes.NotFound, "unknown workspace")
	_, err = e.svc.GetWorkspaceInfo(ctx, &workspacev1.GetWorkspaceInfoRequest{})
	e.wantCode(err, codes.InvalidArgument, "no id")

	// whoever asks, the members come with their roles and without profile data
	ms, err := e.svc.ListWorkspaceMembers(ctx, &workspacev1.ListWorkspaceMembersRequest{WorkspaceId: ws})
	if err != nil || len(ms.Members) != 1 || ms.Members[0].UserId != owner || ms.Members[0].Role != workspacev1.WorkspaceRole_WORKSPACE_ROLE_OWNER {
		t.Fatalf("members: %v %v", ms, err)
	}
	if ms, _ = e.svc.ListWorkspaceMembers(ctx, &workspacev1.ListWorkspaceMembersRequest{WorkspaceId: "00000000-0000-0000-0000-000000000000"}); len(ms.Members) != 0 {
		t.Fatalf("unknown workspace has members: %v", ms)
	}

	in, err := e.svc.IsWorkspaceMember(ctx, &workspacev1.IsWorkspaceMemberRequest{WorkspaceId: ws, UserId: owner})
	if err != nil || !in.Member || in.Role != workspacev1.WorkspaceRole_WORKSPACE_ROLE_OWNER {
		t.Fatalf("owner: %v %v", in, err)
	}
	if in, err = e.svc.IsWorkspaceMember(ctx, &workspacev1.IsWorkspaceMemberRequest{WorkspaceId: ws, UserId: stranger}); err != nil || in.Member {
		t.Fatalf("stranger: %v %v", in, err)
	}

	b, err := e.svc.BatchGetWorkspaces(ctx, &workspacev1.BatchGetWorkspacesRequest{WorkspaceIds: []string{ws, "00000000-0000-0000-0000-000000000000"}})
	if err != nil || len(b.Workspaces) != 1 || b.Workspaces[0].WorkspaceId != ws || len(b.Workspaces[0].Members) != 1 {
		t.Fatalf("batch: %v %v", b, err)
	}
	ids := make([]string, maxDirectoryBatch+1)
	for i := range ids {
		ids[i] = strconv.Itoa(i)
	}
	_, err = e.svc.BatchGetWorkspaces(ctx, &workspacev1.BatchGetWorkspacesRequest{WorkspaceIds: ids})
	e.wantCode(err, codes.InvalidArgument, "too many")
}
