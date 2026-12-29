package clientupdates

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
)

const changeChannel = "remoteai:client-updates:v1"

// Cross-instance invalidations contain only identifiers. Recipients always
// reload their own authorized views. Never publish a frame or credential.
type event struct {
	Source string   `json:"source"`
	Owner  string   `json:"owner"`
	Topics []string `json:"topics"`
	Resync bool     `json:"resync,omitempty"`
}

func (h *Hub) AfterWrite(c *gin.Context) {
	c.Next()
	switch c.Request.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return
	}
	if c.Writer.Status() < 200 || c.Writer.Status() >= 300 || platform.User(c) == nil {
		return
	}
	owner, path := platform.User(c).ID, c.FullPath()
	switch path {
	case "/admin/api/announcement":
		h.publish("", "announcement")
	case "/admin/api/notifications", "/admin/api/notifications/:id":
		h.publish("", "notifications")
	case "/admin/api/faqs", "/admin/api/faqs/:id":
		h.publish("", "faqs")
	case "/admin/api/currency":
		h.publish("", "currency-rates")
	case "/admin/api/token-cost-presets":
		h.publish("", "token-cost-presets")
	case "/admin/api/chat-settings":
		h.publish("", "title-settings")
	case "/admin/api/chat-settings/turn-relay", "/admin/api/chat-settings/turn-relay/retry":
		h.publish("", "admin-turn-quota")
	case "/admin/api/chat-traffic/users/:id/limit":
		h.publish("", "admin-traffic", "admin-traffic-user")
	case "/admin/api/official-accounts/oauth/:sessionId/poll":
		h.publish(owner, "admin-official-oauth")
	case "/admin/api/update-sharing":
		h.publish("", "update-sharing")
	case "/admin/api/users/:id":
		h.publish(c.Param("id"), "profile")
	case "/admin/api/roles/:code", "/admin/api/permissions/:code":
		h.publish("", "profile")
	case "/sync/aggregates":
		h.publish(owner, "providers")
	case "/devices/:deviceId/screen-power":
		h.publish(owner, "screen-power")
	case "/sync/accounts/oauth/embedded/:sessionId/complete", "/sync/accounts/oauth/:sessionId/poll":
		h.publish(owner, "oauth")
	case "/official-usage/v2/records":
		h.publish(owner, "official-usage", "usage-quotas")
	case "/sync/mind-map":
		h.publish(owner, "mind-maps")
	case "/api/mailbox/settings", "/api/mailbox/accounts", "/api/mailbox/accounts/:id",
		"/api/mailbox/accounts/:id/messages/:uid/read", "/api/mailbox/accounts/:id/read-all",
		"/api/mailbox/accounts/:id/send", "/api/mailbox/oauth/finish":
		h.publish(owner, "mailbox")
	default:
		if path == "/sync/ssh-profiles/:id" || path == "/sync/ssh-profiles/import" {
			h.publish(owner, "ssh-profiles")
			return
		}
		if resource, ok := strings.CutPrefix(path, "/api/v1/"); ok {
			name, _, _ := strings.Cut(resource, "/")
			if slices.Contains(directories[:4], name) {
				h.publish(owner, name)
			}
		}
	}
}

func (h *Hub) publish(owner string, topics ...string) {
	if h.ctx.Err() != nil {
		return
	}
	change := event{Source: h.instance, Owner: owner, Topics: topics}
	h.apply(change)
	if h.broker == nil {
		return
	}
	select {
	case h.publishQueue <- change:
	default:
		// Backpressure must not block an HTTP writer. One resynchronization
		// recovers both the dropped event and any earlier coalesced writes.
		h.overflow.Store(true)
	}
}

func (h *Hub) apply(e event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.Resync || e.Owner == "" && (slices.Contains(e.Topics, "profile") || slices.ContainsFunc(e.Topics, adminTopic)) {
		for _, list := range h.feeds {
			notify(list, e)
		}
		return
	}
	notify(h.feeds[e.Owner], e)
}

func notify(list map[feedKey]*feed, e event) {
	for key, f := range list {
		if key.name == "directories" {
			names := e.Topics
			if e.Resync {
				names = directories
			}
			changed := false
			for sub := range f.members {
				sub.mark(names)
				changed = changed || len(sub.dirty) > 0
			}
			if changed {
				f.signal()
			}
		} else if e.Resync || slices.Contains(e.Topics, key.name) {
			f.cachedAt = time.Time{}
			f.signal()
		}
	}
}

func (h *Hub) startBroker() {
	sub := h.broker.Subscribe(h.ctx, changeChannel)
	h.workers.Go(func() {
		defer sub.Close()
		changes := sub.ChannelWithSubscriptions()
		for {
			select {
			case <-h.ctx.Done():
				return
			case item, ok := <-changes:
				if !ok {
					return
				}
				switch message := item.(type) {
				case *redis.Subscription:
					// Include writes missed while the pub/sub connection was down.
					h.apply(event{Resync: true})
				case *redis.Message:
					var e event
					if len(message.Payload) <= 2048 && json.Unmarshal([]byte(message.Payload), &e) == nil && e.Source != h.instance {
						h.apply(e)
					}
				}
			}
		}
	})
	h.workers.Go(h.publishLoop)
}

func (h *Hub) publishLoop() {
	for {
		select {
		case <-h.ctx.Done():
			return
		case e := <-h.publishQueue:
			if h.overflow.Swap(false) {
				e = event{Source: h.instance, Resync: true}
			}
			for h.ctx.Err() == nil {
				data, _ := json.Marshal(e)
				ctx, cancel := context.WithTimeout(h.ctx, 2*time.Second)
				err := h.flushRevocations(ctx)
				if err == nil {
					err = h.broker.Publish(ctx, changeChannel, data).Err()
				}
				cancel()
				if err == nil {
					break
				}
				if !e.Resync {
					slog.Warn("client update notifications temporarily unavailable")
				}
				e = event{Source: h.instance, Resync: true}
				select {
				case <-h.ctx.Done():
					return
				case <-time.After(3 * time.Second):
				}
			}
		}
	}
}
