//go:build integration

package devices

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	targetsUpgrade = "20261228-webhook-targets.sql"
	forwardUpgrade = "20261228-webhook-forwarding.sql"
	projectUpgrade = "20261229-webhook-message-project.sql"
	historyUpgrade = "20261231-webhook-legacy-targets.sql"
)

// Use the real fixed-only schema in the fixture's rollback transaction. The
// account and computer tables remain available in public for the original FKs.
func setupLegacyWebhooks(t *testing.T) *webhookFixture {
	t.Helper()
	f := setupWebhookFixture(t)
	const isolate = "CREATE SCHEMA webhook_upgrade; SET LOCAL search_path = webhook_upgrade, public"
	if err := f.db.Exec(isolate).Error; err != nil {
		t.Fatal(err)
	}
	f.upgradeWebhooks("20261227-webhooks.sql", "20261228-account-webhooks.sql")
	return f
}

func (f *webhookFixture) upgradeWebhooks(files ...string) {
	f.t.Helper()
	for _, file := range files {
		sql, err := os.ReadFile("../../sql/" + file)
		if err != nil {
			f.t.Fatal(err)
		}
		if err = f.db.Exec(string(sql)).Error; err != nil {
			f.t.Fatal(file, err)
		}
	}
}

func (f *webhookFixture) legacyHook() (deviceHook, string) {
	f.t.Helper()
	key, hash := issueHookKey()
	hook := deviceHook{ID: uuid.NewString(), OwnerID: f.owner, DeviceID: &f.device, SecretHash: hash}
	const insert = `INSERT INTO device_webhooks (id, owner_id, device_id, name, secret_hash)
		VALUES (?, ?, ?, 'review', ?)`
	if err := f.db.Exec(insert, hook.ID, f.owner, f.device, hash).Error; err != nil {
		f.t.Fatal(err)
	}
	return hook, key
}

// The old server sent straight to A. Discard the simulated PC's successful
// acknowledgement without ever creating a gateway request target or receipt.
func (f *webhookFixture) loseWebhookReceipt(call hookCall) {
	f.t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	data := f.gateway.hookCommand(c, commandTarget{owner: f.owner, id: f.device}, call)
	if !sentHook(data, call.ThreadID) {
		f.t.Fatal("the legacy PC did not accept the command")
	}
}

func (f *webhookFixture) bindWebhook(id, computer string) {
	f.t.Helper()
	f.account(`{"action":"setTarget","id":"`+id+`","deviceId":"`+computer+`"}`, 200)
}

func (f *webhookFixture) retryAfterRebinding(hook deviceHook, key string, call hookCall) {
	f.t.Helper()
	path := "/api/v1/webhooks/" + hook.ID
	body, err := json.Marshal(call)
	if err != nil {
		f.t.Fatal(err)
	}
	one := f.relay(f.computer(f.owner, f.device))
	two := f.relay(f.computer(f.owner, f.second))
	if err := touchHook(f.db, &hook); err != nil {
		f.t.Fatal(err)
	}
	call.RequestID = "hook-" + hook.ID + "-" + call.RequestID
	f.loseWebhookReceipt(call)
	if len(one) != 1 || <-one != call {
		f.t.Fatal("wrong legacy request")
	}
	f.upgradeWebhooks(targetsUpgrade, forwardUpgrade, projectUpgrade, historyUpgrade)
	f.bindWebhook(hook.ID, f.second)
	f.upgradeWebhooks(targetsUpgrade, historyUpgrade)
	if f.call(path, key, string(body), 409)["error"] != "request_conflict" || len(two) != 0 {
		f.t.Fatal("a retry without deviceId reached a different PC")
	}
	f.bindWebhook(hook.ID, f.device)
	for range 2 {
		f.call(path, key, string(body), 200)
		if len(one) != 1 || <-one != call {
			f.t.Fatal("retry did not recover the original PC journal key")
		}
	}
	f.account(`{"action":"clearTarget","id":"`+hook.ID+`"}`, 200)
	wrong := `{"deviceId":"` + f.second + `",` + string(body[1:])
	f.call(path, key, wrong, 409)
	if len(one)+len(two) != 0 {
		f.t.Fatal("clearing the binding bypassed a recorded request target")
	}
}

