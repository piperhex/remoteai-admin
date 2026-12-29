package content

import (
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func (s *service) bandwidth(c *gin.Context) {
	data, err := s.readBandwidth()
	platform.Respond(c, data, err)
}

func (s *service) readBandwidth() (any, error) {
	if s.deps.ReadBandwidth == nil {
		return nil, platform.NewError(503, "Bandwidth monitoring is unavailable")
	}
	return s.deps.ReadBandwidth(), nil
}
