package service

import (
	"context"
	"errors"

	"github.com/huponx/gocommon/apperror"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"github.com/huponx/workspace/internal/store"
)

// The directory RPCs are for the services that hold only a workspace id (finance, billing). They run with a service
// token (workspace:directory:read), so nothing here depends on the user of the call.

// maxDirectoryBatch bounds BatchGetWorkspaces.
const maxDirectoryBatch = 500

func directoryMembers(list []store.DirectoryMember) []*workspacev1.DirectoryMember {
	out := make([]*workspacev1.DirectoryMember, 0, len(list))
	for _, m := range list {
		out = append(out, &workspacev1.DirectoryMember{UserId: m.UserID, Role: roleEnum(m.Role)})
	}
	return out
}

// GetWorkspaceInfo implements workspacev1.WorkspaceServiceServer.
func (s *Service) GetWorkspaceInfo(ctx context.Context, req *workspacev1.GetWorkspaceInfoRequest) (*workspacev1.GetWorkspaceInfoResponse, error) {
	if req.GetWorkspaceId() == "" {
		return nil, apperror.InvalidArgument("workspace_id is required")
	}
	i, err := s.st.Info(ctx, req.GetWorkspaceId())
	if errors.Is(err, store.ErrNotFound) {
		return nil, apperror.NotFound("workspace not found")
	}
	if err != nil {
		return nil, internal(err)
	}
	return &workspacev1.GetWorkspaceInfoResponse{WorkspaceId: i.ID, Kind: kindEnum(i.Kind), Name: i.Name}, nil
}

// ListWorkspaceMembers implements workspacev1.WorkspaceServiceServer.
func (s *Service) ListWorkspaceMembers(ctx context.Context, req *workspacev1.ListWorkspaceMembersRequest) (*workspacev1.ListWorkspaceMembersResponse, error) {
	if req.GetWorkspaceId() == "" {
		return nil, apperror.InvalidArgument("workspace_id is required")
	}
	list, err := s.st.MemberRoles(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, internal(err)
	}
	return &workspacev1.ListWorkspaceMembersResponse{Members: directoryMembers(list)}, nil
}

// IsWorkspaceMember implements workspacev1.WorkspaceServiceServer.
func (s *Service) IsWorkspaceMember(ctx context.Context, req *workspacev1.IsWorkspaceMemberRequest) (*workspacev1.IsWorkspaceMemberResponse, error) {
	if req.GetWorkspaceId() == "" || req.GetUserId() == "" {
		return nil, apperror.InvalidArgument("workspace_id and user_id are required")
	}
	role, _, err := s.st.Role(ctx, req.GetWorkspaceId(), req.GetUserId())
	if errors.Is(err, store.ErrNotFound) {
		return &workspacev1.IsWorkspaceMemberResponse{}, nil
	}
	if err != nil {
		return nil, internal(err)
	}
	return &workspacev1.IsWorkspaceMemberResponse{Member: true, Role: roleEnum(role)}, nil
}

// BatchGetWorkspaces implements workspacev1.WorkspaceServiceServer.
func (s *Service) BatchGetWorkspaces(ctx context.Context, req *workspacev1.BatchGetWorkspacesRequest) (*workspacev1.BatchGetWorkspacesResponse, error) {
	ids := req.GetWorkspaceIds()
	if len(ids) > maxDirectoryBatch {
		return nil, apperror.InvalidArgument("at most 500 workspace ids")
	}
	out := &workspacev1.BatchGetWorkspacesResponse{}
	if len(ids) == 0 {
		return out, nil
	}
	list, err := s.st.Directory(ctx, ids)
	if err != nil {
		return nil, internal(err)
	}
	for _, e := range list {
		out.Workspaces = append(out.Workspaces, &workspacev1.WorkspaceDirectoryEntry{
			WorkspaceId: e.ID, Kind: kindEnum(e.Kind), Name: e.Name, Members: directoryMembers(e.Members),
		})
	}
	return out, nil
}
