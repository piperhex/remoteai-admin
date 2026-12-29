package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/piperhex/remoteai-admin/internal/clientupdates"
	"github.com/piperhex/remoteai-admin/internal/migrations"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/piperhex/remoteai-admin/internal/readcache/testfixture"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Uses a dedicated local database. The fresh schema installer only targets public.
type updateFixture struct {
	db                                    *gorm.DB
	t                                     *testing.T
	owner, account, device, token, secret string
}

func updatesFixture(t *testing.T) *updateFixture {
	t.Helper()
	if os.Getenv("CLIENT_UPDATES_TEST") != "1" {
		t.Skip("CLIENT_UPDATES_TEST=1 requires disposable local admin_updates Postgres and Redis")
	}
	dsn := strings.Replace(testfixture.DSN, "dbname=admin_go", "dbname=admin_updates", 1)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	if err = migrations.InitializeEmpty(db); err != nil {
		t.Fatal(err)
	}
	f := &updateFixture{db: db, t: t, owner: uuid.NewString(), device: uuid.NewString(), account: uuid.NewString(), secret: uuid.NewString()}
	role := "updates-" + uuid.NewString()
	t.Cleanup(func() {
		db.Exec("DELETE FROM users WHERE id=?", f.owner)
		db.Exec("DELETE FROM rbac_roles WHERE code=?", role)
	})
	f.exec("INSERT INTO rbac_roles(code,name) VALUES (?,?)", role, role)
	for _, permission := range []string{"self.accounts.read", "self.accounts.write"} {
		f.exec(`INSERT INTO rbac_permissions(code,"group",name) VALUES (?, 'test', ?) ON CONFLICT DO NOTHING`, permission, permission)
		f.exec(`INSERT INTO rbac_role_permissions("roleCode","permissionCode") VALUES (?,?)`, role, permission)
	}
	f.exec(`INSERT INTO users(id,email,"passwordHash",role) VALUES (?,?,?,?)`, f.owner, f.owner+"@example.test", "unused", role)
	f.exec(`INSERT INTO synced_accounts(id,"ownerId","accountId",email,auth,"privateDetails")
	VALUES (?,?,?,?,'{"tokens":{"access_token":"token-test-value"}}','{"alias":"private-alias"}')`, uuid.NewString(), f.owner, f.account, f.account+"@example.test")
	f.exec(`INSERT INTO remote_devices("ownerId","deviceId",name,platform,"activeAccountId") VALUES (?,?,'PC','windows',?)`, f.owner, f.device, f.account)
	f.token = f.sign(jwt.MapClaims{"sub": f.owner, "iss": "codex-switch", "exp": time.Now().Add(5 * time.Minute).Unix()})
	return f
}

func (f *updateFixture) exec(query string, params ...any) {
	f.t.Helper()
	if err := f.db.Exec(query, params...).Error; err != nil {
		f.t.Fatal(err)
	}
}

func (f *updateFixture) sign(claims jwt.MapClaims) string {
	value, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(f.secret))
	if err != nil {
		f.t.Fatal(err)
	}
	return value
}

func (f *updateFixture) serve() (*httptest.Server, *platform.Dependencies) {
	f.t.Helper()
	broker := redis.NewClient(&redis.Options{Addr: "127.0.0.1:16380", DB: 13, ContextTimeoutEnabled: true})
	if err := broker.Ping(f.t.Context()).Err(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { broker.Close() })
	deps := &platform.Dependencies{DB: f.db, Redis: broker, Config: platform.Config{"KONG_JWT_SECRET": f.secret, "CHAT_STUN_PORT": "0"}}
	router, runtime, err := New(deps)
	if err != nil {
		f.t.Fatal(err)
	}
	srv := httptest.NewServer(router)
	f.t.Cleanup(func() { runtime.Close(); srv.Close() })
	return srv, deps
}

func (f *updateFixture) connect(srv *httptest.Server, path string, msg platform.JSON) *websocket.Conn {
	f.t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+path, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { conn.Close() })
	if err = conn.WriteJSON(msg); err != nil {
		f.t.Fatal(err)
	}
	return conn
}

func (f *updateFixture) read(conn *websocket.Conn, kind string) platform.JSON {
	f.t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	var msg platform.JSON
	if err := conn.ReadJSON(&msg); err != nil {
		f.t.Fatal(err)
	}
	if msg["type"] != kind {
		f.t.Fatalf("expected %s, got %v topic=%v code=%v", kind, msg["type"], msg["topic"], msg["code"])
	}
	return msg
}

