//go:build integration

package devices

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
)

// Two copies of the control service share Redis, but their active connections are independent.
func TestWebhookNotificationsReachPCsOnOtherInstances(t *testing.T) {
	addr := os.Getenv("WEBHOOK_TEST_REDIS")
	if addr == "" {
		t.Skip("set WEBHOOK_TEST_REDIS to an isolated Redis server")
	}
	owner := uuid.NewString()
	start := func() (*ControlGateway, *peer, string) {
		client := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("WEBHOOK_TEST_REDIS_PASSWORD")})
		t.Cleanup(func() { client.Close() })
		gateway := newControlGateway(&Service{&platform.Dependencies{Redis: client}})
		pc, device := queuedPeer(), uuid.NewString()
		gateway.sockets[owner+":"+device] = pc
		gateway.sessions[pc] = controlSession{kind: "device", owner: owner, device: device,
			webhooks: true, accountHooks: true, accountAuthSync: true}
		t.Cleanup(gateway.startAccountEvents())
		return gateway, pc, device
	}
	origin, one, device := start()
	other, two, second := start()
	for _, pc := range []*peer{one, two} {
		if len(pc.queue) != 0 {
			t.Fatal("unexpected startup message")
		}
	}
	origin.notifyHooks(owner, device)
	checkClusterEvent(t, one, "webhook-message", device)
	checkClusterEvent(t, two, "webhook-message", second)
	other.notifyHooks(owner, "")
	checkClusterEvent(t, one, "webhook-changed", device)
	checkClusterEvent(t, two, "webhook-changed", second)
	origin.notifyHookTarget(controlSession{}, origin.sessions[one], one)
	checkClusterEvent(t, two, "webhook-changed", second)
	// The existing account credential channel still works and acts as a barrier for both subscriptions.
	origin.service.deps.AccountAuthChanged(owner, []string{"id"})
	checkClusterEvent(t, one, "account-auth-updated", "")
	checkClusterEvent(t, two, "account-auth-updated", "")
}

func checkClusterEvent(t *testing.T, pc *peer, kind, device string) {
	t.Helper()
	select {
	case raw := <-pc.queue:
		var event struct{ Type, DeviceID string }
		if json.Unmarshal(raw.bytes, &event) != nil || event.Type != kind || event.DeviceID != device {
			t.Fatalf("expected %s for %s, got %s", kind, device, raw.bytes)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("missing %s", kind)
	}
}
