//go:build integration

package devices

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestWebhookAccountForwardToSelectedComputerAndProject(t *testing.T) {
	f := setupWebhookFixture(t)
	one := f.relay(f.computer(f.owner, f.device))
	two := f.relay(f.computer(f.owner, f.second))
	fixed := f.account(`{"action":"create","name":"Dot","deviceId":"`+f.device+`","cwd":"/repo"}`, 201)
	assertHookCall(t, one, "project.check", "/repo")
	path, key := "/api/v1/webhooks/"+fixed["id"].(string), fixed["key"].(string)
	const message = `{"requestId":"one","message":"incoming","title":"Review","cwd":"/repo"}`
	id := f.call(path, key, message, 200)["messageId"].(string)
	target := `"id":"` + id + `","deviceId":"` + f.second + `","cwd":"/other"`
	list := f.account(`{"action":"targetConversations",`+target+`,"search":"Review","cursor":"next"}`, 200)
	if list["deviceId"] != f.second || list["cwd"] != "/other" || len(list["conversations"].([]any)) != 1 {
		t.Fatal("missing conversation scope")
	}
	if cmd := <-two; cmd.Action != "conversation.list" || cmd.Cwd != "/other" ||
		cmd.Search != "Review" || cmd.Cursor != "next" {
		t.Fatal("lost project, search or pagination")
	}
	create := `{"action":"forwardTo",` + target + `,"message":"edited"}`
	receipt := f.account(create, 200)
	if receipt["deviceId"] != f.second || receipt["threadId"] != "thread" {
		t.Fatal("wrong receipt", receipt)
	}
	if cmd := <-two; cmd.Action != "conversation.create" || cmd.RequestID != "inbox-"+id ||
		cmd.Message != "edited" || cmd.Title != "Review" || cmd.Cwd != "/other" {
		t.Fatal("wrong create", cmd)
	}
	snapshot := f.account("", 200)
	hook := snapshot["hooks"].([]any)[0].(map[string]any)
	if snapshot["forwardTargets"] != true || hook["deviceId"] != f.device || hook["defaultCwd"] != "/repo" {
		t.Fatal("changed the hook while forwarding")
	}
	for _, entry := range []map[string]any{snapshot["messages"].([]any)[0].(map[string]any),
		f.account(`{"action":"open","id":"`+id+`"}`, 200)} {
		if entry["deviceId"] != f.second || entry["threadId"] != "thread" || entry["cwd"] != nil ||
			entry["handled"] != true || entry["message"] != "incoming" {
			t.Fatal("opening the receipt would navigate to the wrong computer", entry)
		}
	}
	duplicate := f.call(path, key, message, 200)
	if duplicate["messageId"] != id || duplicate["deviceId"] != f.device || duplicate["cwd"] != "/repo" {
		t.Fatal("the external receipt must still refer to the original delivery")
	}
	f.call(path, key, `{"message":"review","deviceId":"`+f.second+`"}`, 400)
	f.account(create, 409)
	f.account(`{"action":"forward","id":"`+id+`","message":"edited"}`, 409)
	if len(one) != 0 || len(two) != 0 {
		t.Fatal("duplicate handoff")
	}
}

func TestWebhookForwardAppendAndClearDefault(t *testing.T) {
	f := setupWebhookFixture(t)
	one := f.relay(f.computer(f.owner, f.device))
	two := f.relay(f.computer(f.owner, f.second))
	hook := f.account(`{"action":"create","name":"Dot","deviceId":"`+f.device+`","cwd":"/repo"}`, 201)
	assertHookCall(t, one, "project.check", "/repo")
	path, key := "/api/v1/webhooks/"+hook["id"].(string), hook["key"].(string)
	for _, tc := range []struct {
		device, cwd string
		calls       <-chan hookCall
	}{
		{f.second, "/other", two}, {f.device, "", one},
	} {
		id := f.call(path, key, `{"title":"Original","message":"hello"}`, 200)["messageId"].(string)
		scope := `"id":"` + id + `","deviceId":"` + tc.device + `","cwd":"` + tc.cwd + `"`
		f.account(`{"action":"targetConversations",`+scope+`}`, 200)
		assertHookCall(t, tc.calls, "conversation.list", tc.cwd)
		f.account(`{"action":"forwardTo",`+scope+`,"threadId":"thread","message":"edited"}`, 200)
		if cmd := <-tc.calls; cmd.Action != "conversation.append" || cmd.ThreadID != "thread" ||
			cmd.Cwd != tc.cwd || cmd.Message != "edited" || cmd.Title != "" || cmd.RequestID != "inbox-"+id {
			t.Fatal("wrong append", cmd)
		}
	}
	id := f.call(path, key, `{"message":"hello"}`, 200)["messageId"].(string)
	f.account(`{"action":"forwardTo","id":"`+id+`","deviceId":"`+f.device+`","cwd":"","message":"new"}`, 200)
	assertHookCall(t, one, "conversation.create", "")
}

