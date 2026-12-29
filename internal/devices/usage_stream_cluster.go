package devices

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const usageChannel = "remoteai:client-usage:v1:"
const presenceTTL = 75 * time.Second

type usageRequestFrame struct {
	Owner    string `json:"owner"`
	Device   string `json:"device"`
	Interval int    `json:"interval"`
	Request  string `json:"request"`
	Screen   bool   `json:"screen,omitempty"`
}

func location(owner, device string) string { return usageChannel + "device:" + owner + ":" + device }

var removePresence = redis.NewScript(`if redis.call("get",KEYS[1]) == ARGV[1] then return redis.call("del",KEYS[1]) end return 0`)

func (s *usageStream) presence(owner, device string, online bool) {
	if !online {
		s.mu.Lock()
		delete(s.recent, owner+":"+device)
		s.mu.Unlock()
	}
	if s.redis == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, time.Second)
	defer cancel()
	key := location(owner, device)
	if online {
		s.redis.Set(ctx, key, s.node, presenceTTL)
	} else if !s.g.online(owner, device) {
		removePresence.Run(ctx, s.redis, []string{key}, s.node)
	}
}

func (s *usageStream) keepPresence() {
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
			pipe := s.redis.Pipeline()
			s.g.mu.Lock()
			for key, client := range s.g.sockets {
				if !client.closed.Load() {
					pipe.Set(s.ctx, usageChannel+"device:"+key, s.node, presenceTTL)
				}
			}
			s.g.mu.Unlock()
			if pipe.Len() != 0 {
				ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
				_, _ = pipe.Exec(ctx)
				cancel()
			}
		}
	}
}

func (s *usageStream) markOnline(ctx context.Context, owner string, devices []deviceStatus) map[string]string {
	if len(devices) == 0 || s.redis == nil {
		return nil
	}
	keys := make([]string, len(devices))
	for i, device := range devices {
		keys[i] = location(owner, device.DeviceID)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	values, err := s.redis.MGet(ctx, keys...).Result()
	if err != nil {
		return nil
	}
	nodes := map[string]string{}
	for i, value := range values {
		node, _ := value.(string)
		if node != "" && node != s.node && uuid.Validate(node) == nil && !devices[i].Online {
			devices[i].Online = true
			nodes[devices[i].DeviceID] = node
		}
	}
	return nodes
}

// Requests and allowlisted usage summaries are transient. They never contain
// access tokens, private account records, untrusted command names or URLs.
func (s *usageStream) remote(ctx context.Context, node string, r usageRequestFrame) (usageData, error) {
	var data usageData
	sub := s.redis.Subscribe(ctx, usageChannel+"reply:"+r.Request)
	defer sub.Close()
	if _, err := sub.Receive(ctx); err != nil {
		return data, err
	}
	payload, _ := json.Marshal(r)
	n, err := s.redis.Publish(ctx, usageChannel+"request:"+node, payload).Result()
	if err != nil {
		return data, err
	}
	if n == 0 {
		return data, offline()
	}
	select {
	case <-ctx.Done():
		return data, ctx.Err()
	case msg := <-sub.Channel():
		if msg == nil || len(msg.Payload) > 4<<20 || json.Unmarshal([]byte(msg.Payload), &data) != nil {
			return data, errors.New("usage summary unavailable")
		}
		if r.Screen && !validScreenPowerAction(data.State) || !r.Screen && data.Accounts == nil {
			return data, offline()
		}
		return data, nil
	}
}

func (s *usageStream) listen() {
	sub := s.redis.Subscribe(s.ctx, usageChannel+"request:"+s.node)
	defer sub.Close()
	changes := sub.Channel()
	slots := make(chan struct{}, 32)
	for {
		select {
		case <-s.ctx.Done():
			return
		case msg, ok := <-changes:
			if !ok {
				return
			}
			var r usageRequestFrame
			if len(msg.Payload) > 1024 || json.Unmarshal([]byte(msg.Payload), &r) != nil || !r.Screen && r.Interval < 60 ||
				r.Interval > 86400 || uuid.Validate(r.Request) != nil || !deviceIDPattern.MatchString(r.Device) {
				continue
			}
			select {
			case slots <- struct{}{}:
				s.workers.Go(func() {
					defer func() { <-slots }()
					ctx, cancel := context.WithTimeout(s.ctx, accountUsageTimeout)
					defer cancel()
					value, _ := s.local(ctx, r)
					reply, _ := json.Marshal(value)
					s.redis.Publish(ctx, usageChannel+"reply:"+r.Request, reply)
				})
			default:
				s.redis.Publish(s.ctx, usageChannel+"reply:"+r.Request, "{}")
			}
		}
	}
}
