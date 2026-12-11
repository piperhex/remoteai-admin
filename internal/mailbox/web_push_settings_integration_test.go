//go:build integration

package mailbox

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

func TestWebPushSettingsAreWriteOnlyAndAppliedAcrossInstances(t *testing.T) {
	f := newAdminMailboxFixture(t)
	previous, previousPublic, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	f.service.deps.Config["MAILBOX_VAPID_PRIVATE_KEY"] = previous
	f.service.deps.Config["MAILBOX_VAPID_CONTACT"] = "old@example.org"
	worker := &service{deps: f.service.deps}
	current := func() webPushSettings {
		t.Helper()
		v, err := worker.readWebPush(t.Context(), worker.deps.DB)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if current().publicKey() != previousPublic {
		t.Fatal("environment fallback unavailable")
	}
	private, public, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	change := webPushSettings{private, "ops@example.org"}
	checkPushWrite(t, f, change, 200)
	if current() != change {
		t.Fatal("worker did not pick up saved credentials")
	}
	verifyManagedDelivery(t, worker, change)
	if got := f.call(t, "GET", pushSettingsPath, nil); got.Code != 404 {
		t.Fatal("management read available", got.Code)
	}
	w := f.call(t, "GET", "/api/mailbox/notifications", nil)
	var capabilities map[string]interface{}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &capabilities) != nil || len(capabilities) != 2 ||
		capabilities["webKey"] != public || capabilities["expo"] == nil {
		t.Fatal("unexpected browser capabilities")
	}
	checkPushWrite(t, f, webPushSettings{private, ""}, 400)
	checkPushWrite(t, f, webPushSettings{private, "http://example.org"}, 400)
	checkPushWrite(t, f, webPushSettings{"invalid", change.Contact}, 400)
	if err := f.service.deps.DB.Exec("ALTER TABLE admin_audit_logs ADD CHECK (false) NOT VALID").Error; err != nil {
		t.Fatal(err)
	}
	checkPushWrite(t, f, webPushSettings{previous, "https://example.org/contact"}, 503)
	if current() != change {
		t.Fatal("failed update changed active settings")
	}
	verifyPushStorage(t, f, change)
}

func verifyManagedDelivery(t *testing.T, worker *service, change webPushSettings) {
	t.Helper()
	previous := pushHTTP
	defer func() { pushHTTP = previous }()
	pushHTTP = &http.Client{Transport: testPushTransport(func(r *http.Request) (*http.Response, error) {
		token, key, ok := strings.Cut(r.Header.Get("Authorization"), ", k=")
		parts := strings.Split(strings.TrimPrefix(token, "vapid t="), ".")
		if !ok || key != change.publicKey() || len(parts) != 3 {
			t.Fatal("incorrect delivery signing identity")
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		var claims struct{ Sub string }
		if err != nil || json.Unmarshal(raw, &claims) != nil || claims.Sub != "mailto:"+change.Contact {
			t.Fatal("incorrect push contact")
		}
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	if err := worker.sendPush(t.Context(), worker.deps.DB, testWebDestination(t), pushNotice{}); err != nil {
		t.Fatal(err)
	}
}

func TestWebPushEnablesWorkersAfterStartup(t *testing.T) {
	f := newAdminMailboxFixture(t)
	db := f.service.deps.DB
	schema, err := os.ReadFile("../../sql/20261210-mailbox-push.sql")
	if err != nil || db.Exec(string(schema)).Error != nil {
		t.Fatal("failed to initialize push tables")
	}
	if err := db.Exec("INSERT INTO users(id) VALUES(?)", f.actor.ID).Error; err != nil {
		t.Fatal(err)
	}
	expired := pushSubscription{ID: "expired", OwnerID: f.actor.ID, ExpiresAt: time.Now().Add(-time.Hour)}
	if err := db.Create(&expired).Error; err != nil {
		t.Fatal(err)
	}
	f.service.deps.Config["MAILBOX_EXPO_PUSH_ENABLED"] = "false"
	stop := StartNotifications(f.service.deps)
	defer stop()
	private, _, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	checkPushWrite(t, f, webPushSettings{private, "https://example.org/contact"}, 200)
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); {
		var count int64
		if err := db.Model(&pushSubscription{}).Where("id = ?", expired.ID).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("workers did not start after first admin write")
}

func checkPushWrite(t *testing.T, f *adminMailboxFixture, change webPushSettings, status int) {
	t.Helper()
	w := f.call(t, "PUT", pushSettingsPath, change)
	body := w.Body.String()
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || (status == 200 && body != "{}") {
		t.Fatal("unexpected write-only response", w.Code)
	}
	for _, value := range []string{change.PrivateKey, change.Contact} {
		if value != "" && strings.Contains(body, value) {
			t.Fatal("settings echoed in response")
		}
	}
}

func verifyPushStorage(t *testing.T, f *adminMailboxFixture, change webPushSettings) {
	t.Helper()
	db := f.service.deps.DB
	var policy string
	if err := db.Raw("SELECT policy::text FROM chat_settings WHERE id = ?", webPushSettingsID).Scan(&policy).Error; err != nil {
		t.Fatal(err)
	}
	var logs []string
	if err := db.Raw("SELECT to_jsonb(a)::text FROM admin_audit_logs a").Scan(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(policy, "v1:") || len(logs) != 1 || !strings.Contains(logs[0], webPushSettingsID+".update") {
		t.Fatal("missing ciphertext or audit record")
	}
	for _, value := range []string{change.PrivateKey, change.Contact} {
		if strings.Contains(policy+logs[0], value) {
			t.Fatal("plaintext settings in database or audit")
		}
	}
}