func TestWebhookForwardScopeOnlyForOwner(t *testing.T) {
	f := setupWebhookFixture(t)
	_, path, key := f.unbound()
	id := f.call(path, key, `{"deviceId":"`+f.device+`","message":"new"}`, 200)["messageId"].(string)
	other := uuid.NewString()
	insert := `INSERT INTO users(id,email,"passwordHash") VALUES(?,?,?)`
	if err := f.db.Exec(insert, other, other+"@example.test", "fake").Error; err != nil {
		t.Fatal(err)
	}
	foreign := f.insertComputer(other, "windows")
	phone := f.insertComputer(f.owner, "Android")
	for _, action := range []string{"targetConversations", "forwardTo"} {
		body := `{"action":"` + action + `","id":"` + id + `","deviceId":"` + f.second + `","cwd":"/repo"`
		if action == "forwardTo" {
			body += `,"message":"go"`
		}
		body += "}"
		f.call(AccountHooksPath, key, body, 401)
		f.call(path, key, body, 400)
		f.settings(f.device, body, 400)
		f.account(strings.Replace(body, f.second, "bad", 1), 400)
		f.account(strings.Replace(body, `,"cwd":"/repo"`, "", 1), 400)
		f.account(strings.Replace(body, `"/repo"`, "null", 1), 400)
		f.account(strings.Replace(body, f.second, phone, 1), 404)
		f.account(strings.Replace(body, f.second, foreign, 1), 404)
		f.principal = other
		f.account(strings.Replace(body, f.second, foreign, 1), 404)
		f.principal = f.owner
	}
	f.account(`{"action":"forward","id":"`+id+`","deviceId":"`+f.second+`","message":"go"}`, 400)
	f.account(`{"action":"conversations","id":"`+id+`","deviceId":"`+f.second+`"}`, 400)
}

func TestWebhookForwardLocksOnlyUncertainOrActiveRequests(t *testing.T) {
	f := setupWebhookFixture(t)
	_, path, key := f.unbound()
	id := f.call(path, key, `{"deviceId":"`+f.device+`","message":"review"}`, 200)["messageId"].(string)
	forward := func(device, thread string) string {
		return `{"action":"forwardTo","id":"` + id + `","deviceId":"` + device +
			`","cwd":"/repo","threadId":"` + thread + `","message":"checked"}`
	}
	open := `{"action":"open","id":"` + id + `"}`
	f.account(forward(f.device, "thread"), 503)
	one := f.relay(f.computer(f.owner, f.device))
	two := f.relay(f.computer(f.owner, f.second))
	if f.account(forward(f.second, "wrong"), 409)["error"] != "project_mismatch" {
		t.Fatal("project mismatch should allow corrections")
	}
	assertHookCall(t, two, "conversation.append", "/repo")
	if f.account(open, 200)["forwardDeviceId"] != nil {
		t.Fatal("definite rejection locked the computer")
	}
	reserve := `UPDATE webhook_messages SET forward_device_id = ?, forward_started_at = now() WHERE id = ?`
	if err := f.db.Exec(reserve, f.second, id).Error; err != nil {
		t.Fatal(err)
	}
	f.account(forward(f.device, "thread"), 409)
	f.account(forward(f.second, "thread"), 409)
	if len(one) != 0 || len(two) != 0 {
		t.Fatal("in-flight request was repeated")
	}
	expire := `UPDATE webhook_messages SET forward_started_at = now() - interval '2 minutes' WHERE id = ?`
	if err := f.db.Exec(expire, id).Error; err != nil {
		t.Fatal(err)
	}
	if f.account(forward(f.second, "mismatched-receipt"), 409)["error"] != "unknown_outcome" {
		t.Fatal("untrusted acknowledgement accepted")
	}
	assertHookCall(t, two, "conversation.append", "/repo")
	row := f.account(open, 200)
	if row["forwardDeviceId"] != f.second || row["handled"] != false || row["threadId"] != nil {
		t.Fatal("missing acknowledgement lost its execution target")
	}
	f.account(forward(f.device, "thread"), 409)
	f.account(forward(f.second, "thread"), 200)
	assertHookCall(t, two, "conversation.append", "/repo")
}

