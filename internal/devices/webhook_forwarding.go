package devices

import (
	"time"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

// Keep device_id immutable for delivery deduplication and quotas. Older inbox clients
// open a confirmed thread using deviceId and must also be sent to the executing PC.
func (entry *inboxEntry) presentDestination() {
	if entry.ThreadID != nil && entry.ForwardDeviceID != nil {
		entry.DeviceID = *entry.ForwardDeviceID
	}
}

func (g *ControlGateway) forwardHook(c *gin.Context, entry inboxEntry, input hookSettings) {
	device := entry.DeviceID
	call := hookCall{Action: "conversation.create", RequestID: "inbox-" + entry.ID,
		Message: input.Message, Cwd: input.project(), Title: entry.Title}
	if input.ThreadID != "" {
		call.Action, call.ThreadID, call.Title = "conversation.append", input.ThreadID, ""
	}
	if !call.valid() {
		hookFailure(c, 400, "invalid_request")
		return
	}
	if input.Action == "forwardTo" {
		device = input.DeviceID
		if !g.checkHookDevice(c, device) {
			return
		}
	} else if call.Cwd == "" {
		cwd, ok := g.entryProject(c, entry)
		if !ok {
			return
		}
		call.Cwd = cwd
	}
	if entry.ForwardDeviceID != nil && *entry.ForwardDeviceID != device ||
		entry.ThreadID != nil && input.Action == "forwardTo" {
		hookFailure(c, 409, "request_conflict")
		return
	}
	target := commandTarget{owner: entry.OwnerID, id: device}
	if entry.ThreadID != nil {
		// Preserve the legacy client's ability to recover the original PC receipt.
		if data := g.hookCommand(c, target, call); data != nil {
			if data["threadId"] != *entry.ThreadID || !sentHook(data, call.ThreadID) {
				hookFailure(c, 409, "unknown_outcome")
				return
			}
			c.JSON(200, data)
		}
		return
	}
	g.sendForward(c, entry, target, call, input.Action == "forwardTo")
}

func (g *ControlGateway) sendForward(c *gin.Context, entry inboxEntry, target commandTarget, call hookCall, explicit bool) {
	claim := g.claimForward(c, entry, target.id)
	if claim == nil {
		return
	}
	data, status, code := g.sendHookCommand(c, target, call)
	if code == "" && !sentHook(data, call.ThreadID) {
		status, code = 409, "unknown_outcome"
	}
	updates := map[string]any{"forward_started_at": nil}
	if code == "" {
		updates["thread_id"], updates["handled"] = data["threadId"], true
	} else if entry.ForwardDeviceID == nil && code != "unknown_outcome" && code != "request_conflict" {
		// Only a definite rejection of the first attempt allows choosing a different PC.
		updates["forward_device_id"] = nil
	}
	result := claim.Updates(updates)
	if result.Error != nil || result.RowsAffected != 1 {
		hookFailure(c, 409, "unknown_outcome")
		return
	}
	g.notifyHooks(entry.OwnerID, "")
	if code != "" {
		hookFailure(c, status, code)
		return
	}
	if explicit {
		data["deviceId"] = target.id
	}
	c.JSON(200, data)
}

func sentHook(data platform.JSON, expected string) bool {
	thread, _ := data["threadId"].(string)
	return (data["status"] == "sent" || data["status"] == "steered") &&
		hookIdentifier.MatchString(thread) && (expected == "" || expected == thread)
}

// The durable inbox request ID is local to one PC. Reserve that PC across servers
// without holding a transaction during the command. An expired claim can be retried
// only on the same PC and an older response cannot complete a newer claim.
func (g *ControlGateway) claimForward(c *gin.Context, entry inboxEntry, device string) *gorm.DB {
	now := time.Now().UTC().Truncate(time.Microsecond)
	db := func() *gorm.DB {
		return g.scopedHooks(c).Model(&inboxEntry{}).Where("id = ? AND thread_id IS NULL", entry.ID)
	}
	result := db().Where("forward_device_id IS NOT DISTINCT FROM ?", entry.ForwardDeviceID).
		Where("forward_started_at IS NULL OR forward_started_at < ?", now.Add(-time.Minute)).
		Updates(map[string]any{"forward_device_id": device, "forward_started_at": now})
	if result.Error != nil {
		hookWriteError(c, result.Error)
		return nil
	}
	if result.RowsAffected != 1 {
		hookFailure(c, 409, "request_conflict")
		return nil
	}
	return db().Where("forward_device_id = ? AND forward_started_at = ?", device, now)
}
