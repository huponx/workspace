// Package mailer sends the e-mail of an invitation through courier (event workspace.invite).
package mailer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/huponx/gocommon/notifyclient"
	courierv1 "github.com/huponx/protogen/go/courier/v1"
	"github.com/huponx/workspace/internal/service"
	"go.uber.org/zap"
)

// Notifier is what the mailer needs from gocommon/notifyclient.
type Notifier interface {
	Notify(ctx context.Context, r notifyclient.Request) (notifyclient.Result, error)
}

// Courier implements service.Mailer.
type Courier struct {
	Client Notifier
	Log    *zap.Logger
}

// SendInvite sends the link to the address of the invitation. The idempotency key holds the link, so a retry of the
// same link sends nothing twice and a resend (a new link) sends again. A failure is logged and returned; the service
// does not fail the invitation for it.
func (c *Courier) SendInvite(ctx context.Context, m service.InviteMail) error {
	sum := sha256.Sum256([]byte(m.Link))
	_, err := c.Client.Notify(ctx, notifyclient.Request{
		EventType:      "workspace.invite",
		IdempotencyKey: "workspace-invite-" + m.InviteID + "-" + hex.EncodeToString(sum[:6]),
		Recipients:     []notifyclient.Recipient{{Channel: courierv1.Channel_CHANNEL_EMAIL, Address: m.To}},
		Data: map[string]string{
			"link": m.Link, "workspace": m.Workspace, "inviter": m.Inviter,
			"expires_in": fmt.Sprintf("%d", int(m.ExpiresIn.Hours()/24)),
		},
	})
	if err != nil && c.Log != nil {
		c.Log.Warn("invitation e-mail not sent", zap.String("invite", m.InviteID), zap.Error(err))
	}
	return err
}
