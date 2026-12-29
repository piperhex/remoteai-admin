package devices

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

// Usage is queried by the selected PC. Neither credentials nor a caller's
// requested operation ever enter this path. This is strictly a refresh.
type usageWindow struct {
	Used      float64 `json:"usedPercent"`
	Remaining float64 `json:"remainingPercent"`
	Resets    *int64  `json:"resetsAt"`
	Minutes   *int64  `json:"windowMinutes"`
}

type usageSummary struct {
	Primary   *usageWindow `json:"primary"`
	Secondary *usageWindow `json:"secondary"`
	Expires   *string      `json:"apiExpiresAt"`
	Plan      *string      `json:"plan"`
	Fetched   *string      `json:"fetchedAt"`
	Credits   *struct {
		Has       bool    `json:"hasCredits"`
		Unlimited bool    `json:"unlimited"`
		Balance   *string `json:"balance"`
	} `json:"credits"`
}

type usageRow struct {
	ID    string        `json:"id"`
	Usage *usageSummary `json:"usage"`
}

type usageData struct {
	Accounts []usageRow `json:"accounts"`
	State    string     `json:"state,omitempty"`
}

type recentUsage struct {
	at   time.Time
	data usageData
}

type usageStream struct {
	g       *ControlGateway
	ctx     context.Context
	cancel  context.CancelFunc
	node    string
	redis   *redis.Client
	workers sync.WaitGroup
	flights singleflight.Group
	mu      sync.Mutex
	recent  map[string]recentUsage
}

func newUsageStream(g *ControlGateway) *usageStream {
	ctx, cancel := context.WithCancel(context.Background())
	s := &usageStream{g: g, ctx: ctx, cancel: cancel, node: uuid.NewString(), redis: g.service.deps.Redis, recent: map[string]recentUsage{}}
	if s.redis != nil {
		s.workers.Go(s.listen)
		s.workers.Go(s.keepPresence)
	}
	return s
}

func (s *usageStream) stop() {
	s.cancel()
	s.workers.Wait()
}

func offline() error {
	return platform.NewError(409, "Device is offline")
}

func (s *usageStream) screenPower(parent context.Context, owner, device string) (any, error) {
	ctx, cancel := context.WithTimeout(parent, screenPowerStatusTimeout+time.Second)
	defer cancel()
	r := usageRequestFrame{Owner: owner, Device: device, Request: uuid.NewString(), Screen: true}
	var value usageData
	var err error
	if s.g.online(owner, device) {
		value, err = s.local(ctx, r)
	} else {
		locations := s.markOnline(ctx, owner, []deviceStatus{{Device: Device{DeviceID: device}}})
		target := locations[device]
		if target == "" {
			return nil, offline()
		}
		value, err = s.remote(ctx, target, r)
	}
	return platform.JSON{"state": value.State}, err
}

func (s *usageStream) read(parent context.Context, owner, wanted string, interval time.Duration) (any, error) {
	ctx, cancel := context.WithTimeout(parent, accountUsageTimeout+5*time.Second)
	defer cancel()
	devices, err := s.g.statusesContext(ctx, owner)
	if err != nil {
		return nil, err
	}
	nodes := s.markOnline(ctx, owner, devices)
	for _, device := range devices {
		if !device.Online || wanted != "" && device.DeviceID != wanted || !slices.Contains(device.Capabilities, "account-usage") {
			continue
		}
		request := usageRequestFrame{Owner: owner, Device: device.DeviceID, Interval: int(interval / time.Second), Request: uuid.NewString()}
		if target := nodes[device.DeviceID]; target != "" && target != s.node {
			return s.remote(ctx, target, request)
		}
		return s.local(ctx, request)
	}
	return nil, offline()
}

