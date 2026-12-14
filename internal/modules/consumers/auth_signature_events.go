package consumers

import (
	"context"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	sharedevents "github.com/Bengo-Hub/shared-events"
	"go.uber.org/zap"
)

// handleSignatureUpdated drops a user's cached signature lookup when auth-api reports that they
// saved, replaced or deleted their signature (auth.user.signature_updated). Approvals keep their
// own fixed copy, so this only matters for documents that fall back to the current signature.
//
// The subscription is a queue group like every auth subscription here, so with more than one pod
// only the pod that takes the message drops its cache; the others pick the change up when their
// lookup expires (5 minutes in auth-client).
func (c *AuthEventsConsumer) handleSignatureUpdated(_ context.Context, evt *sharedevents.Event) error {
	userID, _ := evt.Payload["user_id"].(string)
	if userID == "" {
		return nil // nothing to drop; acknowledge so it is not redelivered
	}
	authclient.InvalidateUserSignature(userID)
	c.log.Debug("dropped cached signature", zap.String("user_id", userID))
	return nil
}
