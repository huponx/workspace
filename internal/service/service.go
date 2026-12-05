// Package service is the gRPC implementation of WorkspaceService: workspaces (personal and family), members and
// invitations. It knows nothing about the apps that use a workspace.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/billingclient"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/grpcserver"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/integrationclient"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"github.com/huponx/workspace/internal/store"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Permissions is the rule of every method, read from the authz.v1.rule options of workspace.proto. It is deny by
// default: an RPC without a rule is closed, and TestCoverage fails the build for it.
var Permissions = grpcserver.PermissionsFromProto(workspacev1.File_workspace_v1_workspace_proto, workspacev1.File_workspace_v1_permissions_proto)

// Reasons a client may want to recognize.
const (
	ReasonMaxWorkspaces     = "max_workspaces_reached"
	ReasonMaxMembers        = "max_members_reached"
	ReasonOwnerMustTransfer = "owner_must_transfer"
	// ReasonBillsMustTransfer: the member still owns shared bills or shared recurring templates (params: count).
	ReasonBillsMustTransfer = "bills_must_transfer"
	ReasonAlreadyMember     = "already_member"
	ReasonAlreadyInvited    = "already_invited"
	ReasonInviteUnavailable = "invite_unavailable"
)

const maxNameLen = 100

// Store is what the service needs from the database; *store.Store implements it.
type Store interface {
	EnsurePersonal(ctx context.Context, userID string) (store.Workspace, error)
	ListWorkspaces(ctx context.Context, userID string) ([]store.Workspace, error)
	GetWorkspace(ctx context.Context, workspaceID, userID string) (store.Workspace, error)
	CreateFamily(ctx context.Context, userID, name string, maxFamilies int) (store.Workspace, error)
	Rename(ctx context.Context, workspaceID, name string) error
	Role(ctx context.Context, workspaceID, userID string) (role, kind string, err error)
	ListMembers(ctx context.Context, workspaceID string) ([]store.Member, error)
	SetRole(ctx context.Context, workspaceID, userID, role string) error
	TransferOwnership(ctx context.Context, workspaceID, from, to string) error
	RemoveMember(ctx context.Context, workspaceID, userID string) (bool, error)
	CreateInvite(ctx context.Context, n store.NewInvite) (store.Invite, error)
	ListInvites(ctx context.Context, workspaceID string) ([]store.Invite, error)
	GetInvite(ctx context.Context, workspaceID, inviteID string) (store.Invite, error)
	RevokeInvite(ctx context.Context, workspaceID, inviteID string) error
	ReplaceToken(ctx context.Context, workspaceID, inviteID string, tokenHash []byte, expiresAt time.Time) (store.Invite, error)
	AcceptInvite(ctx context.Context, tokenHash []byte, userID string, acct store.Account, maxFamilies, maxMembers int) (store.Workspace, error)
	DeleteWorkspace(ctx context.Context, workspaceID string) error
	Memberships(ctx context.Context, userID string) ([]store.Membership, error)
	ForgetUser(ctx context.Context, userID string) error
	EffectiveFamilies(ctx context.Context, userID string, def int) (int, error)
	GlobalFamilies(ctx context.Context) (int, error)
	SetGlobalFamilies(ctx context.Context, n int, by string) error
	GetUserLimit(ctx context.Context, userID string) (store.UserLimit, error)
	SetUserLimit(ctx context.Context, userID string, n int, by string) error
	ListUserLimits(ctx context.Context, after string, size int) ([]store.UserLimit, error)
	Info(ctx context.Context, workspaceID string) (store.Info, error)
	MemberRoles(ctx context.Context, workspaceID string) ([]store.DirectoryMember, error)
	Directory(ctx context.Context, ids []string) ([]store.DirectoryEntry, error)
}

// InviteMail is what an invitation e-mail needs.
type InviteMail struct {
	InviteID  string
	To        string
	Link      string
	Workspace string
	Inviter   string
	ExpiresIn time.Duration
	Resend    bool
}

