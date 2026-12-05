package service

import (
	"context"

	"github.com/huponx/gocommon/identityclient"
	"go.uber.org/zap"
)

// PurgeService is the name this service marks purged users with in identity (IDENTITY_PURGE_SERVICES).
const PurgeService = "workspace"

// purgeUser removes what the workspace service keeps of a deleted account. The workspaces the user owns (a family or
// their personal workspace) are deleted with the data the other services keep in them (deleteWorkspace): ownership
// cannot be transferred by a user who is gone, and a personal workspace belongs to nobody else. Memberships in other
// families only end. Then ForgetUser clears the rest (see there for the decision per column).
func (s *Service) purgeUser(ctx context.Context, userID string) error {
	ms, err := s.st.Memberships(ctx, userID)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if m.Role != "owner" {
			continue
		}
		if err := s.deleteWorkspace(ctx, m.WorkspaceID); err != nil {
			return err
		}
	}
	return s.st.ForgetUser(ctx, userID)
}

// PurgeDeletedUsers purges the data of the deleted accounts that this service has not marked yet, page pages of
// pageSize users at most (the list is ordered by id and read with a cursor, so users whose purge keeps failing do not
// hide the ones behind them), and marks them in identity; it returns how many it marked. A user whose purge fails is
// logged and retried on the next run. The jobs run on every replica: each step is idempotent.
func (s *Service) PurgeDeletedUsers(ctx context.Context, p identityclient.Purger, pageSize, pages int) (int64, error) {
	var n int64
	after := ""
	for range pages {
		list, err := p.ListDeleted(ctx, PurgeService, after, pageSize)
		if err != nil {
			return n, err
		}
		if len(list) == 0 {
			break
		}
		for _, u := range list {
			after = u.ID
			if err := s.purgeUser(ctx, u.ID); err != nil {
				if s.log != nil {
					s.log.Warn("purge deleted user failed", zap.String("user_id", u.ID), zap.Error(err))
				}
				continue
			}
			if err := p.MarkPurged(ctx, PurgeService, u.ID, true); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}
