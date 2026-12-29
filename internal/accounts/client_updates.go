package accounts

import (
	"context"
	"errors"
	"strings"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

// All subscribed devices share the effective account query and a single
// selection lookup. Each projection gets its own map before private fields are
// dropped or device-specific fields are applied. No push populates Redis.
func (s *service) readUpdates(ctx context.Context, user *platform.Principal, views []platform.AccountView) (map[platform.AccountView]any, error) {
	deps := *s.deps
	deps.DB = deps.DB.WithContext(ctx)
	reader := &service{deps: &deps}
	data, err := reader.effective(user.ID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, view := range views {
		if view.Topic == "accounts" {
			if !deviceIDPattern.MatchString(view.DeviceID) {
				return nil, platform.NewError(403, "Insufficient permission")
			}
			ids = append(ids, view.DeviceID)
		}
	}
	active := map[string]string{}
	if len(ids) > 0 {
		var selected []struct {
			DeviceID        string `gorm:"column:deviceId"`
			ActiveAccountID string `gorm:"column:activeAccountId"`
		}
		if err = deps.DB.Table("remote_devices").Where(`"ownerId"=? AND "deviceId" IN ?`, user.ID, ids).Find(&selected).Error; err != nil {
			return nil, err
		}
		for _, item := range selected {
			active[strings.ToLower(item.DeviceID)] = item.ActiveAccountID
		}
	}
	results := make(map[platform.AccountView]any, len(views))
	editable := platform.HasPermissions(user, []string{metadataPermission}, false)
	for _, view := range views {
		result := copyObject(data)
		accounts := data["accounts"].([]object)
		rows := make([]object, len(accounts))
		for i, row := range accounts {
			rows[i] = copyObject(row)
		}
		result["accounts"] = rows
		switch view.Topic {
		case "accounts":
			results[view] = presentList(result, active[strings.ToLower(view.DeviceID)], true, editable)
		case "web-accounts", "native-accounts":
			results[view] = presentSummary(result, editable, view.Topic == "web-accounts")
		default:
			return nil, errors.New("unknown account projection")
		}
	}
	return results, nil
}
