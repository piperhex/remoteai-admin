//go:build integration

package devices

import (
	"os"
	"strings"
	"testing"
)

func TestWebhookExplicitTargetsForEveryOperation(t *testing.T) {
	f := setupWebhookFixture(t)
	one := f.relay(f.computer(f.owner, f.device))
	two := f.relay(f.computer(f.owner, f.second))
	fixed := f.account(`{"action":"create","name":"Review","deviceId":"`+f.device+`","cwd":"/repo"}`, 201)
	assertHookCall(t, one, "project.check", "/repo")
	path, key := "/api/v1/webhooks/"+fixed["id"].(string), fixed["key"].(string)
	if f.account("", 200)["requestTargets"] != true {
		t.Fatal("new clients cannot discover support for explicit request targets")
	}
	for action, fields := range map[string]string{
		"message":             `,"title":"Review","message":"hello","requestId":"inbox"`,
		"device.list":         "",
		"project.list":        `,"search":"test","cursor":"50"`,
		"conversation.create": `,"requestId":"create","message":"go"`,
		"conversation.list":   "",
		"conversation.read":   `,"threadId":"thread"`,
		"conversation.append": `,"requestId":"append","threadId":"thread","message":"more"`,
		"conversation.stop":   `,"threadId":"thread","turnId":"turn"`,
	} {
		body := `{"action":"` + action + `","deviceId":"` + f.device + `","cwd":"/other"` + fields + `}`
		wrong := strings.Replace(body, f.device, f.second, 1)
		if f.call(path, key, wrong, 400)["error"] != "device_mismatch" {
			t.Fatal("fixed binding bypassed", action)
		}
		result := f.call(path, key, body, 200)
		if result["deviceId"] != f.device || len(two) != 0 {
			t.Fatal("unexpected computer", action)
		}
		switch action {
		case "message", "device.list":
			if result["cwd"] != "/other" || len(one) != 0 {
				t.Fatal("offline operation lost its project or called a computer", action)
			}
		case "project.list":
			if result["cwd"] != "/other" || result["defaultCwd"] != "/repo" || len(result["projects"].([]any)) != 1 {
				t.Fatal("project discovery replaced the default or filtered the list")
			}
			if cmd := <-one; cmd.Action != action || cmd.Cwd != "" || cmd.Search != "test" || cmd.Cursor != "50" {
				t.Fatal("unexpected project discovery command", cmd)
			}
		default:
			assertHookCall(t, one, action, "/other")
		}
	}
	f.call(path, key, `{"action":"conversation.list"}`, 200)
	assertHookCall(t, one, "conversation.list", "/repo")
}

func TestWebhookOfflineDeliveryRetainsRequestedProject(t *testing.T) {
	f := setupWebhookFixture(t)
	hook, path, key := f.unbound()
	const cwd = `D:\Projects\项目 A`
	body := `{"requestId":"same","deviceId":"` + f.device + `","cwd":"D:\\Projects\\项目 A","message":"review"}`
	receipt := f.call(path, key, body, 200)
	id := receipt["messageId"].(string)
	if receipt["cwd"] != cwd || f.call(path, key, body, 200)["messageId"] != id {
		t.Fatal("offline retry lost the original project")
	}
	changed := strings.Replace(body, "项目 A", "项目 B", 1)
	if f.call(path, key, changed, 409)["error"] != "request_conflict" {
		t.Fatal("a retry changed the project")
	}
	f.call(path, key, strings.Replace(body, `"cwd"`, `"Cwd":"/repo","cwd"`, 1), 400)
	f.call(path, key, strings.Replace(body, `D:\\Projects\\项目 A`, `relative`, 1), 400)
	one := f.relay(f.computer(f.owner, f.device))
	f.account(`{"action":"setTarget","id":"`+hook+`","deviceId":"`+f.device+`","cwd":"/repo"}`, 200)
	assertHookCall(t, one, "project.check", "/repo")
	page := f.account("", 200)["messages"].([]any)
	if len(page) != 1 || page[0].(map[string]any)["cwd"] != cwd {
		t.Fatal("a later binding replaced the delivery project")
	}
	f.account(`{"action":"delete","id":"`+hook+`"}`, 200)
	if f.account(`{"action":"open","id":"`+id+`"}`, 200)["cwd"] != cwd {
		t.Fatal("deleting the webhook lost the delivery project")
	}
	f.account(`{"action":"conversations","id":"`+id+`"}`, 200)
	assertHookCall(t, one, "conversation.list", cwd)
	f.account(`{"action":"forward","id":"`+id+`","message":"review"}`, 200)
	assertHookCall(t, one, "conversation.create", cwd)
}

func TestWebhookProjectUpgradeKeepsOldAndExplicitValues(t *testing.T) {
	f := setupWebhookFixture(t)
	// Shadow the real table with the columns needed to exercise an earlier installation.
	const old = "CREATE TEMP TABLE webhook_messages (id int); INSERT INTO webhook_messages VALUES (1)"
	if err := f.db.Exec(old).Error; err != nil {
		t.Fatal(err)
	}
	sql, err := os.ReadFile("../../sql/20261229-webhook-message-project.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{string(sql), "INSERT INTO webhook_messages VALUES (2,'/repo')", string(sql)} {
		if err := f.db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	var dirs []string
	if err := f.db.Table("webhook_messages").Order("id").Pluck("cwd", &dirs).Error; err != nil ||
		len(dirs) != 2 || dirs[0] != "" || dirs[1] != "/repo" {
		t.Fatal("project upgrade changed message routing", dirs, err)
	}
}
