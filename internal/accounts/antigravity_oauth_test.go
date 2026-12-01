package accounts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestAntigravityOAuthRequiresAnExplicitPair(t *testing.T) {
	for _, input := range []string{"{}", `{"clientId":"id"}`, `{"clientId":"id","clientSecret":" "}`,
		`{"clientId":"","clientSecret":"s"}`, `{"other":true}`, `{"clientId":"","clientSecret":""} {}`} {
		if _, err := decodeAntigravitySettings(strings.NewReader(input)); err == nil {
			t.Fatal("accepted incomplete or ambiguous settings")
		}
	}
}

func TestAntigravityOAuthPublicReadsAndProtectedRotation(t *testing.T) {
	tx := helpSettingsTestDB(t)
	id := newID()
	if err := tx.Exec(`INSERT INTO users(id,email,"passwordHash") VALUES(?,?,?)`, id, id+"@example.test", "fixture").Error; err != nil {
		t.Fatal(err)
	}
	deps := &platform.Dependencies{DB: tx}
	deps.Authenticate = func(c *gin.Context) (*platform.Principal, error) {
		permission := c.GetHeader("test-permission")
		if permission == "" {
			return nil, nil
		}
		return &platform.Principal{ID: id, Email: id + "@example.test", Permissions: []string{permission}}, nil
	}
	router := gin.New()
	(&service{deps: deps}).registerAntigravitySettings(router)
	const public, admin = "/antigravity/oauth-client", "/admin/api/antigravity/oauth-client"
	const manage, read = "admin.official-accounts.manage", "admin.official-accounts.read"
	request := func(method, path, permission, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("test-permission", permission)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, r)
		if out.Code != status {
			t.Fatalf("%s %s: got %d, want %d", method, path, out.Code, status)
		}
		return out
	}
	request(http.MethodGet, public, "", "", 503)
	request(http.MethodGet, admin, "", "", 401)
	request(http.MethodPut, admin, "", "", 401)
	request(http.MethodPut, admin, read, "{}", 403)
	for _, value := range []string{"first", "second"} {
		pair := antigravityOAuth{ClientID: value + "-id", ClientSecret: value + "-test-value"}
		data, err := json.Marshal(pair)
		if err != nil {
			t.Fatal(err)
		}
		request(http.MethodPut, admin, manage, string(data), 200)
		out := request(http.MethodGet, public, "", "", 200)
		var got antigravityOAuth
		if out.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(out.Body.Bytes(), &got) != nil || got != pair {
			t.Fatal("anonymous read did not return the current pair with caching disabled")
		}
	}
	request(http.MethodPut, admin, manage, `{"clientId":"","clientSecret":""}`, 200)
	request(http.MethodGet, public, "", "", 503)
}
