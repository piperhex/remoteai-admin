//go:build integration

package mailbox

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
)

const adminCallback = "https://accounts.example.org" + callbackPath
const managerPermission = "admin.mail-services.manage"

type adminMailboxFixture struct {
	service *service
	router  *gin.Engine
	actor   *platform.Principal
}

func newAdminMailboxFixture(t *testing.T) *adminMailboxFixture {
	t.Helper()
	s := databaseFixture(t)
	s.deps.Config = testOAuthConfig()
	if err := s.deps.DB.Exec(`CREATE TABLE admin_audit_logs (id uuid PRIMARY KEY, "actorId" uuid,
		"actorEmail" text, action text, "targetType" text, "targetId" text, metadata jsonb DEFAULT '{}')`).Error; err != nil {
		t.Fatal(err)
	}
	actor := &platform.Principal{ID: uuid.NewString(), Email: "admin@example.org", Permissions: []string{managerPermission}}
	s.deps.Authenticate = func(c *gin.Context) (*platform.Principal, error) { return actor, nil }
	r := gin.New()
	if err := Register(r, s.deps); err != nil {
		t.Fatal(err)
	}
	return &adminMailboxFixture{s, r, actor}
}

func (f *adminMailboxFixture) call(t *testing.T, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(data))
	request.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, request)
	return w
}

func (f *adminMailboxFixture) update(t *testing.T, change settingsUpdate, status int) settingsStatus {
	t.Helper()
	w := f.call(t, "PUT", settingsPath, change)
	if w.Code != status || strings.Contains(w.Body.String(), "clientSecret") ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unexpected status or non-redacted payload", w.Code)
	}
	var result settingsStatus
	if status == 200 && json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatal("invalid status JSON")
	}
	return result
}

func pair(id, secret string) pairUpdate { return pairUpdate{&id, secret} }

func (f *adminMailboxFixture) provision(t *testing.T) settingsUpdate {
	t.Helper()
	callback := adminCallback
	input := settingsUpdate{pair("managed-google", "secret-one"), pair("managed-ms", "secret-two"), &callback, "environment"}
	saved := f.update(t, input, 200)
	if !saved.Google.HasSecret || !saved.Microsoft.HasSecret || saved.Callback != callback ||
		saved.Revision == "" || saved.Revision == input.Revision {
		t.Fatal("missing saved configuration")
	}
	input.Revision = saved.Revision
	return input
}

func TestMailboxSettingsStorageAndRotation(t *testing.T) {
	f := newAdminMailboxFixture(t)
	input := f.provision(t)
	initial, err := f.service.readClients(t.Context(), f.service.deps.DB)
	if err != nil || initial.Google != (clientPair{"managed-google", "secret-one"}) {
		t.Fatal("invalid saved Google client")
	}
	stale := input
	input.Google.Secret = ""
	input.Microsoft.Secret = "rotated-secret"
	updated := f.update(t, input, 200)
	f.update(t, stale, 409)
	input.Revision = updated.Revision
	stored, err := f.service.readClients(t.Context(), f.service.deps.DB)
	if err != nil || stored.Google != initial.Google || stored.Microsoft.Secret != "rotated-secret" {
		t.Fatal("blank secret retention or explicit rotation failed")
	}
	input.Google = pair("new-client", "")
	f.update(t, input, 400)
	input.Google = pair("new-client", "new-secret")
	input.Microsoft = pair("", "")
	after := f.update(t, input, 200)
	if after.Microsoft.HasSecret || after.Microsoft.ID != "" || !after.Google.HasSecret {
		t.Fatal("cleared client still present")
	}
	if _, ok := f.service.activeOAuth(t.Context(), "outlook"); ok {
		t.Fatal("cleared client still enabled")
	}
	opts, ok := f.service.activeOAuth(t.Context(), "gmail")
	if !ok || opts.clientID != "new-client" || opts.secret != "new-secret" {
		t.Fatal("replacement client unavailable")
	}
	w := f.call(t, "GET", settingsPath, nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "new-secret") {
		t.Fatal("secret in settings response")
	}
	f.verifyStorage(t)
}

func (f *adminMailboxFixture) verifyStorage(t *testing.T) {
	t.Helper()
	var policy string
	if err := f.service.deps.DB.Raw("SELECT policy::text FROM chat_settings WHERE id = ?", settingsID).Scan(&policy).Error; err != nil {
		t.Fatal(err)
	}
	var logs []string
	if err := f.service.deps.DB.Raw("SELECT to_jsonb(a)::text FROM admin_audit_logs a").Scan(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 || !strings.Contains(policy, "v1:") {
		t.Fatal("missing audit rows or ciphertext")
	}
	for _, log := range logs {
		if !strings.Contains(log, "mailbox-oauth.update") || !strings.Contains(log, f.actor.ID) {
			t.Fatal("missing audit attribution")
		}
	}
	for _, value := range []string{"secret-one", "secret-two", "rotated-secret", "new-secret", "new-client", adminCallback} {
		if strings.Contains(policy+strings.Join(logs, ""), value) {
			t.Fatal("sensitive data in storage or audit fields")
		}
	}
}

func TestMailboxSettingsAuditFailureRollsBack(t *testing.T) {
	f := newAdminMailboxFixture(t)
	input := f.provision(t)
	if err := f.service.deps.DB.Exec("ALTER TABLE admin_audit_logs ADD CHECK (false) NOT VALID").Error; err != nil {
		t.Fatal(err)
	}
	input.Google = pair("replacement", "unsaved-secret")
	f.update(t, input, 503)
	got, err := f.service.readClients(t.Context(), f.service.deps.DB)
	if err != nil || got.Revision != input.Revision || got.Google.ID != "managed-google" {
		t.Fatal("failed audit committed a settings change")
	}
}

func TestMailboxOAuthUsesManagedSettings(t *testing.T) {
	f := newAdminMailboxFixture(t)
	input := f.provision(t)
	addr := os.Getenv("MAILBOX_TEST_REDIS")
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Skip("set MAILBOX_TEST_REDIS to a local fixture")
	}
	f.service.deps.Redis = redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { f.service.deps.Redis.Close() })
	w := f.call(t, "POST", "/api/mailbox/oauth/start", map[string]string{"provider": "gmail", "email": customEmail})
	var flow struct{ URL string }
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &flow) != nil {
		t.Fatal("managed OAuth start failed", w.Code)
	}
	u, err := url.Parse(flow.URL)
	if err != nil || u.Query().Get("client_id") != *input.Google.ID ||
		u.Query().Get("redirect_uri") != *input.Callback || strings.Contains(flow.URL, input.Google.Secret) {
		t.Fatal("provider authorization did not use managed settings")
	}
	old := tokenHTTP.Transport
	t.Cleanup(func() { tokenHTTP.Transport = old })
	tokenHTTP.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "oauth2.googleapis.com" || r.FormValue("client_id") != *input.Google.ID ||
			r.FormValue("client_secret") != input.Google.Secret || r.FormValue("grant_type") != "refresh_token" {
			t.Fatal("refresh did not use managed settings")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"managed-token"}`))}, nil
	})
	token, err := f.service.oauthAccessToken(t.Context(), account{Provider: "gmail"}, "test-refresh")
	if err != nil || token != "managed-token" {
		t.Fatal("managed OAuth refresh failed", err)
	}
}
