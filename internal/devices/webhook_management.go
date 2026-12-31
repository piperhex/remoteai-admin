package devices

import (
	"errors"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type hookSettings struct {
	Action   string   `json:"action"`
	IDs      []string `json:"ids"`
	DeviceID string   `json:"deviceId"`
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	ThreadID string   `json:"threadId"`
	Message  string   `json:"message"`
	Search   string   `json:"search"`
	Cursor   string   `json:"cursor"`
	Cwd      *string  `json:"cwd"`
}

func (s hookSettings) project() string {
	if s.Cwd == nil {
		return ""
	}
	return *s.Cwd
}

func (g *ControlGateway) ownHookDevice(c *gin.Context) {
	if g.checkHookDevice(c, c.Param("deviceId")) {
		c.Next()
	}
}

func (g *ControlGateway) checkHookDevice(c *gin.Context, device string) bool {
	return g.checkOwnerComputer(c, platform.User(c).ID, device)
}

func (g *ControlGateway) scopedHooks(c *gin.Context) *gorm.DB {
	db := g.service.deps.DB.WithContext(c.Request.Context()).Where("owner_id = ?", platform.User(c).ID)
	if device := c.Param("deviceId"); device != "" {
		return db.Where("device_id = ?", device)
	}
	return db
}

func (g *ControlGateway) hookDashboard(c *gin.Context) {
	var hooks []deviceHook
	if err := g.scopedHooks(c).Omit("secret_hash").Order("created_at DESC, id DESC").Find(&hooks).Error; err != nil {
		hookFailure(c, 503, "unavailable")
		return
	}
	var reply gin.H
	if c.Param("deviceId") == "" && c.Query("inbox") == "index" {
		reply = g.hookIndex(c, "", "")
		if reply != nil {
			reply["inboxStatuses"] = true
		}
	} else {
		reply = g.hookMessages(c, "")
	}
	if reply == nil {
		return
	}
	reply["hooks"] = hooks
	if device := c.Param("deviceId"); device != "" {
		reply["connected"] = g.hookComputer(platform.User(c).ID, device, "").Connected
	} else if !g.accountHookStatus(c, reply, hooks) {
		return
	}
	g.advertiseWebhookBase(reply)
	c.JSON(200, reply)
}

func (s hookSettings) validScope(device string) bool {
	if s.Action == "inboxHeaders" || s.Action == "inboxIndex" || s.Action == "inboxStatuses" {
		return s.validInboxRead(device)
	}
	if s.IDs != nil {
		return false
	}
	switch s.Action {
	case "create", "projects":
		return device == "" || s.DeviceID == ""
	case "createUnbound", "clearTarget":
		return device == "" && s.DeviceID == "" && s.Cwd == nil
	case "setTarget":
		return device == ""
	case "targetConversations", "forwardTo":
		return device == "" && s.Cwd != nil && deviceIDPattern.MatchString(s.DeviceID)
	default:
		return s.DeviceID == ""
	}
}

func (g *ControlGateway) manageHook(c *gin.Context) {
	var input hookSettings
	if !hookJSON(c, &input) {
		return
	}
	if !input.validScope(c.Param("deviceId")) {
		hookFailure(c, 400, "invalid_request")
		return
	}
	input.DeviceID = strings.ToLower(input.DeviceID)
	switch input.Action {
	case "inboxIndex":
		if reply := g.hookIndex(c, input.Cursor, input.Search); reply != nil {
			c.JSON(200, reply)
		}
		return
	case "inboxStatuses":
		g.hookStatuses(c, input.IDs)
		return
	case "inboxHeaders":
		g.hookHeaders(c, input.IDs)
		return
	case "createUnbound":
		g.createHook(c, input)
		return
	case "create", "projects":
		if device := c.Param("deviceId"); device != "" {
			input.DeviceID = strings.ToLower(device)
		} else if !g.checkHookDevice(c, input.DeviceID) {
			return
		}
		if input.Action == "projects" {
			g.listHookItems(c, input.DeviceID, hookCall{Action: "project.list", Cursor: input.Cursor, Search: input.Search})
		} else {
			g.createHook(c, input)
		}
		return
	case "pending":
		g.hookPending(c)
		return
	case "conversations", "targetConversations":
		g.hookConversations(c, input)
		return
	}
	if !deviceIDPattern.MatchString(input.ID) {
		hookFailure(c, 400, "invalid_request")
		return
	}
	switch input.Action {
	case "older":
		if reply := g.hookMessages(c, input.ID); reply != nil {
			c.JSON(200, reply)
		}
	case "setProject":
		g.setHookProject(c, input)
	case "setTarget", "clearTarget":
		g.setHookTarget(c, input)
	case "rotate", "enable", "disable", "delete":
		g.editHook(c, input)
	case "open", "resolve", "reopen", "remove", "forward", "forwardTo":
		g.editInbox(c, input)
	default:
		hookFailure(c, 400, "invalid_request")
	}
}

// Lock the device when enforcing per-device limits, including concurrent calls on different hooks.
func lockHookDevice(tx *gorm.DB, owner, device string) error {
	var row Device
	return hookDevices(tx, owner).Clauses(clause.Locking{Strength: "UPDATE"}).Select("name").
		Where(`"deviceId" = ?`, device).Take(&row).Error
}

var errHookLimit = errors.New("limit")
var errHookConflict = errors.New("request_conflict")
var errHookRevoked = errors.New("invalid_key")

func hookWriteError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errHookLimit), errors.Is(err, errHookConflict):
		hookFailure(c, 409, err.Error())
	case errors.Is(err, errHookRevoked):
		hookFailure(c, 401, "invalid_key")
	case errors.Is(err, gorm.ErrRecordNotFound):
		hookFailure(c, 404, "not_found")
	default:
		hookFailure(c, 503, "unavailable")
	}
}

