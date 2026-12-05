// Package audit says which calls of the workspace API are audit events.
package audit

import (
	"github.com/huponx/gocommon/auditclient"
	auditv1 "github.com/huponx/protogen/go/audit/v1"
)

const (
	info     = auditv1.Severity_SEVERITY_INFO
	warn     = auditv1.Severity_SEVERITY_WARN
	critical = auditv1.Severity_SEVERITY_CRITICAL

	vInternal  = auditv1.Visibility_VISIBILITY_INTERNAL
	vWorkspace = auditv1.Visibility_VISIBILITY_WORKSPACE
	vSelf      = auditv1.Visibility_VISIBILITY_SELF

	svc = "/workspace.v1.WorkspaceService/"
)

// Rules are the audited calls: who changes a workspace, its members, its invitations and the limits.
var Rules = auditclient.Rules{
	svc + "CreateWorkspace": {Category: "workspace", Action: "workspace.created", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("workspace", "resp.workspace.id"), Workspace: auditclient.WorkspaceOf("resp.workspace.id"), SuccessOnly: true},
	svc + "UpdateWorkspace": {Category: "workspace", Action: "workspace.updated", Severity: info, Visibility: vWorkspace,
		Target: auditclient.TargetOf("workspace", "workspace_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "DeleteWorkspace": {Category: "workspace", Action: "workspace.deleted", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("workspace", "workspace_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	// No SuccessOnly: a refusal (not the owner) and a failure in the middle are recorded too; invalid and precondition errors are not.
	svc + "ResetWorkspace": {Category: "workspace", Action: "workspace.reset", Severity: critical, Visibility: vSelf,
		Target: auditclient.TargetOf("workspace", "workspace_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "UpdateMemberRole": {Category: "workspace", Action: "workspace.member_role_changed", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("user", "user_id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("role", "role")},
	svc + "TransferOwnership": {Category: "workspace", Action: "workspace.ownership_transferred", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("user", "user_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "RemoveMember": {Category: "workspace", Action: "workspace.member_removed", Severity: warn, Visibility: vWorkspace,
		Target: auditclient.TargetOf("user", "user_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "LeaveWorkspace": {Category: "workspace", Action: "workspace.member_left", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("workspace", "workspace_id"), Workspace: auditclient.WorkspaceOf("workspace_id"), SuccessOnly: true},
	svc + "CreateInvite": {Category: "workspace", Action: "workspace.invite_created", Severity: info, Visibility: vWorkspace,
		Target: auditclient.TargetOf("invite", "resp.invite.id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("role", "role"), SuccessOnly: true},
	svc + "RevokeInvite": {Category: "workspace", Action: "workspace.invite_revoked", Severity: info, Visibility: vWorkspace,
		Target: auditclient.TargetOf("invite", "invite_id"), Workspace: auditclient.WorkspaceOf("workspace_id"), SuccessOnly: true},
	svc + "ResendInvite": {Category: "workspace", Action: "workspace.invite_resent", Severity: info, Visibility: vWorkspace,
		Target: auditclient.TargetOf("invite", "invite_id"), Workspace: auditclient.WorkspaceOf("workspace_id"), SuccessOnly: true},
	svc + "AcceptInvite": {Category: "workspace", Action: "workspace.invite_accepted", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("workspace", "resp.workspace.id"), Workspace: auditclient.WorkspaceOf("resp.workspace.id"), SuccessOnly: true},
	svc + "SetWorkspaceLimits": {Category: "workspace", Action: "workspace.limits_changed", Severity: critical, Visibility: vInternal,
		Metadata: auditclient.MetaOf("max_families", "max_families")},
	svc + "SetUserLimit": {Category: "workspace", Action: "workspace.user_limit_changed", Severity: critical, Visibility: vInternal,
		Target: auditclient.TargetOf("user", "user_id"), Metadata: auditclient.MetaOf("max_families", "max_families")},
}
