package platform

import (
	"mime"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
)

// RequestBodyParser runs before CORS, matching the legacy Express middleware order.
func RequestBodyParser(directJSONPosts ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// New endpoints with their own bounded decoders read ordinary JSON after authentication.
		// Nonstandard charsets and encodings still use the legacy request normalization.
		if c.Request.Method == http.MethodPost && slices.Contains(directJSONPosts, c.FullPath()) {
			kind, params, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
			encoding := c.GetHeader("Content-Encoding")
			if err == nil && kind == "application/json" && (params["charset"] == "" || strings.EqualFold(params["charset"], "utf-8")) &&
				(encoding == "" || strings.EqualFold(encoding, "identity")) {
				c.Next()
				return
			}
		}
		if !prepareBody(c) {
			return
		}
		c.Next()
	}
}
