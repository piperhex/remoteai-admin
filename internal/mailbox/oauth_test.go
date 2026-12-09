package mailbox

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
)

func testOAuthConfig() platform.Config {
	return platform.Config{
		"MAILBOX_OAUTH_REDIRECT_URI": "https://mail.example.test" + callbackPath,
		"MAILBOX_GMAIL_CLIENT_ID":    "registered-id", "MAILBOX_GMAIL_CLIENT_SECRET": "client-secret",
		"MAILBOX_ENCRYPTION_KEY": base64.StdEncoding.EncodeToString(make([]byte, 32)),
	}
}

func TestOAuthConsentAndExchange(t *testing.T) {
	config := testOAuthConfig()
	options, ok := clientsFromEnvironment(config).provider("gmail")
	if !ok {
		t.Fatal("registered provider unavailable")
	}
	flow := oauthFlow{Email: "a@example.test", Provider: "gmail", Verifier: randomOpaque()}
	address, err := url.Parse(options.consentURL(flow, "opaque-state"))
	if err != nil {
		t.Fatal(err)
	}
	query := address.Query()
	digest := sha256.Sum256([]byte(flow.Verifier))
	if address.Hostname() != "accounts.google.com" || query.Get("state") != "opaque-state" ||
		query.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(digest[:]) ||
		query.Get("access_type") != "offline" || query.Get("client_secret") != "" {
		t.Fatal("invalid consent request")
	}
	if _, ok := clientsFromEnvironment(config).provider("outlook"); ok {
		t.Fatal("unconfigured provider enabled")
	}
	config["MAILBOX_OAUTH_REDIRECT_URI"] = "http://mail.example.test" + callbackPath
	if _, ok := clientsFromEnvironment(config).provider("gmail"); ok {
		t.Fatal("insecure callback accepted")
	}

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.FormValue("code_verifier") != flow.Verifier ||
			r.FormValue("client_secret") != options.secret {
			t.Error("token endpoint missing credentials or PKCE proof")
		}
		fmt.Fprint(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh"}`)
	}))
	defer tokenServer.Close()
	options.token = tokenServer.URL
	got, err := options.exchange(t.Context(), url.Values{
		"grant_type": {"authorization_code"}, "code": {"provider-code"}, "code_verifier": {flow.Verifier},
	})
	if err != nil || got.Refresh != "fixture-refresh" || got.Access != "fixture-access" {
		t.Fatalf("token exchange failed: %v", err)
	}
}

func TestOAuthStateAndBrowserProof(t *testing.T) {
	addr := os.Getenv("MAILBOX_TEST_REDIS")
	if addr == "" {
		t.Skip("set MAILBOX_TEST_REDIS to an isolated Redis")
	}
	cache := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { cache.Close() })
	service := service{deps: &platform.Dependencies{Config: testOAuthConfig(), Redis: cache}}
	router := gin.New()
	protected := router.Group("/api/mailbox", func(c *gin.Context) {
		c.Set("principal", &platform.Principal{ID: c.GetHeader("X-Test-Owner")})
	})
	service.registerOAuth(router, protected)
	post := func(path, owner, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/mailbox/oauth/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Owner", owner)
		r := httptest.NewRecorder()
		router.ServeHTTP(r, req)
		return r
	}
	var start struct{ ID, URL string }
	response := post("start", "alice", `{"provider":"gmail","email":"alice@example.test"}`)
	if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &start) != nil {
		t.Fatal(response.Code)
	}
	consent, err := url.Parse(start.URL)
	if err != nil {
		t.Fatal(err)
	}
	state := consent.Query().Get("state")
	raw, err := cache.Get(t.Context(), consentKey("state", state)).Result()
	if err != nil || strings.Contains(raw, "alice") || !strings.HasPrefix(raw, "v1:") {
		t.Fatal("unsealed consent state")
	}
	callback := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", callbackPath+"?code=provider-code&state="+state, nil)
		req.Header.Set("Accept-Language", "zh-CN")
		r := httptest.NewRecorder()
		router.ServeHTTP(r, req)
		return r
	}
	page := callback()
	match := regexp.MustCompile(`<code>([A-Z2-7]{13})</code>`).FindStringSubmatch(page.Body.String())
	if page.Code != 200 || len(match) != 2 || page.Header().Get("Cache-Control") != "no-store" ||
		strings.Contains(page.Body.String(), "provider-code") {
		t.Fatal("invalid confirmation page")
	}
	if replay := callback(); replay.Code != 400 {
		t.Fatal("callback replay accepted")
	}
	body := fmt.Sprintf(`{"id":%q,"code":%q}`, start.ID, match[1])
	if other := post("finish", "bob", body); other.Code != 422 {
		t.Fatal("cross-account proof accepted")
	}
	key := consentKey("finish", "alice", start.ID, match[1])
	flow, err := service.takeFlow(context.Background(), key)
	if err != nil || flow.Owner != "alice" || flow.Authorization != "provider-code" || flow.Verifier == "" {
		t.Fatal("original owner could not redeem proof")
	}
	if replay := post("finish", "alice", body); replay.Code != 422 {
		t.Fatal("replayed confirmation code accepted")
	}
}

func TestOutlookUsesDelegatedMailPermissions(t *testing.T) {
	config := testOAuthConfig()
	config["MAILBOX_OUTLOOK_CLIENT_ID"] = "outlook-client"
	config["MAILBOX_OUTLOOK_CLIENT_SECRET"] = "fixture-secret"
	opts, ok := clientsFromEnvironment(config).provider("outlook")
	if !ok {
		t.Fatal("Outlook registration was not enabled")
	}
	address, err := url.Parse(opts.consentURL(oauthFlow{
		Email: "example@outlook.com", Provider: "outlook", Verifier: randomOpaque(),
	}, randomOpaque()))
	if err != nil {
		t.Fatal(err)
	}
	const issuer = "https://login.microsoftonline.com/common/oauth2/v2.0"
	q := address.Query()
	if opts.authorize != issuer+"/authorize" || opts.token != issuer+"/token" ||
		q.Get("scope") != "offline_access https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send" ||
		q.Get("redirect_uri") != config["MAILBOX_OAUTH_REDIRECT_URI"] || q.Get("code_challenge_method") != "S256" {
		t.Fatal("Outlook sign-in must request delegated read and send access with offline refresh and PKCE")
	}
}
