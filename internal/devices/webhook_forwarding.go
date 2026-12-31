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
		// The original project is a delivery preference, not the confirmed conversation directory.
		entry.Cwd = ""
		entry.DeviceID = *entry.ForwardDeviceID
	}
}

func (g *ControlGateway) forwardHook(c *gin.Context, entry inboxEntry, input hookSettings) {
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
		if !g.checkHookDevice(c, input.DeviceID) {
			return
		}
	} else {
		input.DeviceID = entry.DeviceID
	}
	if input.Action == "forward" && call.Cwd == "" {
		cwd, ok := g.entryProject(c, entry)
		if !ok {
			return
		}
		call.Cwd = cwd
	}
	if entry.ForwardDeviceID != nil && *entry.ForwardDeviceID != input.DeviceID ||
		entry.ThreadID != nil && input.Action == "forwardTo" {
		hookFailure(c, 409, "request_conflict")
		return
	}
	g.sendForward(c, entry, input, call)
}

func (g *ControlGateway) sendForward(c *gin.Context, entry inboxEntry, input hookSettings, call hookCall) {
	target := commandTarget{owner: entry.OwnerID, id: input.DeviceID}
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
	claim := g.claimForward(c, entry, target.id)
	if claim == nil {
		return
	}
	reply := g.sendHookCommand(c, target, call)
	if reply.code == "" && !sentHook(reply.data, call.ThreadID) ||
		input.Action == "forwardTo" && reply.code == "conversation_unavailable" && !reply.rejected {
		reply = hookCommandReply{status: 409, code: "unknown_outcome"}
	}
	updates := map[string]any{"forward_started_at": nil}
	if reply.code == "" {
		updates["thread_id"], updates["handled"] = reply.data["threadId"], true
	} else if entry.ForwardTracked && entry.ForwardDeviceID == nil && reply.rejected {
		// Only a definite rejection of the first attempt allows choosing a different PC.
		updates["forward_device_id"] = nil
	}
	result := claim.Updates(updates)
	if result.Error != nil || result.RowsAffected != 1 {
		hookFailure(c, 409, "unknown_outcome")
		return
	}
	g.notifyHooks(entry.OwnerID, "")
	if reply.code != "" {
		hookFailure(c, reply.status, reply.code)
		return
	}
	if input.Action == "forwardTo" {
		reply.data["deviceId"] = target.id
	}
	c.JSON(200, reply.data)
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
	// A legacy writer may still have inserted a message after the migration.
	// Without a recorded target, only its delivery PC can recover a lost receipt.
	result := db().Where("forward_device_id IS NOT DISTINCT FROM ?", entry.ForwardDeviceID).
		Where("((forward_tracked AND forward_device_id IS NULL) OR COALESCE(forward_device_id, device_id) = ?)", device).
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
