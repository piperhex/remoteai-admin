package devices

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

// Only authenticated hooks allocate counters. Replace the map once a minute.
type webhookLimits struct {
	mu     sync.Mutex
	minute int64
	used   map[string]int
}

func (l *webhookLimits) allow(id string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	minute := now.Unix() / 60
	if l.used == nil || l.minute != minute {
		l.used = map[string]int{}
		l.minute = minute
	}
	if l.used[id] >= 60 {
		return false
	}
	l.used[id]++
	return true
}

func acceptsWebhooks(client *peer, message platform.JSON) bool {
	return !client.serviceHost.Load() && slices.Contains(normalizeCapabilities(message["capabilities"]), webhookCapability)
}

func (g *ControlGateway) hookConnected(owner, id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.sockets[owner+":"+id]
	return p != nil && !p.closed.Load() && g.sessions[p].webhooks
}

// Send only a wake-up. The authenticated inbox remains authoritative after reconnects.
func (g *ControlGateway) notifyHook(hook *deviceHook) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.sockets[hook.OwnerID+":"+hook.DeviceID]
	if p != nil && !p.closed.Load() && g.sessions[p].webhooks {
		p.send(platform.JSON{"type": "webhook-message", "deviceId": hook.DeviceID}, nil)
	}
}

func touchHook(tx *gorm.DB, hook *deviceHook) error {
	result := tx.Model(&deviceHook{}).Where("id = ? AND enabled AND secret_hash = ?", hook.ID, hook.SecretHash).
		Update("last_used_at", time.Now().UTC())
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errHookRevoked
	}
	return nil
}

func storeHookMessage(tx *gorm.DB, hook *deviceHook, entry *inboxEntry) (bool, error) {
	if err := lockHookDevice(tx, hook.OwnerID, hook.DeviceID); err != nil {
		return false, err
	}
	if err := touchHook(tx, hook); err != nil {
		return false, err
	}
	var previous inboxEntry
	found := tx.Where("hook_id = ? AND request_id = ?", hook.ID, entry.RequestID).Limit(1).Find(&previous)
	if found.Error != nil {
		return false, found.Error
	}
	if found.RowsAffected != 0 {
		if previous.Message != entry.Message || previous.Title != entry.Title {
			return false, errHookConflict
		}
		entry.ID = previous.ID
		return false, nil
	}
	var count int64
	if err := tx.Model(&inboxEntry{}).Where("owner_id = ? AND device_id = ?", hook.OwnerID, hook.DeviceID).
		Count(&count).Error; err != nil {
		return false, err
	}
	if count >= maxInbox {
		return false, errHookLimit
	}
	return true, tx.Create(entry).Error
}

func (g *ControlGateway) deliverHook(c *gin.Context, hook *deviceHook, call hookCall) {
	entry := inboxEntry{ID: uuid.NewString(), HookID: hook.ID, DeviceID: hook.DeviceID, OwnerID: hook.OwnerID,
		RequestID: call.RequestID, Source: hook.Name, Title: call.Title, Message: call.Message}
	var created bool
	err := g.service.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var err error
		created, err = storeHookMessage(tx, hook, &entry)
		return err
	})
	if err != nil {
		hookWriteError(c, err)
		return
	}
	if created {
		g.notifyHook(hook)
	}
	c.JSON(200, gin.H{"status": "received", "messageId": entry.ID, "requestId": entry.RequestID})
}

func (g *ControlGateway) dispatchHook(c *gin.Context, hook *deviceHook, call hookCall) {
	if err := touchHook(g.service.deps.DB.WithContext(c.Request.Context()), hook); err != nil {
		hookWriteError(c, err)
		return
	}
	requestID := call.RequestID
	if requestID != "" {
		call.RequestID = "hook-" + hook.ID + "-" + requestID
	}
	data := g.hookCommand(c, commandTarget{owner: hook.OwnerID, id: hook.DeviceID}, call)
	if data == nil {
		return
	}
	if requestID != "" {
		data["requestId"] = requestID
	}
	c.JSON(200, data)
}

func (g *ControlGateway) forwardHook(c *gin.Context, entry inboxEntry, input hookSettings) {
	// A retry of an uncertain handoff always reuses the same durable PC request.
	call := hookCall{Action: "conversation.create", RequestID: "inbox-" + entry.ID, Message: input.Message, Cwd: input.Cwd}
	if input.ThreadID == "" {
		call.Title = entry.Title
	} else {
		call.Action = "conversation.append"
		call.ThreadID = input.ThreadID
	}
	if !call.valid() {
		hookFailure(c, 400, "invalid_request")
		return
	}
	data := g.ownerHookCommand(c, call)
	if data == nil {
		return
	}
	thread, _ := data["threadId"].(string)
	if (data["status"] != "sent" && data["status"] != "steered") || !hookIdentifier.MatchString(thread) ||
		(input.ThreadID != "" && input.ThreadID != thread) {
		hookFailure(c, 409, "unknown_outcome")
		return
	}
	result := g.scopedHooks(c).Model(&inboxEntry{}).Where("id = ?", entry.ID).
		Updates(map[string]any{"thread_id": thread, "handled": true})
	if result.Error != nil || result.RowsAffected != 1 {
		// The PC has accepted the message. A record-keeping failure is not a failed send.
		hookFailure(c, 409, "unknown_outcome")
		return
	}
	c.JSON(200, data)
}

func (g *ControlGateway) ownerHookCommand(c *gin.Context, call hookCall) platform.JSON {
	target := commandTarget{owner: platform.User(c).ID, id: c.Param("deviceId")}
	return g.hookCommand(c, target, call)
}

func (g *ControlGateway) hookCommand(c *gin.Context, target commandTarget, call hookCall) platform.JSON {
	target.interactive, target.webhooks, target.readOnly = true, true, true
	data, err := g.requestCommand(c.Request.Context(), target, platform.JSON{"type": "webhook-call", "request": call})
	if errors.Is(err, errInteractiveHostRequired) {
		hookFailure(c, 503, "computer_unavailable")
		return nil
	}
	if err != nil || data == nil {
		hookFailure(c, 504, "unknown_outcome")
		return nil
	}
	code, _ := data["error"].(string)
	switch code {
	case "":
		return data
	case "request_conflict", "changed", "unknown_outcome":
		hookFailure(c, 409, code)
	case "invalid_request":
		hookFailure(c, 400, code)
	case "busy":
		hookFailure(c, 429, code)
	default:
		hookFailure(c, 503, "conversation_unavailable")
	}
	return nil
}
