//go:build integration

package devices

import (
	"testing"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestWebhookAppendRequiresPermissionAwareHost(t *testing.T) {
	f := setupWebhookFixture(t)
	hook := f.settings(f.device, `{"action":"create","name":"Review"}`, 201)
	path, key := "/api/v1/webhooks/"+hook["id"].(string), hook["key"].(string)
	id := f.call(path, key, `{"message":"review"}`, 200)["messageId"].(string)
	const appendBody = `{"action":"conversation.append","threadId":"thread","requestId":"next","message":"go"}`
	forward := `{"action":"forward","id":"` + id + `","threadId":"thread","message":"review"}`
	forwardTo := `{"action":"forwardTo","id":"` + id + `","deviceId":"` + f.device +
		`","threadId":"thread","cwd":"","message":"review"}`

	legacy := f.computer(f.owner, f.device)
	session := f.gateway.sessions[legacy]
	session.appendAccess = acceptsHookAppendAccess(platform.JSON{
		"capabilities": []any{webhookCapability, accountHookCapability},
	})
	f.gateway.sessions[legacy] = session
	old := f.relay(legacy)
	for _, reply := range []platform.JSON{
		f.call(path, key, appendBody, 503),
		f.settings(f.device, forward, 503),
		f.account(forwardTo, 503),
	} {
		if reply["error"] != "computer_unavailable" {
			t.Fatal("unsupported host should reject before dispatch", reply)
		}
	}
	f.call(path, key, `{"action":"conversation.create","requestId":"new","message":"go"}`, 200)
	f.call(path, key, `{"action":"conversation.read","threadId":"thread"}`, 200)
	assertHookCall(t, old, "conversation.create", "")
	assertHookCall(t, old, "conversation.read", "")

	// Retry the same requests after the destination reconnects with permission support.
	current := f.relay(f.computer(f.owner, f.device))
	f.call(path, key, appendBody, 200)
	f.settings(f.device, forward, 200)
	assertHookCall(t, current, "conversation.append", "")
	assertHookCall(t, current, "conversation.append", "")
	if len(old) != 0 || len(current) != 0 {
		t.Fatal("duplicate command dispatched")
	}
}

func TestWebhookAppendAccessNegotiatedOnAuthenticatedSocket(t *testing.T) {
	f := setupWebhookFixture(t)
	f.connectWebhooks()(f.device)
	f.gateway.mu.Lock()
	defer f.gateway.mu.Unlock()
	client := f.gateway.sockets[f.owner+":"+f.device]
	if !f.gateway.sessions[client].appendAccess {
		t.Fatal("interactive host did not negotiate append access")
	}
}
