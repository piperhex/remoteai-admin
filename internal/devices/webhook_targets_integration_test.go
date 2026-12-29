//go:build integration

package devices

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func (f *webhookFixture) unbound() (string, string, string) {
	f.t.Helper()
	key := f.account(`{"action":"createUnbound","name":"By request"}`, 201)
	id := key["id"].(string)
	return id, "/api/v1/webhooks/" + id, key["key"].(string)
}

func (f *webhookFixture) insertComputer(owner, os string) string {
	f.t.Helper()
	id := uuid.NewString()
	if err := f.db.Exec(`INSERT INTO remote_devices("ownerId","deviceId",name,platform)
		VALUES(?,?,?,?)`, owner, id, "Not visible", os).Error; err != nil {
		f.t.Fatal(err)
	}
	return id
}

func TestWebhookDeviceListScopedByKey(t *testing.T) {
	f := setupWebhookFixture(t)
	other := uuid.NewString()
	if err := f.db.Exec(`INSERT INTO users(id,email,"passwordHash") VALUES(?,?,?)`, other, other+"@example.test", "fake").Error; err != nil {
		t.Fatal(err)
	}
	hidden := []string{f.insertComputer(other, "windows"), f.insertComputer(f.owner, "Android"), f.insertComputer(f.owner, "ios")}
	id, path, key := f.unbound()
	fixed := f.settings(f.device, `{"action":"create","name":"Fixed"}`, 201)
	peer := f.computer(f.owner, f.second)
	const list = `{"action":"device.list"}`
	f.call(path, "account", list, 401)
	f.call(path, fixed["key"].(string), list, 401)
	f.call(path, key, `{"action":"device.list","deviceId":"invalid"}`, 400)
	filtered := f.call(path, key, `{"action":"device.list","deviceId":"`+f.device+`","cwd":"/repo"}`, 200)
	rows := filtered["devices"].([]any)
	if filtered["deviceId"] != nil || filtered["cwd"] != "/repo" || len(rows) != 1 ||
		rows[0].(map[string]any)["deviceId"] != f.device {
		t.Fatal("a device filter must not change the binding or list a different PC")
	}
	answer := f.call(path, key, list, 200)
	devices := answer["devices"].([]any)
	if len(devices) != 2 || answer["deviceId"] != nil || len(peer.queue) != 0 {
		t.Fatal("device.list must return only the owner's computers, without sending PC commands")
	}
	for _, item := range devices {
		row := item.(map[string]any)
		online := row["deviceId"] == f.second
		if len(row) != 4 || row["connected"] != online || row["projects"] != online || row["name"] != "PC" ||
			(!online && row["deviceId"] != f.device) {
			t.Fatal("wrong metadata or leaked a private field", item)
		}
	}
	for _, device := range hidden {
		f.call(path, key, `{"action":"device.list","deviceId":"`+device+`","cwd":"/repo"}`, 404)
		body := `{"deviceId":"` + device + `","message":"hello"}`
		if f.call(path, key, body, 404)["error"] != "unknown_device" {
			t.Fatal("a hidden device was distinguishable from an unknown ID")
		}
		f.account(`{"action":"setTarget","id":"`+id+`","deviceId":"`+device+`"}`, 404)
	}
	result := f.call("/api/v1/webhooks/"+fixed["id"].(string), fixed["key"].(string), list, 200)
	if result["deviceId"] != f.device || len(result["devices"].([]any)) != 1 ||
		result["devices"].([]any)[0].(map[string]any)["deviceId"] != f.device {
		t.Fatal("fixed key exposed another computer")
	}
	f.account(`{"action":"disable","id":"`+id+`"}`, 200)
	f.call(path, key, list, 401)
}

