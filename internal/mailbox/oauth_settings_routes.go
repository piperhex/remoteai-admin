package mailbox

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func (s *service) registerAdminSettings(router *gin.Engine) {
	admin := router.Group("/admin/api/mailbox", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Set("skipETag", true)
	}, s.deps.RequireAuth(), s.deps.RequirePermissions("admin.mail-services.manage"))
	admin.PUT("/push-settings", s.updateWebPushSettings)
	admin.GET("/oauth-settings", func(c *gin.Context) {
		settings, err := s.readClients(c.Request.Context(), s.deps.DB)
		platform.Respond(c, settings.status(), err)
	})
	admin.PUT("/oauth-settings", func(c *gin.Context) {
		var input settingsUpdate
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 8*maxOAuthField))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(interface{})) != io.EOF {
			platform.Respond(c, nil, inputError())
			return
		}
		settings, err := s.updateClients(c.Request.Context(), input, platform.User(c))
		platform.Respond(c, settings, err)
	})
}
