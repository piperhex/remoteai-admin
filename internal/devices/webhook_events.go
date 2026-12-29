package devices

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"
)

const hookEventTopic = "remoteai:webhook-changed"

// Fan out invalidations only. Keys, paths, conversations and inbox data never travel over pub/sub.
type hookEvent struct {
	Origin      string `json:"origin"`
	Owner       string `json:"owner"`
	DeliveredTo string `json:"deliveredTo,omitempty"`
}

func (g *ControlGateway) notifyHooks(owner, deliveredTo string) {
	g.notifyHooksExcept(owner, deliveredTo, nil)
}

// Compare the published socket's capabilities, even when the old transport
// has closed but its deferred disconnect has not removed the socket yet.
func (g *ControlGateway) notifyHookTarget(before, after controlSession, source *peer) {
	if before.webhooks == after.webhooks && (!after.webhooks || before.accountHooks == after.accountHooks) {
		return
	}
	// Do not bounce a target change back to the socket that registered it.
	g.notifyHooksExcept(after.owner, "", source)
}

func (g *ControlGateway) notifyHooksExcept(owner, deliveredTo string, source *peer) {
	g.deliverHookEvent(owner, deliveredTo, source)
	broker := g.service.deps.Redis
	if broker == nil {
		return
	}
	// A caller disconnecting must not suppress other PCs' alerts.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	payload, err := json.Marshal(hookEvent{g.webhookOrigin, owner, deliveredTo})
	if err == nil {
		err = broker.Publish(ctx, hookEventTopic, payload).Err()
	}
	if err != nil {
		slog.Warn("webhook notification unavailable on other instances", "error", err)
	}
}

func (g *ControlGateway) receiveHookEvent(payload string) {
	var event hookEvent
	if len(payload) > 512 || json.Unmarshal([]byte(payload), &event) != nil ||
		event.Origin == g.webhookOrigin || event.Origin == "" || event.Owner == "" ||
		event.DeliveredTo != "" && !deviceIDPattern.MatchString(event.DeliveredTo) {
		return
	}
	g.deliverHookEvent(event.Owner, event.DeliveredTo, nil)
}