func (g *ControlGateway) createHook(c *gin.Context, input hookSettings) {
	name := strings.TrimSpace(input.Name)
	if !hookLabel(name, 80) {
		hookFailure(c, 400, "invalid_name")
		return
	}
	if !g.checkHookProject(c, input.DeviceID, input.project()) {
		return
	}
	key, hash := issueHookKey()
	hook := deviceHook{ID: uuid.NewString(), OwnerID: platform.User(c).ID, TargetsComplete: true,
		Name: name, SecretHash: hash, Enabled: true, DefaultCwd: input.project()}
	if input.Action != "createUnbound" {
		hook.DeviceID = &input.DeviceID
	}
	err := g.service.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := reserveHookSlot(tx, hook.OwnerID, hook.DeviceID, ""); err != nil {
			return err
		}
		return tx.Create(&hook).Error
	})
	if err != nil {
		hookWriteError(c, err)
		return
	}
	reply := gin.H{"id": hook.ID, "key": key}
	g.notifyHooks(hook.OwnerID, "")
	g.advertiseWebhookBase(reply)
	c.JSON(201, reply)
}

func (g *ControlGateway) editHook(c *gin.Context, input hookSettings) {
	db := g.scopedHooks(c).Model(&deviceHook{}).Where("id = ?", input.ID)
	response := gin.H{"id": input.ID}
	var result *gorm.DB
	switch input.Action {
	case "delete":
		result = db.Delete(&deviceHook{})
	case "rotate":
		key, hash := issueHookKey()
		result = db.Update("secret_hash", hash)
		response["key"] = key
		g.advertiseWebhookBase(response)
	default:
		result = db.Update("enabled", input.Action == "enable")
	}
	if hookUpdated(c, result) {
		g.notifyHooks(platform.User(c).ID, "")
		c.JSON(200, response)
	}
}

func hookUpdated(c *gin.Context, result *gorm.DB) bool {
	if result.Error != nil {
		hookWriteError(c, result.Error)
		return false
	}
	if result.RowsAffected != 1 {
		hookFailure(c, 404, "not_found")
		return false
	}
	return true
}

func (g *ControlGateway) editInbox(c *gin.Context, input hookSettings) {
	db := g.scopedHooks(c).Model(&inboxEntry{}).Where("id = ?", input.ID)
	var entry inboxEntry
	switch input.Action {
	case "open", "forward", "forwardTo":
		if err := db.Take(&entry).Error; err != nil {
			hookWriteError(c, err)
			return
		}
		if input.Action != "open" {
			g.forwardHook(c, entry, input)
			return
		}
		entry.presentDestination()
		c.JSON(200, entry)
		return
	case "remove":
		db = db.Delete(&inboxEntry{})
	default:
		db = db.Update("handled", input.Action == "resolve")
	}
	if hookUpdated(c, db) {
		g.notifyHooks(platform.User(c).ID, "")
		c.JSON(200, gin.H{"id": input.ID})
	}
}