// Mailer sends the e-mail of an invitation (courier). Nil: nothing is sent.
type Mailer interface {
	SendInvite(ctx context.Context, m InviteMail) error
}

// Config is the part of the configuration the service uses.
type Config struct {
	// Link builds the URL of an invitation from its token.
	Link          func(token string) string
	InviteTTL     time.Duration
	MaxFamilies   int
	MaxMembers    int
	InvitesPerDay int
}

// Service implements workspacev1.WorkspaceServiceServer.
type Service struct {
	workspacev1.UnimplementedWorkspaceServiceServer
	st     Store
	cfg    Config
	mailer Mailer
	now    func() time.Time
	// billing is optional: the guard that keeps a member who still owns shared bills from leaving (nil: no guard).
	billing billingclient.Counter
	// the services that clear their data in ResetWorkspace (nil: the reset is refused)
	finance     financeclient.Resetter
	billingData billingclient.Resetter
	integration integrationclient.Resetter
	log         *zap.Logger
	// identity gives the e-mail and the name of the users (members, limits) and tells whether an account is live.
	identity identityclient.Directory
}

// WithIdentity gives the service the identity directory: without it members are listed without e-mail and name, a
// limit cannot be set and invitations cannot be accepted.
func (s *Service) WithIdentity(d identityclient.Directory) *Service { s.identity = d; return s }

// ResetConfirmation is what the caller of ResetWorkspace must type.
const ResetConfirmation = "RESET"

// WithFinance, WithBillingReset and WithIntegration give ResetWorkspace the services whose data it clears. The reset is
// refused (failed precondition) until all three are set, so that it never clears only a part of the data.
func (s *Service) WithFinance(r financeclient.Resetter) *Service { s.finance = r; return s }

// WithBillingReset sets the billing service of ResetWorkspace (see WithFinance).
func (s *Service) WithBillingReset(r billingclient.Resetter) *Service { s.billingData = r; return s }

// WithIntegration sets the integration service of ResetWorkspace (see WithFinance).
func (s *Service) WithIntegration(r integrationclient.Resetter) *Service { s.integration = r; return s }

// WithBilling turns on the guard of RemoveMember and LeaveWorkspace: a member who still owns shared bills or shared
// templates must hand them over first (reason bills_must_transfer). The guard fails open: when billing cannot be
// asked, the member leaves (billing hands the bills to the workspace owner afterwards) and a warning is logged.
// counter nil switches the guard off; log may be nil.
func (s *Service) WithBilling(counter billingclient.Counter, log *zap.Logger) *Service {
	s.billing = counter
	if log == nil {
		log = zap.NewNop()
	}
	s.log = log
	return s
}

// guardBills refuses with bills_must_transfer while the member owns shared bills or templates in the workspace.
// Personal bills never block. Not configured or failing billing lets the member go.
func (s *Service) guardBills(ctx context.Context, workspaceID, userID string) error {
	if s.billing == nil {
		return nil
	}
	owned, err := s.billing.CountOwnedBills(ctx, workspaceID, userID)
	if err != nil {
		s.log.Warn("billing guard skipped: CountOwnedBills failed", zap.String("workspace_id", workspaceID), zap.String("user_id", userID), zap.Error(err))
		return nil
	}
	if n := owned.Total(); n > 0 {
		return apperror.FailedPrecondition("hand over the shared bills and templates of this member first").
			WithReason(ReasonBillsMustTransfer, "count", strconv.FormatInt(n, 10))
	}
	return nil
}

// New builds the service. mailer may be nil.
func New(st Store, cfg Config, mailer Mailer) *Service {
	return &Service{st: st, cfg: cfg, mailer: mailer, now: time.Now}
}

// ---- workspaces ----

