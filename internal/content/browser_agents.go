package content

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

type browserAgent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Desktop string `json:"desktop"`
	Mobile  string `json:"mobile"`
}

type browserAgentSettings struct {
	ID       string         `json:"-" gorm:"primaryKey"`
	Revision int64          `json:"revision"`
	Profiles []browserAgent `json:"profiles" gorm:"serializer:json"`
}

func (browserAgentSettings) TableName() string { return "browser_agent_settings" }

func (s *service) browserAgentRoutes(r *gin.Engine) {
	r.GET("/browser-agents", noStore, s.browserAgents)
	r.GET("/admin/api/browser-agents", s.deps.RequirePermissions("admin.browser-agents.read"), noStore, s.browserAgents)
	r.PATCH("/admin/api/browser-agents", s.deps.RequirePermissions("admin.browser-agents.manage"), s.updateBrowserAgents)
}

func (s *service) browserAgents(c *gin.Context) {
	var settings browserAgentSettings
	err := s.deps.DB.WithContext(c.Request.Context()).First(&settings, "id = ?", "current").Error
	platform.Respond(c, settings, err)
}

func validAgentHeader(value string) bool {
	return len(value) > 0 && len(value) <= 1024 && value == strings.TrimSpace(value) &&
		strings.IndexFunc(value, func(r rune) bool { return r < 32 || r > 126 }) < 0
}

func validAgentProfiles(profiles []browserAgent) bool {
	if profiles == nil || len(profiles) > 50 {
		return false
	}
	seen := map[string]bool{}
	for _, p := range profiles {
		id, err := uuid.Parse(p.ID)
		if err != nil || id.String() != p.ID || seen[p.ID] || strings.TrimSpace(p.Name) == "" ||
			utf8.RuneCountInString(p.Name) > 80 || !validAgentHeader(p.Desktop) || !validAgentHeader(p.Mobile) {
			return false
		}
		seen[p.ID] = true
	}
	return true
}

func (s *service) updateBrowserAgents(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10)
	var input struct {
		Revision *int64
		Profiles []browserAgent
	}
	if !bind(c, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 || !validAgentProfiles(input.Profiles) {
		platform.Fail(c, 400, "Bad Request")
		return
	}
	next := browserAgentSettings{ID: "current", Revision: *input.Revision + 1, Profiles: input.Profiles}
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&next).Where("revision = ?", *input.Revision).Select("Profiles", "Revision").Updates(&next)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return platform.NewError(409, "Conflict")
		}
		return audit(tx, platform.User(c), auditOptions{Action: "browser-agents.update", TargetType: "browser-agents",
			TargetID: "current", Metadata: gin.H{"count": len(input.Profiles)}})
	})
	platform.Respond(c, next, err)
}
