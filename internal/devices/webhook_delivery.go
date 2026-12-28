package devices

import (
	"errors"
	"slices"
	"strings"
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
	os, _ := message["platform"].(string)
	return !client.serviceHost.Load() && !strings.EqualFold(os, "android") &&
		slices.Contains(normalizeCapabilities(message["capabilities"]), webhookCapability)
}

func touchHook(tx *gorm.DB, hook *deviceHook) error {
	// Do not act on a routing decision made before a concurrent settings change.
	result := tx.Model(&deviceHook{}).Where("id = ? AND enabled AND secret_hash = ?", hook.ID, hook.SecretHash).
		Where("device_id IS NOT DISTINCT FROM ? AND default_cwd = ?", hook.DeviceID, hook.DefaultCwd).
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
	if err := lockHookDevice(tx, hook.OwnerID, entry.DeviceID); err != nil {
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
		if previous.DeviceID != entry.DeviceID || previous.Message != entry.Message || previous.Title != entry.Title {
			return false, errHookConflict
		}
		entry.ID = previous.ID
		return false, nil
	}
	var count int64
	if err := tx.Model(&inboxEntry{}).Where("owner_id = ? AND device_id = ?", hook.OwnerID, entry.DeviceID).
		Count(&count).Error; err != nil {
		return false, err
	}
	if count >= maxInbox {
		return false, errHookLimit
	}
	return true, tx.Create(entry).Error
}

func (g *ControlGateway) deliverHook(c *gin.Context, hook *deviceHook, device string, call hookCall) {
	entry := inboxEntry{ID: uuid.NewString(), HookID: hook.ID, DeviceID: device, OwnerID: hook.OwnerID,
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
		g.notifyHooks(hook.OwnerID, entry.DeviceID)
	}
	c.JSON(200, gin.H{"status": "received", "messageId": entry.ID, "requestId": entry.RequestID, "deviceId": device})
}

func (g *ControlGateway) dispatchHook(c *gin.Context, hook *deviceHook, device string, call hookCall) {
	if err := g.claimHookTarget(c, hook, device, call.RequestID); err != nil {
		hookWriteError(c, err)
		return
	}
	requestID := call.RequestID
	if requestID != "" {
		call.RequestID = "hook-" + hook.ID + "-" + requestID
	}
	if call.Action != "project.list" && call.Cwd == "" {
		call.Cwd = hook.DefaultCwd
	}
	data := g.hookCommand(c, commandTarget{owner: hook.OwnerID, id: device}, call)
	if data == nil {
		return
	}
	data["deviceId"] = device
	if requestID != "" {
		data["requestId"] = requestID
	}
	if call.Action == "project.list" {
		data["defaultCwd"] = hook.DefaultCwd
	}
	c.JSON(200, data)
}

func (g *ControlGateway) forwardHook(c *gin.Context, entry inboxEntry, input hookSettings) {
	// A retry of an uncertain handoff always reuses the same durable PC request.
	call := hookCall{Action: "conversation.create", RequestID: "inbox-" + entry.ID, Message: input.Message,
		Cwd: input.project()}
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
	if call.Cwd == "" {
		cwd, ok := g.entryProject(c, entry)
		if !ok {
			return
		}
		call.Cwd = cwd
	}
	data := g.hookCommand(c, commandTarget{owner: entry.OwnerID, id: entry.DeviceID}, call)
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
	g.notifyHooks(entry.OwnerID, "")
	c.JSON(200, data)
}

func (g *ControlGateway) hookCommand(c *gin.Context, target commandTarget, call hookCall) platform.JSON {
	target.interactive, target.webhooks, target.readOnly = true, true, true
	target.accountHooks = call.Action == "project.list" || call.Action == "project.check" ||
		call.Cwd != "" && call.Action != "conversation.create"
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
	case "request_conflict", "changed", "unknown_outcome", "project_mismatch":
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