func (s *Service) ListWorkspaces(ctx context.Context, _ *workspacev1.ListWorkspacesRequest) (*workspacev1.ListWorkspacesResponse, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.st.EnsurePersonal(ctx, user); err != nil {
		return nil, internal(err)
	}
	list, err := s.st.ListWorkspaces(ctx, user)
	if err != nil {
		return nil, internal(err)
	}
	out := &workspacev1.ListWorkspacesResponse{}
	for _, w := range list {
		out.Workspaces = append(out.Workspaces, workspaceMsg(w))
	}
	return out, nil
}

func (s *Service) GetMembership(ctx context.Context, req *workspacev1.GetMembershipRequest) (*workspacev1.GetMembershipResponse, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	role, kind, err := s.st.Role(ctx, req.GetWorkspaceId(), user)
	if err != nil {
		return nil, mapNotFound(err)
	}
	return &workspacev1.GetMembershipResponse{Role: roleEnum(role), Kind: kindEnum(kind)}, nil
}

func (s *Service) CreateWorkspace(ctx context.Context, req *workspacev1.CreateWorkspaceRequest) (*workspacev1.CreateWorkspaceResponse, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	name, err := cleanName(req.GetName())
	if err != nil {
		return nil, err
	}
	w, err := s.st.CreateFamily(ctx, user, name, s.cfg.MaxFamilies)
	if err != nil {
		if errors.Is(err, store.ErrLimit) {
			return nil, apperror.FailedPrecondition("you are in too many family workspaces").WithReason(ReasonMaxWorkspaces)
		}
		return nil, internal(err)
	}
	return &workspacev1.CreateWorkspaceResponse{Workspace: workspaceMsg(w)}, nil
}

func (s *Service) UpdateWorkspace(ctx context.Context, req *workspacev1.UpdateWorkspaceRequest) (*workspacev1.UpdateWorkspaceResponse, error) {
	user, role, kind, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if kind != store.KindFamily {
		return nil, apperror.FailedPrecondition("the personal workspace cannot be renamed")
	}
	if role != store.RoleOwner && role != store.RoleAdmin {
		return nil, apperror.PermissionDenied("only an owner or an admin renames the workspace")
	}
	name, err := cleanName(req.GetName())
	if err != nil {
		return nil, err
	}
	if err := s.st.Rename(ctx, req.GetWorkspaceId(), name); err != nil {
		return nil, mapNotFound(err)
	}
	w, err := s.st.GetWorkspace(ctx, req.GetWorkspaceId(), user)
	if err != nil {
		return nil, mapNotFound(err)
	}
	return &workspacev1.UpdateWorkspaceResponse{Workspace: workspaceMsg(w)}, nil
}

func (s *Service) DeleteWorkspace(ctx context.Context, req *workspacev1.DeleteWorkspaceRequest) (*workspacev1.DeleteWorkspaceResponse, error) {
	_, role, kind, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if kind != store.KindFamily {
		return nil, apperror.FailedPrecondition("the personal workspace cannot be deleted")
	}
	if role != store.RoleOwner {
		return nil, apperror.PermissionDenied("only the owner deletes the workspace")
	}
	if err := s.deleteWorkspace(ctx, req.GetWorkspaceId()); err != nil {
		return nil, err
	}
	return &workspacev1.DeleteWorkspaceResponse{}, nil
}

// deleteWorkspace deletes a workspace of any kind. There is no cascade across services any more: the data the other
// services keep for it is deleted first (integration, billing, finance: the order of ResetWorkspace), then the row of
// the workspace. A step that fails ends the call with its error and leaves the workspace in place; every step is
// idempotent, so the caller repeats the call. Refused when one of the services is not configured, so that it never
// deletes only a part.
func (s *Service) deleteWorkspace(ctx context.Context, id string) error {
	if s.integration == nil || s.billingData == nil || s.finance == nil {
		return apperror.FailedPrecondition("deleting a workspace is not available: finance, billing and integration are not all configured")
	}
	steps := []struct {
		name string
		do   func(context.Context, string) error
	}{
		{"integration", s.integration.DeleteWorkspaceData},
		{"billing", s.billingData.DeleteWorkspaceData},
		{"finance", s.finance.DeleteWorkspaceData},
	}
	for _, st := range steps {
		if err := st.do(ctx, id); err != nil {
			if s.log != nil {
				s.log.Error("delete workspace: step failed", zap.String("workspace_id", id), zap.String("step", st.name), zap.Error(err))
			}
			return err
		}
	}
	if err := s.st.DeleteWorkspace(ctx, id); err != nil {
		return mapNotFound(err)
	}
	return nil
}

