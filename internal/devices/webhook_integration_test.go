//go:build integration

package devices

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/migrations"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type webhookFixture struct {
	t                                *testing.T
	db                               *gorm.DB
	router                           *gin.Engine
	gateway                          *ControlGateway
	owner, device, principal, second string
}

func setupWebhookFixture(t *testing.T) *webhookFixture {
	t.Helper()
	dsn := os.Getenv("WEBHOOK_TEST_DSN")
	if dsn == "" {
		t.Skip("set WEBHOOK_TEST_DSN to a disposable PostgreSQL database")
	}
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
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	t.Cleanup(func() { tx.Rollback() })
	// Parallel test processes replay DDL on the same disposable tables. Serialize
	// the fixtures before either takes a weaker lock and tries to upgrade it.
	if err = tx.Exec("SELECT pg_advisory_xact_lock(hashtext('webhook-test-migrations'))").Error; err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"20261227-webhooks.sql", "053_webhooks.sql"},
		{"20261228-account-webhooks.sql", "054_account_webhooks.sql"},
		{"20261228-webhook-targets.sql", "055_webhook_targets.sql"},
		{"20261228-webhook-forwarding.sql", "056_webhook_forwarding.sql"},
		{"20261229-webhook-message-project.sql", "057_webhook_message_project.sql"},
		{"20261231-webhook-legacy-targets.sql", "058_webhook_legacy_targets.sql"},
	} {
		upgrade, err := os.ReadFile("../../sql/" + pair[0])
		if err != nil {
			t.Fatal(err)
		}
		embedded, err := os.ReadFile("../migrations/" + pair[1])
		if err != nil || !bytes.Equal(upgrade, embedded) {
			t.Fatal("schema drift", pair[0])
		}
		if err = tx.Exec(string(upgrade)).Error; err != nil {
			t.Fatal(err)
		}
	}
	f := &webhookFixture{t: t, db: tx, router: gin.New(), owner: uuid.NewString(), device: uuid.NewString(), second: uuid.NewString()}
	f.principal = f.owner
	if err = tx.Exec(`INSERT INTO users(id,email,"passwordHash") VALUES(?,?,?)`, f.owner, f.owner+"@example.test", "fake").Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{f.device, f.second} {
		if err = tx.Exec(`INSERT INTO remote_devices("ownerId","deviceId",name,platform) VALUES(?,?,?,?)`,
			f.owner, id, "PC", "windows").Error; err != nil {
			t.Fatal(err)
		}
	}
	deps := &platform.Dependencies{DB: tx, Authenticate: func(c *gin.Context) (*platform.Principal, error) {
		if c.GetHeader("Authorization") != "Bearer account" {
			return nil, nil
		}
		return &platform.Principal{ID: f.principal}, nil
	}}
	f.gateway = newControlGateway(&Service{deps})
	f.router.Use(platform.RequestBodyParser(HookPath, HookSettingsPath, AccountHooksPath))
	f.gateway.registerWebhooks(f.router)
	return f
}

func (f *webhookFixture) call(path, key, body string, status int) platform.JSON {
	f.t.Helper()
	method := "POST"
	if body == "" {
		method = "GET"
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "untrusted.example.org"
	req.Header.Set("Forwarded", "host=untrusted.example.org;proto=https")
	req.Header.Set("X-Forwarded-Host", "untrusted.example.org")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatalf("%s %s unexpected status %d want %d", method, path, w.Code, status)
	}
	var result platform.JSON
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		f.t.Fatal(err)
	}
	return result
}

func (f *webhookFixture) settings(device, body string, status int) platform.JSON {
	f.t.Helper()
	return f.call("/api/v1/devices/"+device+"/webhooks", "account", body, status)
}