type pendingForward struct {
	Type, CommandID string
	Request         hookCall
}

func (f *webhookFixture) startForward(pc *peer, forward string) (pendingForward, <-chan *httptest.ResponseRecorder) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, AccountHooksPath, strings.NewReader(forward))
	req.Header.Set("Authorization", "Bearer account")
	req.Header.Set("Content-Type", "application/json")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		done <- w
	}()
	var cmd pendingForward
	select {
	case frame := <-pc.queue:
		if json.Unmarshal(frame.bytes, &cmd) != nil || cmd.Type != "webhook-call" {
			f.t.Fatal("expected the first client to reach the selected PC")
		}
	case <-time.After(5 * time.Second):
		f.t.Fatal("no command")
	}
	return cmd, done
}

func TestWebhookForwardConcurrentClientsAndUnrecognizedReply(t *testing.T) {
	f := setupWebhookFixture(t)
	_, path, key := f.unbound()
	id := f.call(path, key, `{"deviceId":"`+f.device+`","message":"incoming"}`, 200)["messageId"].(string)
	one := f.relay(f.computer(f.owner, f.device))
	two := f.computer(f.owner, f.second)
	forward := `{"action":"forwardTo","id":"` + id + `","deviceId":"` + f.second + `","cwd":"","message":"go"}`
	other := strings.Replace(forward, f.second, f.device, 1)
	cmd, done := f.startForward(two, forward)
	f.account(other, 409)
	f.account(forward, 409)
	err := f.gateway.receive(two, platform.JSON{"type": "switch-result", "commandId": cmd.CommandID,
		"success": true, "data": map[string]any{"error": "unrecognized_reply"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := <-done
	var answer platform.JSON
	if w.Code != 409 || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer["error"] != "unknown_outcome" {
		t.Fatal("an unrecognized reply must never be treated as a definite rejection", w.Code)
	}
	f.account(other, 409)
	if len(one) != 0 {
		t.Fatal("a second PC received the same inbox message")
	}
}

func TestWebhookForwardUpgradePreservesExistingReceipts(t *testing.T) {
	f := setupWebhookFixture(t)
	hook := f.settings(f.device, `{"action":"create","name":"Dot"}`, 201)
	path := "/api/v1/webhooks/" + hook["id"].(string)
	key := hook["key"].(string)
	const body = `{"requestId":"existing","message":"review"}`
	id := f.call(path, key, body, 200)["messageId"].(string)
	// Old confirmed messages have no forwarding metadata.
	mark := `UPDATE webhook_messages SET thread_id = 'existing', handled = true WHERE id = ?`
	if err := f.db.Exec(mark, id).Error; err != nil {
		t.Fatal(err)
	}
	sql, err := os.ReadFile("../../sql/20261228-webhook-forwarding.sql")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.db.Exec(string(sql)).Error; err != nil {
			t.Fatal(err)
		}
	}
	entry := f.settings(f.device, `{"action":"open","id":"`+id+`"}`, 200)
	if entry["deviceId"] != f.device || entry["threadId"] != "existing" || entry["forwardDeviceId"] != nil {
		t.Fatal("legacy receipt changed", entry)
	}
	if f.call(path, key, body, 200)["messageId"] != id {
		t.Fatal("legacy request deduplication changed")
	}
	f.account(`{"action":"forwardTo","id":"`+id+`","deviceId":"`+f.second+`","cwd":"","message":"new"}`, 409)
}