// ResetWorkspace clears the data of the personal workspace of the caller and keeps the workspace and its membership.
// The order follows the dependencies: integration first (no new invoices come in), then billing (its reconciliation
// does not meet the transactions of finance that are gone), finance last. The services do not share a transaction, so a
// step that fails ends the call with its error; every step is idempotent, so the caller runs the reset again.
func (s *Service) ResetWorkspace(ctx context.Context, req *workspacev1.ResetWorkspaceRequest) (*workspacev1.ResetWorkspaceResponse, error) {
	_, role, kind, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if kind != store.KindPersonal {
		return nil, apperror.FailedPrecondition("only a personal workspace can be reset")
	}
	if role != store.RoleOwner {
		return nil, apperror.PermissionDenied("only the owner resets the workspace")
	}
	if req.GetConfirm() != ResetConfirmation {
		return nil, apperror.InvalidArgument("confirm must be " + ResetConfirmation)
	}
	if s.integration == nil || s.billingData == nil || s.finance == nil {
		return nil, apperror.FailedPrecondition("the reset is not available: finance, billing and integration are not all configured")
	}
	id := req.GetWorkspaceId()
	steps := []struct {
		name string
		do   func(context.Context, string) error
	}{
		{"integration", s.integration.ResetWorkspaceData},
		{"billing", s.billingData.ResetWorkspaceData},
		{"finance", s.finance.ResetWorkspaceData},
	}
	for _, st := range steps {
		if err := st.do(ctx, id); err != nil {
			if s.log != nil {
				s.log.Error("reset workspace: step failed", zap.String("workspace_id", id), zap.String("step", st.name), zap.Error(err))
			}
			return nil, err
		}
	}
	return &workspacev1.ResetWorkspaceResponse{}, nil
}

// ---- members ----

