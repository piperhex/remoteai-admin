package devices

import (
	"errors"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A fixed key reveals only its own computer. Listing never calls a PC or requires it to be online.
func (g *ControlGateway) listHookDevices(c *gin.Context, hook *deviceHook, call incomingHook) {
	filter := hook.DeviceID
	if call.DeviceID != nil {
		device, ok := g.resolveHookDevice(c, hook, call.DeviceID)
		if !ok {
			return
		}
		filter = &device
	}
	devices, err := g.hookComputers(c, hook.OwnerID, filter)
	if err == nil {
		err = touchHook(g.service.deps.DB.WithContext(c.Request.Context()), hook)
	}
	if err != nil {
		hookWriteError(c, err)
		return
	}
	// The top-level ID describes the key's binding even when the caller filters the list.
	reply := gin.H{"devices": devices, "deviceId": hook.DeviceID}
	if call.Cwd != "" {
		reply["cwd"] = call.Cwd
	}
	c.JSON(200, reply)
}

func (g *ControlGateway) resolveHookDevice(c *gin.Context, hook *deviceHook, requested *string) (string, bool) {
	if requested != nil && !deviceIDPattern.MatchString(*requested) {
		hookFailure(c, 400, "invalid_device")
		return "", false
	}
	if hook.DeviceID != nil {
		if requested != nil && !strings.EqualFold(*hook.DeviceID, *requested) {
			hookFailure(c, 400, "device_mismatch")
			return "", false
		}
		requested = hook.DeviceID
	}
	if requested == nil {
		hookFailure(c, 400, "device_required")
		return "", false
	}
	device := strings.ToLower(*requested)
	return device, g.checkOwnerComputer(c, hook.OwnerID, device)
}

func (g *ControlGateway) checkOwnerComputer(c *gin.Context, owner, device string) bool {
	if !deviceIDPattern.MatchString(device) {
		hookFailure(c, 400, "invalid_device")
		return false
	}
	var row Device
	err := hookDevices(g.service.deps.DB.WithContext(c.Request.Context()), owner).
		Select(`"deviceId"`).Where(`"deviceId" = ?`, device).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		hookFailure(c, 404, "unknown_device")
		return false
	}
	if err != nil {
		hookWriteError(c, err)
		return false
	}
	return true
}

// A PC journal cannot detect a retry on a different machine. Pin every create/append request
// before sending it, without holding a database lock during the network round trip.
func (g *ControlGateway) claimHookTarget(c *gin.Context, hook *deviceHook, device string, call incomingHook) error {
	db := g.service.deps.DB.WithContext(c.Request.Context())
	if call.RequestID == "" {
		return touchHook(db, hook)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := touchHook(tx, hook); err != nil {
			return err
		}
		// Old servers rejected deviceId and did not record request IDs. An implicit
		// first claim is safe only on the original PC or with complete history.
		// A recorded request can always be retried on its recorded PC.
		allowFirst := call.DeviceID != nil || hook.TargetsComplete ||
			hook.LegacyDeviceID != nil && *hook.LegacyDeviceID == device
		result := tx.Exec(`INSERT INTO webhook_request_targets (hook_id, request_id, device_id)
			SELECT ?, ?, ? WHERE ? OR EXISTS (
				SELECT 1 FROM webhook_request_targets WHERE hook_id = ? AND request_id = ?
			)
			ON CONFLICT (hook_id, request_id) DO UPDATE SET device_id = EXCLUDED.device_id
			WHERE webhook_request_targets.device_id = EXCLUDED.device_id`,
			hook.ID, call.RequestID, device, allowFirst, hook.ID, call.RequestID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errHookConflict
		}
		return nil
	})
}

// The account's unbound keys have a separate quota. Serialize all writers to the same
// destination, including moves from other computers, before testing remaining capacity.
func reserveHookSlot(tx *gorm.DB, owner string, device *string, except string) error {
	if device == nil {
		var user struct{ ID string }
		err := tx.Table("users").Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id").Where("id = ?", owner).Take(&user).Error
		if err != nil {
			return err
		}
	} else if err := lockHookDevice(tx, owner, *device); err != nil {
		return err
	}
	db := tx.Model(&deviceHook{}).Where("owner_id = ? AND device_id IS NOT DISTINCT FROM ?", owner, device)
	if except != "" {
		db = db.Where("id <> ?", except)
	}
	var count int64
	if err := db.Count(&count).Error; err != nil {
		return err
	}
	if count >= maxHooks {
		return errHookLimit
	}
	return nil
}

func (g *ControlGateway) setHookTarget(c *gin.Context, input hookSettings) {
	owner := platform.User(c).ID
	var device *string
	if input.Action == "setTarget" {
		if !g.checkHookDevice(c, input.DeviceID) || !g.checkHookProject(c, input.DeviceID, input.project()) {
			return
		}
		device = &input.DeviceID
	} else if input.Cwd != nil {
		hookFailure(c, 400, "invalid_request")
		return
	}
	err := g.service.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := reserveHookSlot(tx, owner, device, input.ID); err != nil {
			return err
		}
		// A directory is valid on one PC only. Replace both fields in a single update.
		result := tx.Model(&deviceHook{}).Where("owner_id = ? AND id = ?", owner, input.ID).
			Updates(map[string]any{"device_id": device, "default_cwd": input.project()})
		if result.Error == nil && result.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return result.Error
	})
	if err != nil {
		hookWriteError(c, err)
		return
	}
	g.notifyHooks(owner, "")
	c.JSON(200, gin.H{"id": input.ID, "deviceId": device, "defaultCwd": input.project()})
}