func (f *updateFixture) http(srv *httptest.Server, method, path, body string) any {
	f.t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("X-Device-Id", f.device)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		f.t.Fatalf("%s %s = %d", method, path, response.StatusCode)
	}
	value, err := io.ReadAll(response.Body)
	var decoded any
	if err != nil || json.Unmarshal(value, &decoded) != nil {
		f.t.Fatalf("invalid HTTP response %s", path)
	}
	return decoded
}

func TestClientUpdatesHTTPParityAndCrossInstanceWrites(t *testing.T) {
	f := updatesFixture(t)
	reader, deps := f.serve()
	writer, publisher := f.serve()
	paths := map[string]string{
		"announcement": "/announcements/current", "notifications": "/notifications/recent", "faqs": "/faqs",
		"currency-rates": "/currency-rates", "token-cost-presets": "/token-cost-presets", "title-settings": "/chat/title-settings",
		"update-sharing": "/update-sharing/settings", "devices": "/devices", "profile": "/auth/me", "mailbox": "/api/mailbox/unread",
		"providers": "/devices/providers?includeAggregates=true", "accounts": "/sync/accounts", "web-accounts": "/sync/accounts/web-summary",
		"native-accounts": "/sync/accounts/summary", "usage-quotas": "/official-usage/v2/summary",
	}
	var topics []string
	for name := range paths {
		topics = append(topics, name)
	}
	conn := f.connect(reader, clientupdates.Path, platform.JSON{"type": "subscribe", "topics": topics, "accessToken": f.token, "deviceId": f.device})
	if len(f.read(conn, "ready")["topics"].([]any)) != len(paths) {
		t.Fatal("missing topic")
	}
	values := map[string]any{}
	for range paths {
		msg := f.read(conn, "snapshot")
		values[msg["topic"].(string)] = msg["data"]
	}
	if count := deps.Redis.Exists(t.Context(), "client-read:v1:accounts:"+f.owner).Val(); count != 0 {
		t.Fatal("credential-bearing push populated the HTTP account cache")
	}
	for topic, path := range paths {
		want, got := f.http(reader, "GET", path, ""), values[topic]
		if topic == "usage-quotas" {
			delete(want.(platform.JSON), "updatedAt")
			delete(got.(platform.JSON), "updatedAt")
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("snapshot for %s differs from GET %s", topic, path)
		}
	}
	raw, _ := json.Marshal(values["web-accounts"])
	if strings.Contains(string(raw), "token-test-value") || strings.Contains(string(raw), "private-alias") {
		t.Fatal("private data in web projection")
	}
	watch := f.connect(reader, clientupdates.Path, platform.JSON{"type": "subscribe", "topics": []string{"port-mappings"}, "accessToken": f.token})
	f.read(watch, "ready")
	f.read(watch, "snapshot")
	path := "/devices/" + f.device + "/port-mappings?localDomain=1&linkProtocol=1"
	f.http(writer, "PUT", path, `{"revision":0,"mappings":[{"id":"test","remoteHost":"127.0.0.1","remotePort":443,"localPort":9090,"localDomain":"docs.test","linkProtocol":"https"}]}`)
	documents := f.read(watch, "snapshot")["data"].(platform.JSON)["devices"].(platform.JSON)
	if !reflect.DeepEqual(documents[f.device], f.http(reader, "GET", path, "")) {
		t.Fatal("cross-instance mapping projection differs from GET")
	}
	f.exec("UPDATE users SET disabled=true WHERE id=?", f.owner)
	publisher.Updates.Notify(f.owner, "profile")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := conn.ReadMessage()
	if !websocket.IsCloseError(err, 4001) {
		t.Fatalf("account disable did not revoke stream: %v", err)
	}
}

func TestClientUpdatesRejectsOtherTokenPurposes(t *testing.T) {
	f := updatesFixture(t)
	srv, _ := f.serve()
	for _, claims := range []jwt.MapClaims{
		{"sub": f.owner, "iss": "codex-switch"},
		{"sub": f.owner, "iss": "other", "exp": time.Now().Add(time.Minute).Unix()},
		{"sub": f.owner, "iss": "codex-switch", "exp": time.Now().Add(-time.Second).Unix()},
		{"sub": f.owner, "iss": "codex-switch", "typ": "refresh", "exp": time.Now().Add(time.Minute).Unix()},
	} {
		conn := f.connect(srv, clientupdates.Path, platform.JSON{"type": "subscribe", "topics": []string{"profile"}, "accessToken": f.sign(claims)})
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _, err := conn.ReadMessage()
		if !websocket.IsCloseError(err, 4001) {
			t.Fatalf("invalid credential accepted: %v", err)
		}
	}
}