func (s *Service) ListMembers(ctx context.Context, req *workspacev1.ListMembersRequest) (*workspacev1.ListMembersResponse, error) {
	if _, _, _, err := s.caller(ctx, req.GetWorkspaceId()); err != nil {
		return nil, err
	}
	list, err := s.members(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	out := &workspacev1.ListMembersResponse{}
	for _, m := range list {
		out.Members = append(out.Members, memberMsg(m))
	}
	return out, nil
}

func (s *Service) UpdateMemberRole(ctx context.Context, req *workspacev1.UpdateMemberRoleRequest) (*workspacev1.UpdateMemberRoleResponse, error) {
	_, role, kind, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if kind != store.KindFamily || role != store.RoleOwner {
		return nil, apperror.PermissionDenied("only the owner of a family changes roles")
	}
	target := roleName(req.GetRole())
	if target != store.RoleAdmin && target != store.RoleMember {
		return nil, apperror.InvalidArgument("the role must be admin or member")
	}
	if err := s.st.SetRole(ctx, req.GetWorkspaceId(), req.GetUserId(), target); err != nil {
		return nil, mapNotFound(err)
	}
	members, err := s.st.ListMembers(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, internal(err)
	}
	for _, m := range members {
		if m.UserID == req.GetUserId() {
			return &workspacev1.UpdateMemberRoleResponse{Member: memberMsg(m)}, nil
		}
	}
	return nil, apperror.NotFound("member not found")
}

func (s *Service) TransferOwnership(ctx context.Context, req *workspacev1.TransferOwnershipRequest) (*workspacev1.TransferOwnershipResponse, error) {
	user, role, kind, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if kind != store.KindFamily || role != store.RoleOwner {
		return nil, apperror.PermissionDenied("only the owner of a family transfers it")
	}
	if req.GetUserId() == user {
		return nil, apperror.InvalidArgument("choose another member")
	}
	if err := s.st.TransferOwnership(ctx, req.GetWorkspaceId(), user, req.GetUserId()); err != nil {
		return nil, mapNotFound(err)
	}
	return &workspacev1.TransferOwnershipResponse{}, nil
}

func (s *Service) RemoveMember(ctx context.Context, req *workspacev1.RemoveMemberRequest) (*workspacev1.RemoveMemberResponse, error) {
	user, role, kind, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if kind != store.KindFamily {
		return nil, apperror.FailedPrecondition("the personal workspace has no other members")
	}
	if req.GetUserId() == user {
		return nil, apperror.InvalidArgument("use LeaveWorkspace to leave")
	}
	if role != store.RoleOwner && role != store.RoleAdmin {
		return nil, apperror.PermissionDenied("only an owner or an admin removes members")
	}
	targetRole, _, err := s.st.Role(ctx, req.GetWorkspaceId(), req.GetUserId())
	if err != nil {
		return nil, mapNotFound(err)
	}
	// The owner removes anyone else; an admin removes plain members only.
	if role == store.RoleAdmin && targetRole != store.RoleMember {
		return nil, apperror.PermissionDenied("an admin removes members only")
	}
	if err := s.guardBills(ctx, req.GetWorkspaceId(), req.GetUserId()); err != nil {
		return nil, err
	}
	if _, err := s.st.RemoveMember(ctx, req.GetWorkspaceId(), req.GetUserId()); err != nil {
		return nil, mapNotFound(err)
	}
	return &workspacev1.RemoveMemberResponse{}, nil
}

func (s *Service) LeaveWorkspace(ctx context.Context, req *workspacev1.LeaveWorkspaceRequest) (*workspacev1.LeaveWorkspaceResponse, error) {
	user, role, kind, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if kind != store.KindFamily {
		return nil, apperror.FailedPrecondition("the personal workspace cannot be left")
	}
	if role == store.RoleOwner {
		members, err := s.st.ListMembers(ctx, req.GetWorkspaceId())
		if err != nil {
			return nil, internal(err)
		}
		if len(members) > 1 {
			return nil, apperror.FailedPrecondition("transfer the ownership before leaving").WithReason(ReasonOwnerMustTransfer)
		}
		// the last member leaves: the workspace goes, with the data the other services keep in it
		if err := s.guardBills(ctx, req.GetWorkspaceId(), user); err != nil {
			return nil, err
		}
		if err := s.deleteWorkspace(ctx, req.GetWorkspaceId()); err != nil {
			return nil, err
		}
		return &workspacev1.LeaveWorkspaceResponse{}, nil
	}
	if err := s.guardBills(ctx, req.GetWorkspaceId(), user); err != nil {
		return nil, err
	}
	if _, err := s.st.RemoveMember(ctx, req.GetWorkspaceId(), user); err != nil {
		return nil, mapNotFound(err)
	}
	return &workspacev1.LeaveWorkspaceResponse{}, nil
}

// ---- invitations ----

func (s *Service) CreateInvite(ctx context.Context, req *workspacev1.CreateInviteRequest) (*workspacev1.CreateInviteResponse, error) {
	user, role, kind, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if kind != store.KindFamily {
		return nil, apperror.FailedPrecondition("the personal workspace cannot be shared")
	}
	if role != store.RoleOwner && role != store.RoleAdmin {
		return nil, apperror.PermissionDenied("only an owner or an admin invites")
	}
	target := roleName(req.GetRole())
	if target != store.RoleAdmin && target != store.RoleMember {
		return nil, apperror.InvalidArgument("the role must be admin or member")
	}
	if target == store.RoleAdmin && role != store.RoleOwner {
		return nil, apperror.PermissionDenied("only the owner invites an admin")
	}
	email, err := cleanEmail(req.GetEmail())
	if err != nil {
		return nil, err
	}
	if email != "" {
		list, err := s.members(ctx, req.GetWorkspaceId())
		if err != nil {
			return nil, err
		}
		for _, m := range list {
			if strings.EqualFold(m.Email, email) {
				return nil, mapInviteErr(store.ErrAlreadyMember)
			}
		}
	}
	token, hash, err := newToken()
	if err != nil {
		return nil, internal(err)
	}
	inv, err := s.st.CreateInvite(ctx, store.NewInvite{
		WorkspaceID: req.GetWorkspaceId(), Role: target, Email: email, CreatedBy: user, TokenHash: hash,
		ExpiresAt: s.now().Add(s.cfg.InviteTTL), MaxMembers: s.cfg.MaxMembers, PerDay: s.cfg.InvitesPerDay,
	})
	if err != nil {
		return nil, mapInviteErr(err)
	}
	link := s.cfg.Link(token)
	s.sendMail(ctx, inv, req.GetWorkspaceId(), user, link, false)
	return &workspacev1.CreateInviteResponse{Invite: inviteMsg(inv, s.now()), Link: link}, nil
}

func (s *Service) ListInvites(ctx context.Context, req *workspacev1.ListInvitesRequest) (*workspacev1.ListInvitesResponse, error) {
	_, role, _, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if role != store.RoleOwner && role != store.RoleAdmin {
		return nil, apperror.PermissionDenied("only an owner or an admin sees the invitations")
	}
	list, err := s.st.ListInvites(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, internal(err)
	}
	out := &workspacev1.ListInvitesResponse{}
	for _, i := range list {
		out.Invites = append(out.Invites, inviteMsg(i, s.now()))
	}
	return out, nil
}

func (s *Service) RevokeInvite(ctx context.Context, req *workspacev1.RevokeInviteRequest) (*workspacev1.RevokeInviteResponse, error) {
	_, role, _, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if role != store.RoleOwner && role != store.RoleAdmin {
		return nil, apperror.PermissionDenied("only an owner or an admin revokes invitations")
	}
	if err := s.st.RevokeInvite(ctx, req.GetWorkspaceId(), req.GetInviteId()); err != nil {
		return nil, mapNotFound(err)
	}
	return &workspacev1.RevokeInviteResponse{}, nil
}

func (s *Service) ResendInvite(ctx context.Context, req *workspacev1.ResendInviteRequest) (*workspacev1.ResendInviteResponse, error) {
	user, role, _, err := s.caller(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if role != store.RoleOwner && role != store.RoleAdmin {
		return nil, apperror.PermissionDenied("only an owner or an admin resends invitations")
	}
	old, err := s.st.GetInvite(ctx, req.GetWorkspaceId(), req.GetInviteId())
	if err != nil {
		return nil, mapNotFound(err)
	}
	if old.Role == store.RoleAdmin && role != store.RoleOwner {
		return nil, apperror.PermissionDenied("only the owner handles an admin invitation")
	}
	token, hash, err := newToken()
	if err != nil {
		return nil, internal(err)
	}
	inv, err := s.st.ReplaceToken(ctx, req.GetWorkspaceId(), req.GetInviteId(), hash, s.now().Add(s.cfg.InviteTTL))
	if err != nil {
		return nil, mapNotFound(err)
	}
	link := s.cfg.Link(token)
	s.sendMail(ctx, inv, req.GetWorkspaceId(), user, link, true)
	return &workspacev1.ResendInviteResponse{Invite: inviteMsg(inv, s.now()), Link: link}, nil
}

func (s *Service) AcceptInvite(ctx context.Context, req *workspacev1.AcceptInviteRequest) (*workspacev1.AcceptInviteResponse, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(req.GetToken())
	if token == "" || len(token) > 200 {
		return nil, errInviteUnavailable()
	}
	if s.identity == nil {
		return nil, apperror.FailedPrecondition("invitations cannot be accepted: the identity service is not configured")
	}
	u, found, err := identityclient.One(ctx, s.identity, user)
	if err != nil {
		return nil, err
	}
	if !found || !u.Live() {
		return nil, errInviteUnavailable()
	}
	sum := sha256.Sum256([]byte(token))
	w, err := s.st.AcceptInvite(ctx, sum[:], user, store.Account{Email: strings.ToLower(u.Email), Verified: u.EmailVerified}, s.cfg.MaxFamilies, s.cfg.MaxMembers)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInviteUnavailable):
			return nil, errInviteUnavailable()
		case errors.Is(err, store.ErrLimit):
			return nil, apperror.FailedPrecondition("the family or your account has reached its limit").WithReason(ReasonMaxMembers)
		}
		return nil, internal(err)
	}
	return &workspacev1.AcceptInviteResponse{Workspace: workspaceMsg(w)}, nil
}

