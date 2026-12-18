package content

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/piperhex/remoteai-admin/internal/telemetryguard"
	"gorm.io/gorm"
)

const discoveryDashboardPath = "/api/v1/admin/dashboard/discovery-clicks"

var discoveryCards = []string{
	"remote-desktop", "port-mappings", "ports", "ssh", "log-diagnostics", "coze", "sessions", "token-summary",
	"totp", "mailbox", "notes", "workbooks", "mind-map", "boards", "lounge", "files", "devices", "downloads", "browser",
}

func (s *service) discoveryRoutes(r *gin.Engine) {
	r.POST(telemetryguard.DiscoveryClicks, s.deps.RequireAuth(), s.recordDiscoveryClick)
	r.POST(telemetryguard.GuestDiscoveryClicks, s.recordDiscoveryClick)
	r.GET(discoveryDashboardPath, s.deps.RequirePermissions("admin.dashboard.read"), noStore, s.discoveryDashboard)
}

type discoveryClick struct {
	Card     string `json:"card"`
	Platform string `json:"platform"`
	DeviceID string `json:"deviceId,omitempty"`
}

func (click discoveryClick) valid() bool {
	return slices.Contains(discoveryCards, click.Card) &&
		(slices.Contains(platformNames, click.Platform) || click.Platform == "web-desktop" || click.Platform == "web-mobile")
}

func (s *service) recordDiscoveryClick(c *gin.Context) {
	var click discoveryClick
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if c.ContentType() != "application/json" || decoder.Decode(&click) != nil ||
		decoder.Decode(new(json.RawMessage)) != io.EOF || !click.valid() {
		platform.Fail(c, http.StatusBadRequest, "Bad Request")
		return
	}

	visitor, ok := discoveryVisitor(c, &click)
	if !ok {
		platform.Fail(c, http.StatusBadRequest, "Bad Request")
		return
	}
	ctx := c.Request.Context()
	if err := s.telemetry.CheckDiscoveryClick(ctx, visitor); err != nil {
		telemetryguard.Respond(c, err)
		return
	}
	hash := sha256.Sum256([]byte(visitor))
	if err := saveDiscoveryClick(s.deps.DB.WithContext(ctx), click, hash, time.Now()); err != nil {
		platform.Respond(c, nil, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func discoveryVisitor(c *gin.Context, click *discoveryClick) (string, bool) {
	if c.FullPath() == telemetryguard.DiscoveryClicks {
		user := platform.User(c)
		if user == nil || user.ID == "" || click.DeviceID != "" {
			return "", false
		}
		return "account:" + user.ID, true
	}
	device, err := uuid.Parse(click.DeviceID)
	if err != nil || device == uuid.Nil || len(click.DeviceID) != 36 {
		return "", false
	}
	click.DeviceID = device.String()
	return "installation:" + click.DeviceID, true
}

// Increment atomically, retaining only a day bucket and a pseudonymous visitor key.
// Guests cannot invent visitors. Unregistered installations get the same response to avoid disclosing registration.
func saveDiscoveryClick(db *gorm.DB, click discoveryClick, visitor [32]byte, now time.Time) error {
	const insert = `INSERT INTO discovery_card_clicks (day, card, platform, visitor, clicks)
		SELECT ?::date, ?, ?, ?, 1`
	const update = ` ON CONFLICT (day, card, platform, visitor)
		DO UPDATE SET clicks = discovery_card_clicks.clicks + 1`
	day := now.In(statisticsLocation).Format(time.DateOnly)
	if click.DeviceID == "" {
		return db.Exec(insert+update, day, click.Card, click.Platform, visitor[:]).Error
	}
	const registered = ` FROM device_installations WHERE "deviceId" = ?
		AND (platform = ? OR ? IN ('web-desktop','web-mobile'))`
	return db.Exec(insert+registered+update, day, click.Card, click.Platform, visitor[:],
		click.DeviceID, click.Platform, click.Platform).Error
}
