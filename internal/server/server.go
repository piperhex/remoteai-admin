package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/accounts"
	"github.com/piperhex/remoteai-admin/internal/browserextensions"
	"github.com/piperhex/remoteai-admin/internal/browserhome"
	"github.com/piperhex/remoteai-admin/internal/clientupdates"
	"github.com/piperhex/remoteai-admin/internal/content"
	"github.com/piperhex/remoteai-admin/internal/devices"
	"github.com/piperhex/remoteai-admin/internal/filesharing"
	"github.com/piperhex/remoteai-admin/internal/identity"
	"github.com/piperhex/remoteai-admin/internal/mailbox"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/piperhex/remoteai-admin/internal/providermarket"
	"github.com/piperhex/remoteai-admin/internal/sshprofiles"
	"github.com/piperhex/remoteai-admin/internal/telemetryguard"
)

func New(deps *platform.Dependencies) (*gin.Engine, *devices.Runtime, error) {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	if err := configureTrustedProxies(router, deps.Config); err != nil {
		return nil, nil, err
	}
	router.RedirectTrailingSlash = false
	router.UseRawPath = true
	guard, err := telemetryguard.New(deps)
	if err != nil {
		return nil, nil, err
	}
	router.Use(platform.TrackSyncRequest, transportHeaders(), recovery(), guard.Ingress(),
		platform.RequestBodyParser("/api/mailbox/accounts/:id/send", devices.HookPath, devices.HookSettingsPath,
			devices.AccountHooksPath, telemetryguard.DiscoveryClicks,
			telemetryguard.GuestDiscoveryClicks), cors())
	contract, err := platform.LoadContract()
	if err != nil {
		return nil, nil, err
	}
	updates := clientupdates.New(deps)
	router.Use(contract.Middleware(deps), updates.AfterWrite)
	registrations := []func(*gin.Engine, *platform.Dependencies) error{
		identity.Register, accounts.Register, content.Register, sshprofiles.Register, providermarket.Register,
		browserhome.Register, browserextensions.Register, filesharing.Register, mailbox.Register,
	}
	for _, register := range registrations {
		if err := register(router, deps); err != nil {
			return nil, nil, err
		}
	}
	runtime, err := devices.Register(router, deps)
	if err != nil {
		return nil, nil, err
	}
	updates.Register(router)
	staticRoutes(router, deps.Config.Get("PUBLIC_DIR", "public"))
	if err := checkRoutes(router, contract); err != nil {
		runtime.Close()
		return nil, nil, err
	}
	return router, runtime, nil
}

func checkRoutes(router *gin.Engine, contract *platform.Contract) error {
	implemented := map[string]bool{}
	for _, route := range router.Routes() {
		implemented[route.Method+" "+route.Path] = true
	}
	missing := []string{}
	for _, route := range contract.Routes {
		if !implemented[route.Method+" "+route.Path] {
			missing = append(missing, route.Method+" "+route.Path)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("unimplemented legacy routes: %s", strings.Join(missing, ", "))
	}
	return nil
}

func cors() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Vary", "Origin")
		if origin := c.GetHeader("Origin"); origin != "" {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Vary", "Origin")
		}
		c.Header("Access-Control-Allow-Credentials", "true")
		if c.Request.Method == http.MethodOptions {
			c.Header("Content-Length", "0")
			c.Header("Access-Control-Allow-Methods", "GET,HEAD,PUT,PATCH,POST,DELETE")
			c.Header("Access-Control-Allow-Headers", c.GetHeader("Access-Control-Request-Headers"))
			c.Header("Vary", "Origin, Access-Control-Request-Headers")
			c.Status(http.StatusNoContent)
			c.Abort()
			return
		}
		c.Next()
	}
}

func recovery() gin.HandlerFunc {
	handle := func(c *gin.Context, recovered interface{}) {
		if c.Writer.Written() {
			c.Abort()
			return
		}
		c.AbortWithStatusJSON(500, gin.H{"statusCode": 500, "message": "Internal server error"})
	}
	standard := gin.CustomRecovery(handle)
	// A nil writer also prevents Gin from constructing a request and stack dump.
	private := gin.CustomRecoveryWithWriter(nil, handle)
	return func(c *gin.Context) {
		if platform.IsLoungeRequest(c) {
			private(c)
			return
		}
		standard(c)
	}
}
