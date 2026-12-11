package mailbox

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const settingsPath = "/admin/api/mailbox/oauth-settings"
const pushSettingsPath = "/admin/api/mailbox/push-settings"

func TestMailboxSettingsPermissionAndSecretRedaction(t *testing.T) {
	s := &service{deps: &platform.Dependencies{Config: testOAuthConfig()}}
	s.deps.Authenticate = func(c *gin.Context) (*platform.Principal, error) {
		role := c.GetHeader("X-Fixture-Permission")
		if role == "" {
			return nil, nil
		}
		return &platform.Principal{Permissions: []string{role}}, nil
	}
	router := gin.New()
	s.registerAdminSettings(router)
	for _, route := range []struct{ method, path string }{
		{"GET", settingsPath}, {"PUT", settingsPath}, {"PUT", pushSettingsPath},
	} {
		for role, expect := range map[string]int{"": 401, "admin.mail-services.read": 403, "admin.users.manage": 403} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(route.method, route.path, strings.NewReader("{}"))
			req.Header.Set("X-Fixture-Permission", role)
			router.ServeHTTP(w, req)
			if w.Code != expect || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("unexpected permission result", route, role, w.Code)
			}
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", settingsPath, nil)
	req.Header.Set("X-Fixture-Permission", "admin.mail-services.manage")
	router.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"hasSecret":true`) ||
		strings.Contains(w.Body.String(), "client-secret") || strings.Contains(w.Body.String(), "clientSecret") {
		t.Fatal("expected redacted environment fallback", w.Code)
	}
}

func TestMailboxOAuthCallbackValidation(t *testing.T) {
	for _, u := range []string{"http://mail.example.com" + callbackPath, "https://user@mail.example.com" + callbackPath,
		"https://example.com/wrong", "https://example.com" + callbackPath + "?", "https://example.com" + callbackPath + "#",
		"https://example.com/api/mailbox/oauth/%63allback", "https://mail.example.com:99999" + callbackPath,
		"https://" + callbackPath, "https://mail.example.com" + callbackPath + "?state=fixture"} {
		if validCallback(u) {
			t.Error("unexpected callback accepted", u)
		}
	}
	for _, u := range []string{"https://mail.example.com" + callbackPath, "https://public.example.org:8443" + callbackPath} {
		if !validCallback(u) {
			t.Error("valid callback rejected", u)
		}
	}
}
