//go:build integration

package mailbox

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func databaseFixture(t *testing.T) *service {
	t.Helper()
	dsn := os.Getenv("MAILBOX_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set MAILBOX_TEST_POSTGRES to a disposable local PostgreSQL fixture")
	}
	endpoint, err := url.Parse(dsn)
	if err != nil || endpoint.Scheme != "postgres" || endpoint.Hostname() != "127.0.0.1" {
		t.Fatal("expected a local PostgreSQL fixture URL")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	pool.SetMaxOpenConns(1)
	// Isolate fixtures even when multiple integration tests share this disposable local instance.
	schema := "mailbox_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := db.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec("DROP SCHEMA " + schema + " CASCADE") })
	if err := db.Exec("SET search_path TO " + schema).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE users (id uuid PRIMARY KEY)").Error; err != nil {
		t.Fatal(err)
	}
	settingsSchema, err := os.ReadFile("../../sql/20260913-chat-settings.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(string(settingsSchema)).Error; err != nil {
		t.Fatal(err)
	}
	sql, err := os.ReadFile("../../sql/20261209-mailbox-accounts.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.Exec(string(sql)).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"20261211-mailbox-read-cutoff.sql", "20261211-mailbox-recipients.sql"} {
		upgrade, err := os.ReadFile("../../sql/" + file)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := db.Exec(string(upgrade)).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("t", 32)))
	return &service{deps: &platform.Dependencies{DB: db, Config: platform.Config{"MAILBOX_ENCRYPTION_KEY": key}}}
}

func TestPostgresOwnershipRotationAndDisconnect(t *testing.T) {
	s := databaseFixture(t)
	ctx := context.Background()
	owner, other := uuid.NewString(), uuid.NewString()
	if err := s.deps.DB.Exec("INSERT INTO users (id) VALUES (?),(?)", owner, other).Error; err != nil {
		t.Fatal(err)
	}
	request := account{OwnerID: owner, Provider: "qq", Email: "Name@qq.com"}
	a, err := s.saveAccount(ctx, request, mailCredential{method: appPassword, secret: "original"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Email != "name@qq.com" || a.EncryptedSecret == "original" {
		t.Fatal("credential stored unencrypted")
	}
	download := gin.New()
	download.Use(func(c *gin.Context) { c.Set("principal", &platform.Principal{ID: other}) })
	download.GET("/accounts/:id/messages/:uid/attachments/:part", s.imapRequest(accountAttachment, transferTimeout))
	notOwner := httptest.NewRecorder()
	download.ServeHTTP(notOwner, httptest.NewRequest("GET", "/accounts/"+a.ID+"/messages/1.4/attachments/2", nil))
	if notOwner.Code != http.StatusNotFound {
		t.Fatal("attachment access escaped owner scope", notOwner.Code)
	}
	if _, err := s.lookup(ctx, other, a.ID); err == nil {
		t.Fatal("other user could load the account")
	}
	b, err := s.saveAccount(ctx, a, mailCredential{method: appPassword, secret: "renewed"})
	if err != nil || b.ID != a.ID {
		t.Fatal("reconnect changed id", err)
	}
	if err := s.replaceSecret(ctx, a, "original", "stale"); err == nil {
		t.Fatal("stale rotation succeeded")
	}
	if err := s.replaceSecret(ctx, b, "renewed", "rotated"); err != nil {
		t.Fatal(err)
	}
	rotated, err := s.lookup(ctx, owner, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if credential, err := s.accessCredential(ctx, rotated); err != nil || credential != (mailCredential{method: appPassword, secret: "rotated"}) {
		t.Fatal("rotation lost", err)
	}
	testAccountRoutes(t, s, owner, other, a)
}

func testAccountRoutes(t *testing.T, s *service, owner, other string, a account) {
	t.Helper()
	s.deps.Authenticate = func(c *gin.Context) (*platform.Principal, error) {
		id := c.GetHeader("X-Test-User")
		if id != owner && id != other {
			return nil, nil
		}
		return &platform.Principal{ID: id}, nil
	}
	r := gin.New()
	if err := Register(r, s.deps); err != nil {
		t.Fatal(err)
	}
	request := func(user, method, path string) (int, string) {
		req := httptest.NewRequest(method, "/api/mailbox/accounts"+path, strings.NewReader("{}"))
		req.Header.Set("X-Test-User", user)
		res := httptest.NewRecorder()
		r.ServeHTTP(res, req)
		return res.Code, res.Body.String()
	}
	if code, _ := request("", http.MethodGet, ""); code != 401 {
		t.Fatal(code)
	}
	if code, result := request(other, http.MethodGet, ""); code != 200 || strings.Contains(result, a.Email) {
		t.Fatal(code, result)
	}
	if code, _ := request("", http.MethodPost, "/"+a.ID+"/read-all"); code != 401 {
		t.Fatal(code)
	}
	if code, _ := request(other, http.MethodPost, "/"+a.ID+"/read-all"); code != 404 {
		t.Fatal(code)
	}
	if code, _ := request(other, http.MethodDelete, "/"+a.ID); code != 404 {
		t.Fatal(code)
	}
	if code, result := request(owner, http.MethodGet, ""); code != 200 || !strings.Contains(result, a.Email) ||
		strings.Contains(result, "encrypted") || strings.Contains(result, "v1:") {
		t.Fatal(code, result)
	}
	if code, _ := request(owner, http.MethodDelete, "/"+a.ID); code != 200 {
		t.Fatal(code)
	}
	if _, err := s.lookup(context.Background(), owner, a.ID); err == nil {
		t.Fatal("disconnect left credential accessible")
	}
}