// Only IDs are needed. Never load token or private-detail columns for this operation.
func (s *usageStream) accountIDs(ctx context.Context, owner string) ([]string, error) {
	var ids []string
	err := s.g.service.deps.DB.WithContext(ctx).Raw(`
SELECT "accountId" AS id FROM synced_accounts WHERE "ownerId"=? AND "deletedAt" IS NULL
UNION SELECT a."syncAccountId" FROM system_accounts a
JOIN system_account_bindings b ON b."systemAccountId"=a.id WHERE b."userId"=? ORDER BY id`, owner, owner).Scan(&ids).Error
	return ids, err
}

func (s *usageStream) local(ctx context.Context, r usageRequestFrame) (usageData, error) {
	if !s.g.online(r.Owner, r.Device) {
		return usageData{}, offline()
	}
	deps := s.g.service.deps
	user, err := deps.Updates.Principal(ctx, r.Owner)
	if err != nil {
		return usageData{}, err
	}
	if user == nil || user.ID != r.Owner {
		return usageData{}, platform.NewError(403, "Insufficient permission")
	}
	if ctx.Err() != nil {
		return usageData{}, ctx.Err()
	}
	if r.Screen {
		target := commandTarget{owner: r.Owner, id: r.Device, interactive: true, readOnly: true}
		if err := s.g.checkScreenPowerTarget(target); err != nil {
			return usageData{}, offline()
		}
		value, err, _ := s.flights.Do("screen:"+r.Owner+":"+r.Device, func() (any, error) {
			return s.g.readScreenState(ctx, target)
		})
		if err != nil {
			return usageData{}, err
		}
		return usageData{State: value.(string)}, nil
	}
	if !platform.HasPermissions(user, []string{"self.accounts.read"}, false) {
		return usageData{}, platform.NewError(403, "Insufficient permission")
	}
	device, err := s.g.service.owned(r.Owner, r.Device)
	if err != nil || !slices.Contains(device.Capabilities, "account-usage") {
		return usageData{}, offline()
	}
	key := r.Owner + ":" + r.Device
	result, err, _ := s.flights.Do(key, func() (any, error) {
		ids, err := s.accountIDs(ctx, r.Owner)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		last := s.recent[key]
		s.mu.Unlock()
		if time.Since(last.at) < time.Duration(r.Interval)*time.Second {
			return onlyCurrent(last.data, ids), nil
		}
		value := s.refresh(ctx, r, ids)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !s.g.online(r.Owner, r.Device) {
			return nil, offline()
		}
		// Exclude accounts removed while the PC was doing network I/O.
		ids, err = s.accountIDs(ctx, r.Owner)
		if err != nil {
			return nil, err
		}
		data := onlyCurrent(value, ids)
		s.mu.Lock()
		s.recent[key] = recentUsage{at: time.Now(), data: data}
		s.mu.Unlock()
		return data, nil
	})
	if err != nil {
		return usageData{}, err
	}
	return result.(usageData), nil
}

func onlyCurrent(data usageData, ids []string) usageData {
	selected := usageData{Accounts: []usageRow{}}
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	for _, row := range data.Accounts {
		if allowed[row.ID] && row.Usage != nil {
			selected.Accounts = append(selected.Accounts, row)
		}
	}
	return selected
}

func (s *usageStream) refresh(ctx context.Context, r usageRequestFrame, ids []string) usageData {
	values := make([]usageRow, len(ids))
	var group errgroup.Group
	group.SetLimit(4)
	for i, id := range ids {
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			if ctx.Err() != nil || len(id) == 0 || len(id) > 160 {
				return nil
			}
			responses := make(chan any, 1)
			s.g.enqueueUsage(r.Owner, r.Device, id, "refresh", func(value any, _ string) { responses <- value })
			select {
			case <-ctx.Done():
			case reply := <-responses:
				values[i] = usageRow{id, decodeUsage(reply)}
			}
			return nil
		})
	}
	_ = group.Wait()
	return usageData{Accounts: values}
}

func decodeUsage(reply any) *usageSummary {
	data, err := json.Marshal(reply)
	var payload struct {
		Usage *usageSummary `json:"usage"`
	}
	if err != nil || len(data) > 16384 || json.Unmarshal(data, &payload) != nil {
		return nil
	}
	return payload.Usage
}