// ---- helpers ----

// caller returns the user and the membership of the caller; a non-member gets NotFound, like an unknown id.
func (s *Service) caller(ctx context.Context, workspaceID string) (user, role, kind string, err error) {
	user, err = authn.RequireUser(ctx)
	if err != nil {
		return "", "", "", err
	}
	role, kind, err = s.st.Role(ctx, workspaceID, user)
	if err != nil {
		return "", "", "", mapNotFound(err)
	}
	return user, role, kind, nil
}

// sendMail sends the e-mail of an invitation that has an address. A failure is logged by the mailer and never fails
// the call: the invitation exists, its link is returned to the inviter and Resend tries again.
func (s *Service) sendMail(ctx context.Context, inv store.Invite, workspaceID, inviterID, link string, resend bool) {
	if s.mailer == nil || inv.Email == "" {
		return
	}
	var wsName, inviter string
	if w, err := s.st.GetWorkspace(ctx, workspaceID, inviterID); err == nil {
		wsName = w.Name
	}
	if members, err := s.members(ctx, workspaceID); err == nil {
		for _, m := range members {
			if m.UserID == inviterID {
				inviter = m.Name
				if inviter == "" {
					inviter = m.Email
				}
			}
		}
	}
	_ = s.mailer.SendInvite(ctx, InviteMail{
		InviteID: inv.ID, To: inv.Email, Link: link, Workspace: wsName, Inviter: inviter, ExpiresIn: s.cfg.InviteTTL, Resend: resend,
	})
}

