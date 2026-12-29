package accounts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/piperhex/remoteai-admin/internal/readcache/testfixture"
)

func TestOAuthSnapshotContainsOnlyPublicIdentity(t *testing.T) {
	value := oauthUpdate(object{"status": "complete", "account": object{
		"id": "account", "email": "owner@example.test", "codexAccessToken": "private", "auth": object{"tokens": "private"},
		"privateDetails": object{"alias": "private"}, "note": "private",
	}})
	data, err := json.Marshal(value)
	if err != nil || strings.Contains(string(data), "private") || !strings.Contains(string(data), "owner@example.test") {
		t.Fatal("unexpected OAuth projection")
	}
}

func TestOAuthWatchPacesProviderAndKeepsSessionOwnership(t *testing.T) {
	store := testfixture.Open(t)
	var calls atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/accounts/deviceauth/token" || r.Method != "POST" {
			t.Error("unexpected provider request")
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer provider.Close()
	s := &service{deps: &platform.Dependencies{DB: store.DB, Redis: store.Redis, Config: platform.Config{"CODEX_OAUTH_ISSUER": provider.URL}}}
	user := &platform.Principal{ID: uuid.NewString()}
	result, err := s.startDeviceSession(user, personalOAuth, deviceSessionOptions{Device: "local", Code: "fixture", Interval: 15})
	if err != nil {
		t.Fatal(err)
	}
	id := str(obj(result)["sessionId"])
	key := string(personalOAuth) + ":" + id
	defer store.Redis.Del(t.Context(), key, key+":poll")
	if _, _, err = s.watchOAuth(t.Context(), &platform.Principal{ID: uuid.NewString()}, id, false); err == nil {
		t.Fatal("cross-user OAuth session")
	}
	for range 2 {
		data, delay, err := s.watchOAuth(t.Context(), user, id, false)
		if err != nil || obj(data)["status"] != "pending" || delay != 15*time.Second {
			t.Fatal("pending", err, delay)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("reconnect dispatched another request before provider interval")
	}
	if err = s.saveSession(key, object{"ownerId": user.ID, "status": "complete", "account": object{"id": "account", "auth": "private"}}, time.Minute); err != nil {
		t.Fatal(err)
	}
	data, delay, err := s.watchOAuth(t.Context(), user, id, false)
	if err != nil || obj(data)["status"] != "complete" || delay != 0 || calls.Load() != 1 {
		t.Fatal("terminal result", err, delay)
	}
}

func TestOfficialOAuthRechecksPermissionAfterExchange(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/token":
			_, _ = w.Write([]byte(`{"authorization_code":"code","code_verifier":"test"}`))
		case "/oauth/token":
			_, _ = w.Write([]byte(`{"id_token":"test","access_token":"test","refresh_token":"test"}`))
		default:
			t.Error("unexpected provider request")
		}
	}))
	defer provider.Close()
	s := &service{deps: &platform.Dependencies{Config: platform.Config{"CODEX_OAUTH_ISSUER": provider.URL}}}
	user := &platform.Principal{ID: uuid.NewString(), Permissions: []string{"admin.official-accounts.manage"}}
	s.deps.Updates.Principal = func(_ context.Context, id string) (*platform.Principal, error) {
		return &platform.Principal{ID: id, Permissions: []string{"self.accounts.write"}}, nil
	}
	_, err := s.completeDevice(user, object{"deviceAuthId": "test", "userCode": "test"}, officialOAuth)
	if failure, ok := err.(*platform.HTTPError); !ok || failure.Status != 403 {
		t.Fatal("revoked official write was not rejected", err)
	}
}
