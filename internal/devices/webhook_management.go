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
	Action   string `json:"action"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	ThreadID string `json:"threadId"`
	Message  string `json:"message"`
	Search   string `json:"search"`
	Cursor   string `json:"cursor"`
	Cwd      string `json:"cwd"`
}

func (g *ControlGateway) ownHookDevice(c *gin.Context) {
	device := c.Param("deviceId")
	if !deviceIDPattern.MatchString(device) {
		hookFailure(c, 400, "invalid_device")
		return
	}
	row, err := g.service.owned(platform.User(c).ID, device)
	if err != nil || strings.EqualFold(row.Platform, "android") {
		hookFailure(c, 404, "unknown_device")
		return
	}
	c.Next()
}

func (g *ControlGateway) scopedHooks(c *gin.Context) *gorm.DB {
	return g.service.deps.DB.WithContext(c.Request.Context()).
		Where("owner_id = ? AND device_id = ?", platform.User(c).ID, c.Param("deviceId"))
}

func (g *ControlGateway) hookDashboard(c *gin.Context) {
	var hooks []deviceHook
	var messages []inboxEntry
	if err := g.scopedHooks(c).Omit("secret_hash").Order("created_at DESC, id DESC").Find(&hooks).Error; err != nil {
		hookFailure(c, 503, "unavailable")
		return
	}
	if err := g.scopedHooks(c).Select("id,hook_id,source,title,left(message,120) AS message,created_at,handled,thread_id").
		Order("created_at DESC, id DESC").Limit(maxInbox).Find(&messages).Error; err != nil {
		hookFailure(c, 503, "unavailable")
		return
	}
	ready := g.hookConnected(platform.User(c).ID, c.Param("deviceId"))
	reply := gin.H{"hooks": hooks, "messages": messages, "connected": ready}
	g.advertiseWebhookBase(reply)
	c.JSON(200, reply)
}

func (g *ControlGateway) manageHook(c *gin.Context) {
	var input hookSettings
	if !hookJSON(c, &input) {
		return
	}
	switch input.Action {
	case "create":
		g.createHook(c, strings.TrimSpace(input.Name))
		return
	case "conversations":
		call := hookCall{Action: "conversation.list", Cursor: input.Cursor, Search: input.Search}
		if !call.valid() {
			hookFailure(c, 400, "invalid_request")
			return
		}
		if data := g.ownerHookCommand(c, call); data != nil {
			c.JSON(200, data)
		}
		return
	}
	if !deviceIDPattern.MatchString(input.ID) {
		hookFailure(c, 400, "invalid_request")
		return
	}
	switch input.Action {
	case "rotate", "enable", "disable", "delete":
		g.editHook(c, input)
	case "open", "resolve", "reopen", "remove", "forward":
		g.editInbox(c, input)
	default:
		hookFailure(c, 400, "invalid_request")
	}
}

// Lock the device when enforcing per-device limits, including concurrent calls on different hooks.
func lockHookDevice(tx *gorm.DB, owner, device string) error {
	var row Device
	return tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("name").
		Where(`"ownerId" = ? AND "deviceId" = ?`, owner, device).Take(&row).Error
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

func (g *ControlGateway) createHook(c *gin.Context, name string) {
	if !hookLabel(name, 80) {
		hookFailure(c, 400, "invalid_name")
		return
	}
	key, hash := issueHookKey()
	hook := deviceHook{ID: uuid.NewString(), OwnerID: platform.User(c).ID, DeviceID: c.Param("deviceId"),
		Name: name, SecretHash: hash, Enabled: true}
	err := g.service.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockHookDevice(tx, hook.OwnerID, hook.DeviceID); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&deviceHook{}).Where("owner_id = ? AND device_id = ?", hook.OwnerID, hook.DeviceID).
			Count(&count).Error; err != nil {
			return err
		}
		if count >= maxHooks {
			return errHookLimit
		}
		return tx.Create(&hook).Error
	})
	if err != nil {
		hookWriteError(c, err)
		return
	}
	reply := gin.H{"id": hook.ID, "key": key}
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
	case "open", "forward":
		if err := db.Take(&entry).Error; err != nil {
			hookWriteError(c, err)
			return
		}
		if input.Action == "forward" {
			g.forwardHook(c, entry, input)
			return
		}
		c.JSON(200, entry)
		return
	case "remove":
		db = db.Delete(&inboxEntry{})
	default:
		db = db.Update("handled", input.Action == "resolve")
	}
	if hookUpdated(c, db) {
		c.JSON(200, gin.H{"id": input.ID})
	}
}
