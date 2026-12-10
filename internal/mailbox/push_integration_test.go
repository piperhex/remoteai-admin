//go:build integration

package mailbox

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

type localPushProvider func(*http.Request) (*http.Response, error)

func (f localPushProvider) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPostgresMailPushDeliveryAndRemoval(t *testing.T) {
	s := databaseFixture(t)
	db := s.deps.DB
	schema, e := os.ReadFile("../../sql/20261210-mailbox-push.sql")
	if e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if e := db.Exec(string(schema)).Error; e != nil {
			t.Fatal(e)
		}
	}
	owner := uuid.NewString()
	if e := db.Exec("INSERT INTO users(id) VALUES(?)", owner).Error; e != nil {
		t.Fatal(e)
	}
	box, err := s.saveAccount(t.Context(), account{OwnerID: owner, Provider: "qq", Email: "user@example.test"}, mailCredential{method: appPassword, secret: "local"})
	if err != nil {
		t.Fatal(err)
	}
	s.deps.Config["MAILBOX_EXPO_PUSH_ENABLED"] = "true"
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("principal", &platform.Principal{ID: owner}) })
	router.POST("/notifications", s.subscribePush)
	router.DELETE("/notifications", s.unsubscribePush)
	request := func(method, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, "/notifications", strings.NewReader(body)))
		if w.Code/100 != 2 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	token := "ExpoPushToken[fixture123456789]"
	binding := pushID("fixture")
	payload := `{"binding":"` + binding + `","token":"` + token + `"}`
	request("POST", payload)
	request("POST", payload)
	if e := db.Exec(prepareWatches).Error; e != nil {
		t.Fatal(e)
	}
	var job watch
	if e := db.Raw(claimWatch).Scan(&job).Error; e != nil || job.MailboxID != box.ID {
		t.Fatal(job, e)
	}
	var second watch
	if e := db.Raw(claimWatch).Scan(&second).Error; e != nil || second.SubscriptionID != "" {
		t.Fatal(second, e)
	}
	var sub pushSubscription
	if e := db.Take(&sub).Error; e != nil || strings.Contains(sub.Destination, token) {
		t.Fatal("registration storage", e)
	}
	notice := makeNotice(box, binding, arrival{"42.10", "Sender", "Meeting", "Friday"})
	previous := pushHTTP
	defer func() { pushHTTP = previous }()
	fail := true
	pushHTTP = &http.Client{Transport: localPushProvider(func(req *http.Request) (*http.Response, error) {
		if fail {
			return nil, errors.New("offline")
		}
		var body struct {
			To, Title, Body string
			Data            pushTarget
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil || body.Body != "Meeting\nFriday" || body.Data != notice.Data || body.To != token {
			t.Fatal(body)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"status":"ok","id":"accepted"}}`))}, nil
	})}
	dest := pushDestination{Token: token}
	checkCursor := func(want string) {
		t.Helper()
		var cursor string
		if e := db.Raw("SELECT cursor FROM mailbox_push_cursors").Scan(&cursor).Error; e != nil || cursor != want {
			t.Fatal(cursor, e)
		}
	}
	if err := s.deliverWatched(t.Context(), job, sub, dest, notice); err == nil {
		t.Fatal("failed delivery accepted")
	}
	checkCursor("")
	fail = false
	if err := s.deliverWatched(t.Context(), job, sub, dest, notice); err != nil {
		t.Fatal(err)
	}
	checkCursor("42.11")
	request("DELETE", `{"id":"`+sub.ID+`","binding":"`+binding+`"}`)
	if err := s.deliverWatched(t.Context(), job, sub, dest, notice); err == nil {
		t.Fatal("delivery after sign-out")
	}
}