func TestWebhookV1Lifecycle(t *testing.T) {
	f := setupWebhookFixture(t)
	empty := f.settings(f.device, "", 200)
	if empty["connected"] != false || len(empty["messages"].([]any)) != 0 || len(empty["hooks"].([]any)) != 0 {
		t.Fatal("unexpected initial dashboard")
	}
	created := f.settings(f.device, `{"action":"create","name":"Dot"}`, 201)
	id, key := created["id"].(string), created["key"].(string)
	path := "/api/v1/webhooks/" + id
	other := f.settings(f.second, `{"action":"create","name":"CI"}`, 201)
	message := `{"message":"2 comments","title":"CR #42","requestId":"cr42"}`
	f.call(path, "account", message, 401)
	f.call(path, other["key"].(string), message, 401)
	f.call("/api/v1/devices/"+f.device+"/webhooks", key, "", 401)
	f.call(path, key, `{"action":"delete"}`, 400)
	f.call(path, key, `{"message":"review","deviceId":"another"}`, 400)
	f.call(path, key, `{"action":"message","aCtion":"conversation.create","requestId":"1","message":"review"}`, 400)
	f.call(path, key, `{"action":"conversation.list"}`, 503)
	entry := f.call(path, key, message, 200)["messageId"].(string)
	if f.call(path, key, message, 200)["messageId"] != entry {
		t.Fatal("duplicate delivery")
	}
	f.call(path, key, strings.Replace(message, "2 comments", "3 comments", 1), 409)
	dashboard := f.settings(f.device, "", 200)
	raw, _ := json.Marshal(dashboard)
	if len(dashboard["messages"].([]any)) != 1 || bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte("secret")) {
		t.Fatal("unexpected dashboard data")
	}
	operation := func(action, id string) string { return `{"action":"` + action + `","id":"` + id + `"}` }
	f.settings(f.second, operation("open", entry), 404)
	f.settings(f.second, operation("rotate", id), 404)
	f.settings(f.second, operation("delete", id), 404)
	f.principal = uuid.NewString()
	f.settings(f.device, "", 404)
	f.principal = f.owner
	f.settings(f.device, operation("disable", id), 200)
	f.call(path, key, message, 401)
	f.call(path, key, `{"action":"conversation.read","threadId":"t"}`, 401)
	next := f.settings(f.device, operation("rotate", id), 200)["key"].(string)
	f.call(path, next, message, 401)
	f.settings(f.device, operation("enable", id), 200)
	f.call(path, key, message, 401)
	f.call(path, key, `{"action":"conversation.append","threadId":"t","requestId":"r","message":"go"}`, 401)
	f.call(path, next, message, 200)
	f.settings(f.device, operation("delete", id), 200)
	f.call(path, next, message, 401)
	f.settings(f.device, operation("resolve", entry), 200)
	if f.settings(f.device, operation("open", entry), 200)["handled"] != true {
		t.Fatal("lost inbox entry")
	}
	f.settings(f.device, operation("reopen", entry), 200)
	f.settings(f.device, operation("remove", entry), 200)
	f.settings(f.device, operation("open", entry), 404)
}

func TestWebhookV1PublicAddressUsesOnlyOperatorConfig(t *testing.T) {
	f := setupWebhookFixture(t)
	const field = "publicBaseUrl"
	const setting = "WEBHOOK_PUBLIC_BASE_URL"
	if _, present := f.settings(f.device, "", 200)[field]; present {
		t.Fatal("a gateway header overrode the original same-service contract")
	}
	const publicBase = "https://hooks.example.org:8443/public"
	config := platform.Config{setting: " " + publicBase + "/ "}
	f.gateway.service.deps.Config = config
	f.settings(f.device, `{"action":"create","name":"Dot","publicBaseUrl":"https://untrusted.example.org"}`, 400)
	issued := f.settings(f.device, `{"action":"create","name":"Dot"}`, 201)
	id := issued["id"].(string)
	rotated := f.settings(f.device, `{"action":"rotate","id":"`+id+`"}`, 200)
	for _, response := range []platform.JSON{issued, rotated, f.settings(f.device, "", 200)} {
		if response[field] != publicBase {
			t.Fatal("missing configured external HTTPS base")
		}
	}
	config[setting] = "https://user:secret@private.local"
	invalid := f.settings(f.device, "", 200)
	if v, present := invalid[field]; !present || v != nil {
		t.Fatal("invalid explicit base must not be echoed or fall back to another server")
	}
	path := "/api/v1/webhooks/" + id
	f.call(path, issued["key"].(string), `{"message":"CR"}`, 401)
	f.call(path, rotated["key"].(string), `{"message":"CR"}`, 200)
}

