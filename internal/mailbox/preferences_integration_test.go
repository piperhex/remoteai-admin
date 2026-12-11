//go:build integration

package mailbox

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func preferencesFixture(t *testing.T) *service {
	t.Helper()
	s := databaseFixture(t)
	for _, file := range []string{"20261210-mailbox-push.sql", "20261211-mailbox-preferences.sql"} {
		schema, err := os.ReadFile("../../sql/" + file)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := s.deps.DB.Exec(string(schema)).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

func preferencesRequest(t *testing.T, s *service) func(user, body string, code int) int {
	t.Helper()
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("principal", &platform.Principal{ID: c.GetHeader("Test-Owner")}) })
	router.POST("/settings", s.savePreferences)
	router.GET("/unread", s.unread)
	return func(user, body string, code int) int {
		t.Helper()
		method, path := "GET", "/unread"
		if body != "" {
			method, path = "POST", "/settings"
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Test-Owner", user)
		router.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		var payload struct{ RefreshSeconds int }
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.RefreshSeconds
	}
}

func TestPostgresMailboxRefreshPreference(t *testing.T) {
	s := preferencesFixture(t)
	owner, other := uuid.NewString(), uuid.NewString()
	if err := s.deps.DB.Exec("INSERT INTO users(id) VALUES(?),(?)", owner, other).Error; err != nil {
		t.Fatal(err)
	}
	request := preferencesRequest(t, s)
	if request(owner, "", 200) != 10 {
		t.Fatal("unexpected default")
	}
	request(owner, `{"refreshSeconds":4}`, 400)
	request(owner, `{"refreshSeconds":3601}`, 400)
	request(owner, `{"refreshSeconds":27}`, 201)
	if request(owner, "", 200) != 27 || request(other, "", 200) != 10 {
		t.Fatal("expected account-scoped refresh intervals")
	}
	checkPushSchedule(t, s, owner)
}

func checkPushSchedule(t *testing.T, s *service, owner string) {
	t.Helper()
	db := s.deps.DB
	_, err := s.saveAccount(t.Context(), account{OwnerID: owner, Provider: "qq", Email: "a@example.test"},
		mailCredential{method: appPassword, secret: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO mailbox_push_subscriptions VALUES('sub',?,'binding','destination',now()+interval '1 day')`,
		owner).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(prepareWatches).Error; err != nil {
		t.Fatal(err)
	}
	var job watch
	if err := db.Raw(claimWatch).Scan(&job).Error; err != nil || job.SubscriptionID != "sub" {
		t.Fatal("claim watch", job, err)
	}
	if err := completeWatch(db, job, owner, "42.10"); err != nil {
		t.Fatal(err)
	}
	checkDue := func(seconds int) {
		t.Helper()
		var ok bool
		if err := db.Raw(`SELECT cursor='42.10' AND abs(extract(epoch from due-now())-?) < 2
			FROM mailbox_push_cursors`, seconds).Scan(&ok).Error; err != nil || !ok {
			t.Fatal("expected new schedule and unchanged cursor", seconds, err)
		}
	}
	checkDue(27)
	preferencesRequest(t, s)(owner, `{"refreshSeconds":5}`, 201)
	if err := completeWatch(db, job, owner, "stale"); err != nil {
		t.Fatal(err)
	}
	checkDue(5)
}
