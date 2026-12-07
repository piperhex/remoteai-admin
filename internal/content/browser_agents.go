package content

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type browserAgent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Desktop string `json:"desktop"`
	Mobile  string `json:"mobile"`
}

type browserAgentSettings struct {
	ID           string                               `json:"-" gorm:"primaryKey"`
	Revision     int64                                `json:"revision"`
	Profiles     []browserAgent                       `json:"profiles" gorm:"serializer:json"`
	Environments map[string]browserProfileEnvironment `json:"-" gorm:"serializer:json"`
}

func (browserAgentSettings) TableName() string { return "browser_agent_settings" }

func (s *service) browserAgentRoutes(r *gin.Engine) {
	// Older clients add the two built-ins locally. Public readers never receive managed profiles.
	r.GET("/browser-agents", noStore, func(c *gin.Context) {
		c.JSON(http.StatusOK, browserProfileCatalog{Profiles: []browserProfile{}})
	})
	r.GET("/browser-profiles", noStore, s.deps.RequireAuth(), s.browserProfiles)
	r.GET("/admin/api/browser-agents", s.deps.RequirePermissions("admin.browser-agents.read"), noStore, s.browserProfiles)
	r.PATCH("/admin/api/browser-agents", s.deps.RequirePermissions("admin.browser-agents.manage"), s.updateBrowserAgents)
}

func (s *service) browserProfiles(c *gin.Context) {
	var settings browserAgentSettings
	err := s.deps.DB.WithContext(c.Request.Context()).First(&settings, "id = ?", "current").Error
	platform.Respond(c, settings.catalog(), err)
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
		Profiles []browserProfile
	}
	if !bind(c, &input) {
		return
	}
	if input.Revision == nil || *input.Revision < 0 || !validBrowserProfiles(input.Profiles) {
		platform.Fail(c, 400, "Bad Request")
		return
	}
	var next browserAgentSettings
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&next, "id = ?", "current").Error; err != nil {
			return err
		}
		if next.Revision != *input.Revision {
			return platform.NewError(409, "Conflict")
		}
		next.replaceProfiles(input.Profiles)
		if err := tx.Model(&next).Select("Profiles", "Environments", "Revision").Updates(&next).Error; err != nil {
			return err
		}
		return audit(tx, platform.User(c), auditOptions{Action: "browser-agents.update", TargetType: "browser-agents",
			TargetID: "current", Metadata: gin.H{"count": len(input.Profiles)}})
	})
	platform.Respond(c, next.catalog(), err)
}
