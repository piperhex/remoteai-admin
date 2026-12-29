package devices

import (
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

// The account view is independent of the selected Agent Hub computer.
type hookComputer struct {
	DeviceID  string `json:"deviceId"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
	Projects  bool   `json:"projects"`
}

func acceptsAccountHooks(message platform.JSON) bool {
	return slices.Contains(normalizeCapabilities(message["capabilities"]), accountHookCapability)
}

func (g *ControlGateway) hookComputer(owner, id, name string) hookComputer {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.sockets[owner+":"+id]
	session := g.sessions[p]
	ready := p != nil && !p.closed.Load() && !p.serviceHost.Load() && session.webhooks
	return hookComputer{DeviceID: id, Name: name, Connected: ready, Projects: ready && session.accountHooks}
}

func hookDevices(db *gorm.DB, owner string) *gorm.DB {
	return db.Model(&Device{}).Where(`"ownerId" = ? AND lower(platform) NOT IN ('android', 'ios')`, owner)
}

func (g *ControlGateway) hookComputers(c *gin.Context, owner string, fixed *string) ([]hookComputer, error) {
	var devices []Device
	db := hookDevices(g.service.deps.DB.WithContext(c.Request.Context()), owner).Select(`"deviceId", name`)
	if fixed != nil {
		db = db.Where(`"deviceId" = ?`, *fixed)
	}
	if err := db.Order(`"lastSeenAt" DESC, "deviceId"`).Find(&devices).Error; err != nil {
		return nil, err
	}
	computers := make([]hookComputer, 0, len(devices))
	for _, device := range devices {
		computers = append(computers, g.hookComputer(owner, device.DeviceID, device.Name))
	}
	return computers, nil
}

func (g *ControlGateway) accountHookStatus(c *gin.Context, reply gin.H, hooks []deviceHook) bool {
	computers, err := g.hookComputers(c, platform.User(c).ID, nil)
	if err != nil {
		hookWriteError(c, err)
		return false
	}
	// Existing account clients reject the whole inbox if any hook lacks a UUID.
	// The extra array also advertises support to newer clients, even when empty.
	fixed, unbound := make([]deviceHook, 0, len(hooks)), []deviceHook{}
	for _, hook := range hooks {
		if hook.DeviceID == nil {
			unbound = append(unbound, hook)
		} else {
			fixed = append(fixed, hook)
		}
	}
	reply["computers"], reply["hooks"], reply["unboundHooks"] = computers, fixed, unbound
	reply["forwardTargets"] = true
	reply["requestTargets"] = true
	return true
}

func (g *ControlGateway) hookPending(c *gin.Context) {
	var pending int64
	if err := g.scopedHooks(c).Model(&inboxEntry{}).Where("NOT handled").Count(&pending).Error; err != nil {
		hookWriteError(c, err)
		return
	}
	c.JSON(200, gin.H{"pending": pending})
}

// A combined inbox can have more than one computer's quota. Page without skipping equal timestamps.
func (g *ControlGateway) hookMessages(c *gin.Context, before string) gin.H {
	db := g.scopedHooks(c)
	if before != "" {
		var anchor inboxEntry
		if err := g.scopedHooks(c).Select("created_at,id").Where("id = ?", before).Take(&anchor).Error; err != nil {
			hookWriteError(c, err)
			return nil
		}
		db = db.Where("(created_at, id) < (?, ?)", anchor.CreatedAt, anchor.ID)
	}
	var messages []inboxEntry
	err := db.Select("id,device_id,cwd,forward_device_id,hook_id,source,title," +
		"left(message,120) AS message,created_at,handled,thread_id").
		Order("created_at DESC, id DESC").Limit(maxInbox + 1).Find(&messages).Error
	if err != nil {
		hookWriteError(c, err)
		return nil
	}
	reply := gin.H{}
	if len(messages) > maxInbox {
		messages = messages[:maxInbox]
		reply["nextCursor"] = messages[maxInbox-1].ID
	}
	for i := range messages {
		messages[i].presentDestination()
	}
	reply["messages"] = messages
	return reply
}

// Push invalidations only. A delivery may cause a notification, edits never do.
// A previous desktop understands only arrivals for its own device-scoped inbox.
func (g *ControlGateway) deliverHookEvent(owner, deliveredTo string, source *peer) {
	kind := "webhook-changed"
	if deliveredTo != "" {
		kind = "webhook-message"
	}
	for p, device := range g.hookRecipients(owner, deliveredTo) {
		if p == source {
			continue
		}
		event := platform.JSON{"type": kind}
		if device != "" {
			event["deviceId"] = device
		}
		p.send(event, nil)
	}
}

// As with device status broadcasts, never encode or enqueue frames while holding the gateway lock.
func (g *ControlGateway) hookRecipients(owner, deliveredTo string) map[*peer]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	recipients := make(map[*peer]string)
	now := time.Now()
	for p, session := range g.sessions {
		if session.owner != owner || p.closed.Load() || p.serviceHost.Load() {
			continue
		}
		if session.kind == "subscriber" {
			if session.accountHooks && (session.expires.IsZero() || now.Before(session.expires)) {
				recipients[p] = ""
			}
			continue
		}
		if !session.webhooks || (!session.accountHooks && session.device != deliveredTo) ||
			g.sockets[owner+":"+session.device] != p {
			continue
		}
		recipients[p] = session.device
	}
	return recipients
}

func (g *ControlGateway) checkHookProject(c *gin.Context, device, cwd string) bool {
	if cwd == "" {
		return true
	}
	if !hookLabel(cwd, 4096) {
		hookFailure(c, 400, "invalid_request")
		return false
	}
	target := commandTarget{owner: platform.User(c).ID, id: device}
	data := g.hookCommand(c, target, hookCall{Action: "project.check", Cwd: cwd})
	if data == nil {
		return false
	}
	if data["valid"] != true {
		hookFailure(c, 400, "invalid_request")
		return false
	}
	return true
}

func (g *ControlGateway) setHookProject(c *gin.Context, input hookSettings) {
	// Clearing a default requires an explicit empty string.
	if input.Cwd == nil {
		hookFailure(c, 400, "invalid_request")
		return
	}
	var hook deviceHook
	if err := g.scopedHooks(c).Select("id,device_id").Where("id = ?", input.ID).Take(&hook).Error; err != nil {
		hookWriteError(c, err)
		return
	}
	if hook.DeviceID == nil {
		hookFailure(c, 400, "device_required")
		return
	}
	if !g.checkHookProject(c, *hook.DeviceID, *input.Cwd) {
		return
	}
	result := g.scopedHooks(c).Model(&deviceHook{}).Where("id = ? AND device_id = ?", input.ID, *hook.DeviceID).
		Update("default_cwd", *input.Cwd)
	if hookUpdated(c, result) {
		g.notifyHooks(platform.User(c).ID, "")
		c.JSON(200, gin.H{"id": input.ID, "defaultCwd": *input.Cwd})
	}
}

func (g *ControlGateway) listHookItems(c *gin.Context, device string, call hookCall) {
	if !call.valid() {
		hookFailure(c, 400, "invalid_request")
		return
	}
	target := commandTarget{owner: platform.User(c).ID, id: device}
	if data := g.hookCommand(c, target, call); data != nil {
		c.JSON(200, data)
	}
}

// An explicit delivery project stays with the message. Older messages keep following
// the hook's current default only while it is bound to the delivery computer.
func (g *ControlGateway) entryProject(c *gin.Context, entry inboxEntry) (string, bool) {
	if entry.Cwd != "" {
		return entry.Cwd, true
	}
	var hook deviceHook
	err := g.scopedHooks(c).Select("default_cwd").Where("id = ? AND device_id = ?", entry.HookID, entry.DeviceID).
		Limit(1).Find(&hook).Error
	if err != nil {
		hookWriteError(c, err)
		return "", false
	}
	return hook.DefaultCwd, true
}

func (g *ControlGateway) hookConversations(c *gin.Context, input hookSettings) {
	call := hookCall{Action: "conversation.list", Search: input.Search, Cursor: input.Cursor}
	if device := c.Param("deviceId"); device != "" {
		g.listHookItems(c, device, call)
		return
	}
	if !deviceIDPattern.MatchString(input.ID) {
		hookFailure(c, 400, "invalid_request")
		return
	}
	var entry inboxEntry
	if err := g.scopedHooks(c).Select("device_id,hook_id,cwd").Where("id = ?", input.ID).Take(&entry).Error; err != nil {
		hookWriteError(c, err)
		return
	}
	if input.Action == "targetConversations" {
		call.Cwd = input.project()
		if !call.valid() {
			hookFailure(c, 400, "invalid_request")
			return
		}
		if !g.checkHookDevice(c, input.DeviceID) {
			return
		}
		target := commandTarget{owner: platform.User(c).ID, id: input.DeviceID}
		if data := g.hookCommand(c, target, call); data != nil {
			data["deviceId"], data["cwd"] = input.DeviceID, call.Cwd
			c.JSON(200, data)
		}
		return
	}
	cwd, ok := g.entryProject(c, entry)
	if !ok {
		return
	}
	call.Cwd = cwd
	g.listHookItems(c, entry.DeviceID, call)
}
