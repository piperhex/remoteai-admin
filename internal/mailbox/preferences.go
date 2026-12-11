package mailbox

import (
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

const defaultRefreshSeconds = 10
const minRefreshSeconds = 5
const maxRefreshSeconds = 3600
const refreshSecondsSQL = `COALESCE((SELECT refresh_seconds FROM mailbox_preferences WHERE owner_id=?), ?)`

func (s *service) savePreferences(c *gin.Context) {
	var input struct {
		RefreshSeconds int `json:"refreshSeconds"`
	}
	if decodeSized(c, &input, 256) != nil || input.RefreshSeconds < minRefreshSeconds || input.RefreshSeconds > maxRefreshSeconds {
		platform.Respond(c, nil, invalid())
		return
	}
	owner := platform.User(c).ID
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO mailbox_preferences(owner_id, refresh_seconds) VALUES(?,?)
			ON CONFLICT(owner_id) DO UPDATE SET refresh_seconds=EXCLUDED.refresh_seconds`, owner, input.RefreshSeconds).Error; err != nil {
			return err
		}
		// Changing due also invalidates outstanding worker leases. Delivery checks ownership of the lease.
		return tx.Exec(`UPDATE mailbox_push_cursors w SET due=now()+make_interval(secs => ?)
			FROM mailbox_push_subscriptions s WHERE w.subscription_id=s.id AND s.owner_id=?`, input.RefreshSeconds, owner).Error
	})
	platform.Respond(c, input, err)
}
