package service

import (
	"context"
	"errors"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/limits"
	"github.com/huponx/gocommon/pagination"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
	"github.com/huponx/workspace/internal/store"
)

// checkFamilies accepts 0 (no limit) or a limit in the range the database allows.
func checkFamilies(n int32) error {
	if n == 0 {
		return nil
	}
	if err := limits.Check("max_families", int(n), store.MinFamilies, store.MaxFamiliesCeiling); err != nil {
		return apperror.InvalidArgument(err.Error()).WithReason("max_families_range")
	}
	return nil
}

func userLimitMsg(l store.UserLimit) *workspacev1.UserLimit {
	return &workspacev1.UserLimit{UserId: l.UserID, Email: l.Email, Name: l.Name, MaxFamilies: int32(l.MaxFamilies), Used: int32(l.Used)}
}

func (s *Service) GetWorkspaceLimits(ctx context.Context, _ *workspacev1.GetWorkspaceLimitsRequest) (*workspacev1.GetWorkspaceLimitsResponse, error) {
	g, err := s.st.GlobalFamilies(ctx)
	if err != nil {
		return nil, internal(err)
	}
	return &workspacev1.GetWorkspaceLimitsResponse{MaxFamilies: int32(g), DefaultMaxFamilies: int32(s.cfg.MaxFamilies), EffectiveMaxFamilies: int32(globalOr(g, s.cfg.MaxFamilies))}, nil
}

func (s *Service) SetWorkspaceLimits(ctx context.Context, req *workspacev1.SetWorkspaceLimitsRequest) (*workspacev1.SetWorkspaceLimitsResponse, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkFamilies(req.GetMaxFamilies()); err != nil {
		return nil, err
	}
	if err := s.st.SetGlobalFamilies(ctx, int(req.GetMaxFamilies()), user); err != nil {
		return nil, internal(err)
	}
	g := int(req.GetMaxFamilies())
	return &workspacev1.SetWorkspaceLimitsResponse{MaxFamilies: int32(g), DefaultMaxFamilies: int32(s.cfg.MaxFamilies), EffectiveMaxFamilies: int32(globalOr(g, s.cfg.MaxFamilies))}, nil
}

func globalOr(global, def int) int {
	if global > 0 {
		return global
	}
	return def
}

func (s *Service) ListUserLimits(ctx context.Context, req *workspacev1.ListUserLimitsRequest) (*workspacev1.ListUserLimitsResponse, error) {
	size, err := pagination.Size(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	parts, err := pagination.Decode(req.GetPageToken(), 1)
	if err != nil {
		return nil, err
	}
	list, err := s.st.ListUserLimits(ctx, parts[0], size+1)
	if err != nil {
		return nil, internal(err)
	}
	out := &workspacev1.ListUserLimitsResponse{}
	if len(list) > size {
		list = list[:size]
		out.NextPageToken = pagination.Encode(list[len(list)-1].UserID)
	}
	for _, l := range list {
		out.Limits = append(out.Limits, userLimitMsg(l))
	}
	return out, nil
}

func (s *Service) userLimit(ctx context.Context, userID string) (*workspacev1.UserLimit, int, error) {
	l, err := s.st.GetUserLimit(ctx, userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, 0, apperror.NotFound("user not found")
		}
		return nil, 0, internal(err)
	}
	eff, err := s.st.EffectiveFamilies(ctx, userID, s.cfg.MaxFamilies)
	if err != nil {
		return nil, 0, internal(err)
	}
	return userLimitMsg(l), eff, nil
}

func (s *Service) GetUserLimit(ctx context.Context, req *workspacev1.GetUserLimitRequest) (*workspacev1.GetUserLimitResponse, error) {
	l, eff, err := s.userLimit(ctx, req.GetUserId())
	if err != nil {
		return nil, err
	}
	return &workspacev1.GetUserLimitResponse{Limit: l, EffectiveMaxFamilies: int32(eff)}, nil
}

func (s *Service) SetUserLimit(ctx context.Context, req *workspacev1.SetUserLimitRequest) (*workspacev1.SetUserLimitResponse, error) {
	by, err := authn.RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkFamilies(req.GetMaxFamilies()); err != nil {
		return nil, err
	}
	if err := s.st.SetUserLimit(ctx, req.GetUserId(), int(req.GetMaxFamilies()), by); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, apperror.NotFound("user not found")
		}
		return nil, internal(err)
	}
	l, eff, err := s.userLimit(ctx, req.GetUserId())
	if err != nil {
		return nil, err
	}
	return &workspacev1.SetUserLimitResponse{Limit: l, EffectiveMaxFamilies: int32(eff)}, nil
}
