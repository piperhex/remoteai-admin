//go:build integration

package devices

import (
	"testing"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

// Deliberately omit all routing and receipt fields, as a pre-056 writer did.
func (f *webhookFixture) legacyMessage(hook deviceHook) string {
	f.t.Helper()
	if err := touchHook(f.db, &hook); err != nil {
		f.t.Fatal(err)
	}
	id := uuid.NewString()
	const insert = `INSERT INTO webhook_messages (id, owner_id, device_id, hook_id, source, request_id, title, message)
		VALUES (?, ?, ?, ?, 'review', ?, '', 'review')`
	if err := f.db.Exec(insert, id, f.owner, f.device, hook.ID, id).Error; err != nil {
		f.t.Fatal(err)
	}
	return id
}

func forwardOn(id, computer, thread string) string {
	return `{"action":"forwardTo","id":"` + id + `","deviceId":"` + computer +
		`","cwd":"","message":"review","threadId":"` + thread + `"}`
}

func TestWebhookLegacyForwardRecoversOnDeliveryPC(t *testing.T) {
	for _, call := range []hookCall{
		{Action: "conversation.create", Message: "review"},
		{Action: "conversation.append", Message: "review", ThreadID: "thread"},
	} {
		t.Run(call.Action, func(t *testing.T) {
			f := setupLegacyWebhooks(t)
			hook, key := f.legacyHook()
			id := f.legacyMessage(hook)
			call.RequestID = "inbox-" + id
			one, two := f.relay(f.computer(f.owner, f.device)), f.relay(f.computer(f.owner, f.second))
			f.loseWebhookReceipt(call)
			if len(one) != 1 || <-one != call {
				t.Fatal("wrong legacy forward")
			}
			f.upgradeWebhooks(targetsUpgrade, forwardUpgrade, projectUpgrade, historyUpgrade, historyUpgrade)
			other := forwardOn(id, f.second, call.ThreadID)
			if f.account(other, 409)["error"] != "request_conflict" {
				t.Fatal("a lost acknowledgement did not pin the delivery computer")
			}
			open := `{"action":"open","id":"` + id + `"}`
			if row := f.account(open, 200); row["forwardDeviceId"] != f.device || row["threadId"] != nil {
				t.Fatal("wrong recovery destination", row)
			}
			body := `{"action":"forward","message":"review","id":"` + id + `","threadId":"` + call.ThreadID + `"}`
			if f.settings(f.device, body, 200)["threadId"] != "thread" || len(one) != 1 || <-one != call {
				t.Fatal("legacy recovery changed the PC request")
			}
			f.account(other, 409)
			message := `{"requestId":"` + id + `","message":"review"}`
			if f.call("/api/v1/webhooks/"+hook.ID, key, message, 200)["messageId"] != id || len(two) != 0 {
				t.Fatal("external delivery was duplicated or a second PC received the command")
			}
		})
	}
}

func TestWebhookLegacyForwardConcurrentRecovery(t *testing.T) {
	f := setupLegacyWebhooks(t)
	hook, _ := f.legacyHook()
	id := f.legacyMessage(hook)
	f.upgradeWebhooks(targetsUpgrade, forwardUpgrade, projectUpgrade, historyUpgrade)
	one := f.computer(f.owner, f.device)
	two := f.relay(f.computer(f.owner, f.second))
	other := forwardOn(id, f.second, "")
	cmd, done := f.startForward(one, `{"action":"forward","message":"review","id":"`+id+`"}`)
	f.account(other, 409)
	f.account(forwardOn(id, f.device, ""), 409)
	if cmd.Request.RequestID != "inbox-"+id || len(one.queue)+len(two) != 0 {
		t.Fatal("a second client issued a second forward")
	}
	err := f.gateway.receive(one, platform.JSON{"type": "switch-result", "commandId": cmd.CommandID,
		"success": true, "data": map[string]any{"status": "sent", "threadId": "thread"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := <-done; w.Code != 200 {
		t.Fatal("delivery computer could not complete the recovery", w.Code)
	}
	f.account(other, 409)
	if len(two) != 0 {
		t.Fatal("completed forward reached the wrong PC")
	}
}

func TestWebhookLegacyForwardLateWriterCannotReleaseOriginalPC(t *testing.T) {
	f := setupLegacyWebhooks(t)
	hook, _ := f.legacyHook()
	f.upgradeWebhooks(targetsUpgrade, forwardUpgrade, projectUpgrade, historyUpgrade)
	id := f.legacyMessage(hook)
	two := f.relay(f.computer(f.owner, f.second))
	other := forwardOn(id, f.second, "")
	f.account(other, 409)
	// A definite rejection now does not disprove an earlier unrecorded send.
	f.account(forwardOn(id, f.device, ""), 503)
	if f.account(`{"action":"open","id":"`+id+`"}`, 200)["forwardDeviceId"] != f.device {
		t.Fatal("a later rejection released the historical target")
	}
	f.account(other, 409)
	one := f.relay(f.computer(f.owner, f.device))
	f.account(forwardOn(id, f.device, ""), 200)
	if len(one) != 1 || (<-one).RequestID != "inbox-"+id || len(two) != 0 {
		t.Fatal("late legacy write was treated as a new delivery")
	}
}

func TestWebhookLegacyForwardPreservesConfirmedClaimedAndNewMessages(t *testing.T) {
	f := setupLegacyWebhooks(t)
	hook, key := f.legacyHook()
	confirmed, claimed := f.legacyMessage(hook), f.legacyMessage(hook)
	const receipt = "UPDATE webhook_messages SET thread_id = 'thread', handled = true WHERE id = ?"
	if err := f.db.Exec(receipt, confirmed).Error; err != nil {
		t.Fatal(err)
	}
	f.upgradeWebhooks(targetsUpgrade, forwardUpgrade, projectUpgrade)
	const reserve = "UPDATE webhook_messages SET forward_device_id = ?, forward_started_at = now() WHERE id = ?"
	if err := f.db.Exec(reserve, f.second, claimed).Error; err != nil {
		t.Fatal(err)
	}
	f.upgradeWebhooks(historyUpgrade)
	fresh := f.call("/api/v1/webhooks/"+hook.ID, key, `{"message":"review"}`, 200)["messageId"].(string)
	f.upgradeWebhooks(forwardUpgrade, historyUpgrade)
	one, two := f.relay(f.computer(f.owner, f.device)), f.relay(f.computer(f.owner, f.second))
	row := f.account(`{"action":"open","id":"`+confirmed+`"}`, 200)
	if row["deviceId"] != f.device || row["forwardDeviceId"] != nil ||
		row["threadId"] != "thread" || row["handled"] != true {
		t.Fatal("confirmed legacy receipt changed", row)
	}
	f.account(forwardOn(confirmed, f.second, ""), 409)
	retry := `{"action":"forward","id":"` + confirmed + `","message":"review"}`
	if f.settings(f.device, retry, 200)["threadId"] != "thread" ||
		len(one) != 1 || (<-one).RequestID != "inbox-"+confirmed {
		t.Fatal("a legacy client could not recover a confirmed receipt")
	}
	f.account(forwardOn(claimed, f.device, ""), 409)
	f.account(forwardOn(claimed, f.second, ""), 409)
	const expire = "UPDATE webhook_messages SET forward_started_at = now() - interval '2 minutes' WHERE id = ?"
	if err := f.db.Exec(expire, claimed).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{claimed, fresh} {
		f.account(forwardOn(id, f.second, ""), 200)
		if len(two) != 1 || (<-two).RequestID != "inbox-"+id {
			t.Fatal("a previous claim was overwritten or a new delivery was pinned")
		}
	}
	if len(one)+len(two) != 0 {
		t.Fatal("unexpected PC command")
	}
}