func TestWebhookTargetIsRequiredAndInboxKeepsItsComputer(t *testing.T) {
	f := setupWebhookFixture(t)
	id, path, key := f.unbound()
	const body = `"requestId":"once","message":"review"}`
	for _, invalid := range []string{`{"deviceId":"",`, `{"deviceId":null,`, `{"deviceId":"invalid",`,
		`{"deviceId":"` + f.device + `","DeviceId":"` + f.second + `",`} {
		f.call(path, key, invalid+body, 400)
	}
	if f.call(path, key, "{"+body, 400)["error"] != "device_required" {
		t.Fatal("must not default to the latest or first computer")
	}
	request := func(device string) string { return `{"deviceId":"` + device + `",` + body }
	receipt := f.call(path, key, request(strings.ToUpper(f.second)), 200)
	if receipt["deviceId"] != f.second || f.call(path, key, request(f.second), 200)["messageId"] != receipt["messageId"] {
		t.Fatal("inconsistent offline delivery")
	}
	f.call(path, key, request(f.device), 409)
	entry := receipt["messageId"].(string)
	dashboard := f.account("", 200)
	if len(dashboard["hooks"].([]any)) != 0 || len(dashboard["unboundHooks"].([]any)) != 1 ||
		len(dashboard["messages"].([]any)) != 1 || len(f.settings(f.device, "", 200)["messages"].([]any)) != 0 ||
		len(f.settings(f.second, "", 200)["messages"].([]any)) != 1 {
		t.Fatal("incompatible legacy dashboard")
	}
	one := f.relay(f.computer(f.owner, f.device))
	two := f.relay(f.computer(f.owner, f.second))
	f.account(`{"action":"setTarget","id":"`+id+`","deviceId":"`+f.device+`","cwd":"/repo"}`, 200)
	assertHookCall(t, one, "project.check", "/repo")
	f.account(`{"action":"conversations","id":"`+entry+`"}`, 200)
	assertHookCall(t, two, "conversation.list", "")
	f.account(`{"action":"forward","id":"`+entry+`","message":"review"}`, 200)
	assertHookCall(t, two, "conversation.create", "")
	f.call(path, key, "{"+body, 409)
	if f.account(`{"action":"open","id":"`+entry+`"}`, 200)["deviceId"] != f.second {
		t.Fatal("changed an existing message's computer")
	}
}

func assertHookCall(t *testing.T, calls <-chan hookCall, action, cwd string) {
	t.Helper()
	select {
	case call := <-calls:
		if call.Action != action || call.Cwd != cwd {
			t.Fatalf("got %s in %q, expected %s in %q", call.Action, call.Cwd, action, cwd)
		}
	default:
		t.Fatal("missing PC call", action)
	}
}

func TestWebhookRoutesEveryOperationAndRejectsCrossComputerRetry(t *testing.T) {
	f := setupWebhookFixture(t)
	id, path, key := f.unbound()
	one := f.relay(f.computer(f.owner, f.device))
	two := f.relay(f.computer(f.owner, f.second))
	for action, fields := range map[string]string{
		"project.list":        "",
		"conversation.list":   "",
		"conversation.create": `,"requestId":"make","message":"go","title":"test"`,
		"conversation.append": `,"requestId":"more","message":"go","threadId":"th"`,
		"conversation.read":   `,"threadId":"th"`,
		"conversation.stop":   `,"threadId":"th","turnId":"turn"`,
	} {
		start := `{"action":"` + action + `"` + fields
		if f.call(path, key, start+`}`, 400)["error"] != "device_required" {
			t.Fatal("missing device accepted", action)
		}
		body := start + `,"deviceId":"` + f.second + `"}`
		if f.call(path, key, body, 200)["deviceId"] != f.second {
			t.Fatal("missing destination in reply")
		}
		assertHookCall(t, two, action, "")
		if strings.Contains(fields, "requestId") {
			f.call(path, key, strings.Replace(body, f.second, f.device, 1), 409)
			f.call(path, key, body, 200)
			assertHookCall(t, two, action, "")
		}
	}
	f.account(`{"action":"setTarget","id":"`+id+`","deviceId":"`+f.device+`"}`, 200)
	f.call(path, key, `{"action":"conversation.create","requestId":"make","message":"go","title":"test"}`, 409)
	if len(one) != 0 {
		t.Fatal("an operation also ran on the other computer")
	}
	f.call(path, key, `{"action":"conversation.list","deviceId":"`+f.device+`"}`, 200)
	assertHookCall(t, one, "conversation.list", "")
	if f.call(path, key, `{"message":"review","deviceId":"`+f.second+`"}`, 400)["error"] != "device_mismatch" {
		t.Fatal("overrode fixed device")
	}
	f.account(`{"action":"delete","id":"`+id+`"}`, 200)
	var count int64
	if err := f.db.Table("webhook_request_targets").Where("hook_id = ?", id).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("orphaned request targets")
	}
}