func TestWebhookV1HTTPSDeliveryThroughPublicPrefix(t *testing.T) {
	f := setupWebhookFixture(t)
	f.gateway.service.deps.Config = platform.Config{"WEBHOOK_PUBLIC_BASE_URL": "https://hooks.example.com/relay/"}
	issued := f.settings(f.device, `{"action":"create","name":"Dot"}`, 201)
	address := issued["publicBaseUrl"].(string) + "/api/v1/webhooks/" + issued["id"].(string)

	// Keep hostname verification enabled with httptest's *.example.com certificate.
	// The external caller and its gateway never leave the loopback interface.
	gateway := httptest.NewTLSServer(http.StripPrefix("/relay", f.router))
	t.Cleanup(gateway.Close)
	client := gateway.Client()
	transport := client.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, gateway.Listener.Addr().String())
	}
	body := strings.NewReader(`{"action":"message","requestId":"dot-42","message":"CR ready"}`)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+issued["key"].(string))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var receipt platform.JSON
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&receipt) != nil ||
		receipt["status"] != "received" || receipt["requestId"] != "dot-42" {
		t.Fatal("unexpected HTTPS delivery receipt")
	}
	entry := f.settings(f.device, `{"action":"open","id":"`+receipt["messageId"].(string)+`"}`, 200)
	if entry["message"] != "CR ready" || entry["handled"] != false {
		t.Fatal("delivery did not reach the selected computer's pending inbox")
	}
}

func TestWebhookV1ComputerRelay(t *testing.T) {
	f := setupWebhookFixture(t)
	g := f.gateway
	p := &peer{queue: make(chan outputFrame, 8), done: make(chan struct{})}
	g.sockets[f.owner+":"+f.device] = p
	g.sessions[p] = controlSession{kind: "device", owner: f.owner, device: f.device, webhooks: true, appendAccess: true}
	created := f.settings(f.device, `{"action":"create","name":"Dot"}`, 201)
	id, key := created["id"].(string), created["key"].(string)
	path := "/api/v1/webhooks/" + id
	message := f.call(path, key, `{"message":"External review"}`, 200)["messageId"].(string)
	notification := <-p.queue
	if !bytes.Contains(notification.bytes, []byte("webhook-message")) || bytes.Contains(notification.bytes, []byte("review")) {
		t.Fatal("invalid notification")
	}
	calls := []string{
		`{"action":"conversation.create","requestId":"r1","message":"go"}`,
		`{"action":"conversation.list","search":"go"}`,
		`{"action":"conversation.read","threadId":"t"}`,
		`{"action":"conversation.append","threadId":"t","requestId":"r2","message":"next"}`,
		`{"action":"conversation.stop","threadId":"t","turnId":"turn"}`,
	}
	done := make(chan bool)
	go func() {
		defer close(done)
		for i := 0; i <= len(calls); i++ {
			select {
			case <-t.Context().Done():
				return
			case frame := <-p.queue:
				var cmd struct {
					Type, CommandID string
					Request         hookCall
				}
				if json.Unmarshal(frame.bytes, &cmd) != nil || cmd.Type != "webhook-call" || !cmd.Request.validForRelay() ||
					bytes.Contains(frame.bytes, []byte(key)) {
					t.Error("invalid PC payload")
				}
				if i == 0 && cmd.Request.RequestID != "hook-"+id+"-r1" {
					t.Error("request isolation")
				}
				if i == len(calls) && (cmd.Request.RequestID != "inbox-"+message || cmd.Request.Message != "Reviewed") {
					t.Error("incorrect manual forward")
				}
				err := g.receive(p, platform.JSON{"type": "switch-result", "success": true, "commandId": cmd.CommandID,
					"data": map[string]any{"status": "sent", "threadId": "t"}}, nil)
				if err != nil {
					t.Error(err)
				}
			}
		}
	}()
	for _, body := range calls {
		f.call(path, key, body, 200)
	}
	f.settings(f.device, `{"action":"forward","id":"`+message+`","threadId":"t","message":"Reviewed"}`, 200)
	<-done
	entry := f.settings(f.device, `{"action":"open","id":"`+message+`"}`, 200)
	if entry["threadId"] != "t" || entry["handled"] != true {
		t.Fatal("handoff not recorded")
	}
}

func (a hookCall) validForRelay() bool {
	if a.RequestID != "" && !hookIdentifier.MatchString(a.RequestID) {
		return false
	}
	if strings.HasPrefix(a.RequestID, "hook-") {
		a.RequestID = "scoped"
	}
	return a.valid()
}