func newToken() (token string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return "", nil, err
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(token))
	return token, sum[:], nil
}

func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxNameLen {
		return "", apperror.InvalidArgument("the name must have 1 to 100 characters")
	}
	return name, nil
}

// cleanEmail validates and lower-cases an optional e-mail.
func cleanEmail(email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return "", nil
	}
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || !strings.Contains(email, "@") || len(email) > 254 || strings.ContainsAny(email, " <>") {
		return "", apperror.InvalidArgument("the e-mail is not valid")
	}
	return email, nil
}

func errInviteUnavailable() error {
	return apperror.NotFound("this invitation is not available for your account").WithReason(ReasonInviteUnavailable)
}

func mapInviteErr(err error) error {
	switch {
	case errors.Is(err, store.ErrLimit):
		return apperror.FailedPrecondition("the family is full or made too many invitations today").WithReason(ReasonMaxMembers)
	case errors.Is(err, store.ErrAlreadyMember):
		return apperror.AlreadyExists("this e-mail is a member already").WithReason(ReasonAlreadyMember)
	case errors.Is(err, store.ErrAlreadyInvited):
		return apperror.AlreadyExists("this e-mail has a pending invitation").WithReason(ReasonAlreadyInvited)
	}
	return internal(err)
}

func mapNotFound(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return apperror.NotFound("not found")
	}
	return internal(err)
}

