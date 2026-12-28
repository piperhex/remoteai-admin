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
	g.deliverHookEvent(owner, deliveredTo)
	broker := g.service.deps.Redis
	if broker == nil {
		return
	}
	// The database write has committed. A caller disconnecting must not suppress other PCs' alerts.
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
	g.deliverHookEvent(event.Owner, event.DeliveredTo)
}