func TestWebhookLegacyMutationsStayOnOriginalComputer(t *testing.T) {
	for _, call := range []hookCall{
		{Action: "conversation.create", RequestID: "create", Message: "review"},
		{Action: "conversation.append", RequestID: "append", Message: "review", ThreadID: "thread"},
	} {
		t.Run(call.Action, func(t *testing.T) {
			f := setupLegacyWebhooks(t)
			hook, key := f.legacyHook()
			f.retryAfterRebinding(hook, key, call)
		})
	}
}

func TestWebhookPreviouslyUpgradedBindingIsNotEvidenceOfOriginalPC(t *testing.T) {
	f := setupLegacyWebhooks(t)
	hook, key := f.legacyHook()
	if err := touchHook(f.db, &hook); err != nil {
		t.Fatal(err)
	}
	// The first release of 055 made device_id nullable without a snapshot.
	if err := f.db.Exec("ALTER TABLE device_webhooks ALTER COLUMN device_id DROP NOT NULL").Error; err != nil {
		t.Fatal(err)
	}
	f.upgradeWebhooks(targetsUpgrade, forwardUpgrade, projectUpgrade)
	f.bindWebhook(hook.ID, f.second)
	const claim = "INSERT INTO webhook_request_targets (hook_id, request_id, device_id) VALUES (?, 'known', ?)"
	if err := f.db.Exec(claim, hook.ID, f.second).Error; err != nil {
		t.Fatal(err)
	}
	f.upgradeWebhooks(historyUpgrade, targetsUpgrade, historyUpgrade)
	two := f.relay(f.computer(f.owner, f.second))
	path := "/api/v1/webhooks/" + hook.ID
	const start = `{"action":"conversation.create","message":"review",`
	f.call(path, key, start+`"requestId":"unknown"}`, 409)
	f.call(path, key, start+`"requestId":"unknown","deviceId":null}`, 409)
	if len(two) != 0 {
		t.Fatal("an unknown original target was replaced with the current binding")
	}
	f.call(path, key, start+`"requestId":"known"}`, 200)
	f.call(path, key, start+`"requestId":"fresh","deviceId":"`+f.second+`"}`, 200)
	f.call(path, key, start+`"requestId":"fresh"}`, 200)
	if len(two) != 3 {
		t.Fatal("expected one recorded request and two calls with the new request ID")
	}
	for _, request := range []string{"known", "fresh", "fresh"} {
		if got := <-two; got.RequestID != "hook-"+hook.ID+"-"+request {
			t.Fatal("lost a recorded or explicitly chosen target", got)
		}
	}
	f.call(path, key, `{"action":"conversation.list"}`, 200)
	assertHookCall(t, two, "conversation.list", "")
	f.call(path, key, `{"message":"review"}`, 200)
}

func TestWebhookLegacyUnusedAndNewKeysKeepImplicitRouting(t *testing.T) {
	f := setupLegacyWebhooks(t)
	old, oldKey := f.legacyHook()
	f.upgradeWebhooks(targetsUpgrade, forwardUpgrade, projectUpgrade, historyUpgrade)
	created := f.settings(f.device, `{"action":"create","name":"new"}`, 201)
	one, two := f.relay(f.computer(f.owner, f.device)), f.relay(f.computer(f.owner, f.second))
	for id, key := range map[string]string{old.ID: oldKey, created["id"].(string): created["key"].(string)} {
		path := "/api/v1/webhooks/" + id
		const first = `{"action":"conversation.create","message":"review","requestId":"first"}`
		f.call(path, key, first, 200)
		assertHookCall(t, one, "conversation.create", "")
		f.upgradeWebhooks(targetsUpgrade, historyUpgrade)
		f.bindWebhook(id, f.second)
		f.call(path, key, first, 409)
		f.call(path, key, `{"action":"conversation.create","message":"review","requestId":"second"}`, 200)
		assertHookCall(t, two, "conversation.create", "")
	}
}
