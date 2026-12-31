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

func hookComputerPlatform(os string) bool {
	os = strings.TrimSpace(os)
	return !strings.EqualFold(os, "android") && !strings.EqualFold(os, "ios")
}

func acceptsWebhooks(client *peer, message platform.JSON) bool {
	os, _ := message["platform"].(string)
	return !client.serviceHost.Load() && hookComputerPlatform(os) &&
		slices.Contains(normalizeCapabilities(message["capabilities"]), webhookCapability)
}

func acceptsHookAppendAccess(message platform.JSON) bool {
	return slices.Contains(normalizeCapabilities(message["capabilities"]), hookAppendAccessCapability)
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
		if previous.DeviceID != entry.DeviceID || previous.Cwd != entry.Cwd ||
			previous.Message != entry.Message || previous.Title != entry.Title {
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
		RequestID: call.RequestID, Source: hook.Name, Title: call.Title, Message: call.Message,
		Cwd: call.Cwd, ForwardTracked: true}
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
	receipt := gin.H{"status": "received", "messageId": entry.ID, "requestId": entry.RequestID, "deviceId": device}
	if entry.Cwd != "" {
		receipt["cwd"] = entry.Cwd
	}
	c.JSON(200, receipt)
}

func (g *ControlGateway) dispatchHook(c *gin.Context, hook *deviceHook, device string, incoming incomingHook) {
	if err := g.claimHookTarget(c, hook, device, incoming); err != nil {
		hookWriteError(c, err)
		return
	}
	call := incoming.hookCall
	requestID := call.RequestID
	if requestID != "" {
		call.RequestID = "hook-" + hook.ID + "-" + requestID
	}
	requestedCwd := call.Cwd
	if call.Action == "project.list" {
		// Project discovery lists all projects. Existing PCs reject a cwd on this command.
		call.Cwd = ""
	} else if call.Cwd == "" {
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
		if requestedCwd != "" {
			data["cwd"] = requestedCwd
		}
	}
	c.JSON(200, data)
}

func (g *ControlGateway) hookCommand(c *gin.Context, target commandTarget, call hookCall) platform.JSON {
	reply := g.sendHookCommand(c, target, call)
	if reply.code != "" {
		hookFailure(c, reply.status, reply.code)
	}
	return reply.data
}

type hookCommandReply struct {
	data     platform.JSON
	status   int
	code     string
	rejected bool // Only an explicit rejection proves no command was executed.
}

func (g *ControlGateway) sendHookCommand(c *gin.Context, target commandTarget, call hookCall) hookCommandReply {
	target.interactive, target.webhooks, target.readOnly = true, true, true
	// Only the live host can distinguish a steer from an idle turn with a saved permission limit.
	target.appendAccess = call.Action == "conversation.append"
	target.accountHooks = call.Action == "project.list" || call.Action == "project.check" ||
		call.Cwd != "" && call.Action != "conversation.create"
	data, err := g.requestCommand(c.Request.Context(), target, platform.JSON{"type": "webhook-call", "request": call})
	if errors.Is(err, errInteractiveHostRequired) {
		return hookCommandReply{status: 503, code: "computer_unavailable", rejected: true}
	}
	if err != nil || data == nil {
		return hookCommandReply{status: 504, code: "unknown_outcome"}
	}
	code, _ := data["error"].(string)
	switch code {
	case "":
		return hookCommandReply{data: data, status: 200}
	case "request_conflict", "unknown_outcome":
		return hookCommandReply{status: 409, code: code}
	case "changed", "project_mismatch":
		return hookCommandReply{status: 409, code: code, rejected: true}
	case "invalid_request":
		return hookCommandReply{status: 400, code: code, rejected: true}
	case "busy":
		return hookCommandReply{status: 429, code: code, rejected: true}
	default:
		// Preserve the public v1 error for unrecognized PC responses, but never
		// use an unrecognized response as permission to execute on another PC.
		return hookCommandReply{status: 503, code: "conversation_unavailable", rejected: code == "conversation_unavailable"}
	}
}
