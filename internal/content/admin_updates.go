package content

import (
	"context"
	"errors"
	"time"

	"github.com/piperhex/remoteai-admin/internal/chattraffic"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

// Sample only active management views. Writes also signal the matching views
// immediately, including those held by an administrator on another instance.
func (s *service) readAdminUpdates(ctx context.Context, topic string, query platform.TrafficQuery) (any, time.Duration, error) {
	switch topic {
	case "admin-bandwidth":
		data, err := s.readBandwidth()
		return data, 2 * time.Second, err
	case "admin-turn-quota":
		data, err := s.readTurnQuota(ctx)
		return data, 3 * time.Second, err
	case "admin-traffic", "admin-traffic-user":
		month, err := time.ParseInLocation("2006-01", query.Month, chattraffic.Beijing)
		if err != nil {
			return nil, 0, err
		}
		ctx, cancel := platform.DatabaseContext(ctx)
		defer cancel()
		db := s.deps.DB.WithContext(ctx)
		if topic == "admin-traffic-user" {
			data, err := readTrafficUser(db, month, query.UserID)
			return data, 10 * time.Second, err
		}
		order, valid := trafficOrder(query.SortBy, query.SortOrder)
		if !valid {
			return nil, 0, errors.New("invalid traffic order")
		}
		data, err := readTrafficUsers(db, month, order, query.Search, query.Page, query.PageSize)
		return data, 10 * time.Second, err
	}
	return nil, 0, errors.New("unknown admin topic")
}