func internal(err error) error {
	var ae *apperror.Error
	if errors.As(err, &ae) {
		return err
	}
	return apperror.Wrap(codes.Internal, "internal error", err)
}

func kindEnum(k string) workspacev1.WorkspaceKind {
	switch k {
	case store.KindPersonal:
		return workspacev1.WorkspaceKind_WORKSPACE_KIND_PERSONAL
	case store.KindFamily:
		return workspacev1.WorkspaceKind_WORKSPACE_KIND_FAMILY
	}
	return workspacev1.WorkspaceKind_WORKSPACE_KIND_UNSPECIFIED
}

func roleEnum(r string) workspacev1.WorkspaceRole {
	switch r {
	case store.RoleOwner:
		return workspacev1.WorkspaceRole_WORKSPACE_ROLE_OWNER
	case store.RoleAdmin:
		return workspacev1.WorkspaceRole_WORKSPACE_ROLE_ADMIN
	case store.RoleMember:
		return workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER
	}
	return workspacev1.WorkspaceRole_WORKSPACE_ROLE_UNSPECIFIED
}

func roleName(r workspacev1.WorkspaceRole) string {
	switch r {
	case workspacev1.WorkspaceRole_WORKSPACE_ROLE_OWNER:
		return store.RoleOwner
	case workspacev1.WorkspaceRole_WORKSPACE_ROLE_ADMIN:
		return store.RoleAdmin
	case workspacev1.WorkspaceRole_WORKSPACE_ROLE_MEMBER:
		return store.RoleMember
	}
	return ""
}

func workspaceMsg(w store.Workspace) *workspacev1.Workspace {
	return &workspacev1.Workspace{
		Id: w.ID, Kind: kindEnum(w.Kind), Name: w.Name, Role: roleEnum(w.Role), MemberCount: int32(w.MemberCount),
		CreatedAt: timestamppb.New(w.CreatedAt),
	}
}

func memberMsg(m store.Member) *workspacev1.Member {
	return &workspacev1.Member{
		UserId: m.UserID, Email: m.Email, DisplayName: m.Name, Role: roleEnum(m.Role), JoinedAt: timestamppb.New(m.JoinedAt),
	}
}

func inviteStatus(i store.Invite, now time.Time) workspacev1.InviteStatus {
	switch {
	case i.UsedAt != nil:
		return workspacev1.InviteStatus_INVITE_STATUS_ACCEPTED
	case i.RevokedAt != nil:
		return workspacev1.InviteStatus_INVITE_STATUS_REVOKED
	case !i.ExpiresAt.After(now):
		return workspacev1.InviteStatus_INVITE_STATUS_EXPIRED
	}
	return workspacev1.InviteStatus_INVITE_STATUS_PENDING
}

func inviteMsg(i store.Invite, now time.Time) *workspacev1.Invite {
	return &workspacev1.Invite{
		Id: i.ID, Role: roleEnum(i.Role), Email: i.Email, Status: inviteStatus(i, now), CreatedBy: i.CreatedBy,
		CreatedAt: timestamppb.New(i.CreatedAt), ExpiresAt: timestamppb.New(i.ExpiresAt), AcceptedBy: i.UsedBy,
	}
}

// members lists the members of a workspace with the e-mail and the name from identity (one batch call). A user identity
// does not know, or that was deleted, is listed with an empty e-mail and name.
func (s *Service) members(ctx context.Context, workspaceID string) ([]store.Member, error) {
	list, err := s.st.ListMembers(ctx, workspaceID)
	if err != nil {
		return nil, internal(err)
	}
	if s.identity == nil || len(list) == 0 {
		return list, nil
	}
	ids := make([]string, len(list))
	for i, m := range list {
		ids[i] = m.UserID
	}
	users, err := s.identity.Users(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i, m := range list {
		if u, ok := users[m.UserID]; ok && !u.Deleted {
			list[i].Email, list[i].Name = u.Email, u.Name
		}
	}
	return list, nil
}