func TestWebhookChangeComputerIsAtomicAndIndependent(t *testing.T) {
	f := setupWebhookFixture(t)
	fixed := f.settings(f.device, `{"action":"create","name":"Legacy"}`, 201)
	id, path, key := f.unbound()
	set := `{"action":"setTarget","id":"` + id + `","deviceId":"`
	clear := `{"action":"clearTarget","id":"` + id + `"}`
	f.settings(f.device, `{"action":"createUnbound","name":"no"}`, 400)
	f.settings(f.device, set+f.second+`"}`, 400)
	f.settings(f.device, clear, 400)
	f.account(`{"action":"createUnbound","name":"no","cwd":"/repo"}`, 400)
	f.account(`{"action":"createUnbound","name":"no","deviceId":"`+f.device+`"}`, 400)
	f.account(`{"action":"setProject","id":"`+id+`","cwd":"/repo"}`, 400)
	f.account(`{"action":"setTarget","id":"`+id+`"}`, 400)
	f.account(set+f.device+`","cwd":"/repo"}`, 503)
	f.principal = uuid.NewString()
	f.account(clear, 404)
	f.principal = f.owner
	one, two := f.relay(f.computer(f.owner, f.device)), f.relay(f.computer(f.owner, f.second))
	f.account(set+f.device+`","cwd":"/repo"}`, 200)
	assertHookCall(t, one, "project.check", "/repo")
	f.account(set+f.second+`","cwd":"/invalid"}`, 400)
	assertHookCall(t, two, "project.check", "/invalid")
	f.call(path, key, `{"action":"conversation.list"}`, 200)
	assertHookCall(t, one, "conversation.list", "/repo")
	f.account(set+f.second+`"}`, 200)
	f.call(path, key, `{"action":"conversation.list"}`, 200)
	assertHookCall(t, two, "conversation.list", "")
	f.call("/api/v1/webhooks/"+fixed["id"].(string), fixed["key"].(string), `{"action":"conversation.list"}`, 200)
	assertHookCall(t, one, "conversation.list", "")
	f.account(clear, 200)
	f.call(path, key, `{"action":"conversation.list"}`, 400)
	f.call(path, key, `{"action":"project.list","deviceId":"`+f.device+`"}`, 200)
	assertHookCall(t, one, "project.list", "")
}

func TestWebhookTargetLimitsAndDeletion(t *testing.T) {
	f := setupWebhookFixture(t)
	id, path, key := f.unbound()
	for i := 0; i < maxHooks; i++ {
		if i > 0 {
			f.unbound()
		}
		f.settings(f.device, `{"action":"create","name":"fixed"}`, 201)
	}
	f.account(`{"action":"createUnbound","name":"too many"}`, 409)
	f.account(`{"action":"setTarget","id":"`+id+`","deviceId":"`+f.device+`"}`, 409)
	fixed := f.settings(f.second, `{"action":"create","name":"fixed"}`, 201)
	f.account(`{"action":"clearTarget","id":"`+fixed["id"].(string)+`"}`, 409)
	for _, device := range []string{f.device, f.second} {
		if err := f.db.Exec(`DELETE FROM remote_devices WHERE "ownerId"=? AND "deviceId"=?`, f.owner, device).Error; err != nil {
			t.Fatal(err)
		}
	}
	const list = `{"action":"device.list"}`
	if len(f.call(path, key, list, 200)["devices"].([]any)) != 0 ||
		len(f.account("", 200)["unboundHooks"].([]any)) != maxHooks {
		t.Fatal("removing computers must not delete unbound keys")
	}
	f.call(path, key, `{"deviceId":"`+f.device+`","message":"gone"}`, 404)
	if err := f.db.Exec("DELETE FROM users WHERE id = ?", f.owner).Error; err != nil {
		t.Fatal(err)
	}
	f.call(path, key, list, 401)
}
