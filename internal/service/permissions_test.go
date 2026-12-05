package service

import (
	"testing"

	"github.com/huponx/gocommon/grpcserver"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
)

// Every RPC of WorkspaceService has exactly one rule and every name in them is declared in permissions.proto.
func TestCoverage(t *testing.T) {
	grpcserver.CheckCoverage(t, workspacev1.File_workspace_v1_workspace_proto, workspacev1.File_workspace_v1_permissions_proto)
	for _, m := range workspacev1.WorkspaceService_ServiceDesc.Methods {
		full := "/" + workspacev1.WorkspaceService_ServiceDesc.ServiceName + "/" + m.MethodName
		if _, ok := Permissions[full]; !ok {
			t.Errorf("%s is not in Permissions", full)
		}
	}
}

func TestPermissionsOfTheMethods(t *testing.T) {
	cases := map[string]string{
		"ListWorkspaces": "workspace:workspace:read", "GetMembership": "workspace:workspace:read",
		"ListMembers": "workspace:workspace:read", "ListInvites": "workspace:workspace:read",
		"CreateWorkspace": "workspace:workspace:write", "ResetWorkspace": "workspace:workspace:write", "CreateInvite": "workspace:workspace:write",
		"AcceptInvite": "workspace:workspace:write", "TransferOwnership": "workspace:workspace:write",
		"GetWorkspaceLimits": "workspace:limits:read", "ListUserLimits": "workspace:limits:read", "GetUserLimit": "workspace:limits:read",
		"SetWorkspaceLimits": "workspace:limits:write", "SetUserLimit": "workspace:limits:write",
	}
	for m, want := range cases {
		r := Permissions["/workspace.v1.WorkspaceService/"+m]
		if len(r.Any) != 1 || r.Any[0] != want || len(r.All) != 0 || r.Public {
			t.Errorf("%s: %+v, want %s", m, r, want)
		}
	}
}
