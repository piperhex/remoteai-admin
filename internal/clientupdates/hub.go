// Package clientupdates multiplexes public and owner-scoped snapshots. There
// is one worker per active data source, never one polling loop per socket.
package clientupdates

import (
	"context"
	"crypto/sha256"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

const Path = "/api/v1/client-updates"
const AdminPath = "/api/v1/admin-updates"

var directories = []string{"notes", "boards", "workbooks", "mind-maps", "ssh-profiles", "official-usage"}

type Hub struct {
	ctx          context.Context
	cancel       context.CancelFunc
	sources      *platform.ClientUpdates
	broker       *redis.Client
	instance     string
	publishQueue chan event
	overflow     atomic.Bool
	connections  chan struct{}
	mu           sync.Mutex
	feeds        map[string]map[feedKey]*feed
	owners       map[string]int
	workers      sync.WaitGroup
	principals   singleflight.Group
	revocations  revocations
}

type feedKey struct {
	name     string
	traffic  platform.TrafficQuery
	device   string
	session  string
	embedded bool
}

type feed struct {
	hub      *Hub
	ctx      context.Context
	cancel   context.CancelFunc
	key      feedKey
	owner    string
	wake     chan struct{}
	members  map[*subscription]bool
	public   encoded
	cachedAt time.Time
}

type subscription struct {
	view           platform.AccountView
	feed           *feed
	client         *client
	hidden         bool
	after, offered map[string]string
	dirty          map[string]bool
	interval       time.Duration
	last           [sha256.Size]byte
}

func New(deps *platform.Dependencies) *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	h := &Hub{ctx: ctx, cancel: cancel, sources: &deps.Updates, broker: deps.Redis,
		connections: make(chan struct{}, 8192),
		instance:    uuid.NewString(), publishQueue: make(chan event, 512),
		feeds: map[string]map[feedKey]*feed{}, owners: map[string]int{}}
	deps.Updates.Changed = h.publish
	deps.Updates.RevokeSession = h.revoke
	deps.Updates.Close = h.close
	return h
}

func (h *Hub) Register(router *gin.Engine) {
	router.GET(Path, h.serve)
	router.GET(AdminPath, h.serve)
	if h.broker != nil {
		h.startBroker()
	}
}

func (h *Hub) close() {
	h.mu.Lock()
	h.cancel()
	h.mu.Unlock()
	h.workers.Wait()
}

func (h *Hub) add(cl *client, topics []string, msg request) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil || cl.owner != "" && h.owners[cl.owner] >= maxSubscriptions {
		return false
	}
	if h.revocations.contains(cl.session) {
		return false
	}
	h.owners[cl.owner]++
	// One authoritative account check per active user, even for a connection
	// which does not display its profile. Never expose an implicit subscription.
	hidden := cl.owner != "" && !slices.Contains(topics, "profile")
	if hidden {
		topics = append(topics, "profile")
	}
	for _, name := range topics {
		owner, key := cl.owner, feedKey{name: name}
		if publicTopic(name) {
			owner = ""
		}
		sub := &subscription{client: cl}
		switch name {
		case "profile":
			sub.hidden = hidden
		case "mailbox":
			sub.after = msg.After
		case "directories":
			sub.dirty = map[string]bool{}
			sub.mark(directories)
		case "accounts", "web-accounts", "native-accounts":
			key.name = "accounts"
			sub.view.Topic = name
			if name == "accounts" {
				sub.view.DeviceID = msg.DeviceID
			}
		case "screen-power":
			key.device = msg.DeviceID
		case "oauth":
			key.session, key.embedded = msg.SessionID, msg.Embedded
		case "admin-official-oauth":
			key.session = msg.SessionID
		case "admin-traffic":
			key.traffic = msg.Traffic
		case "admin-traffic-user":
			key.traffic = msg.TrafficUser
		case "account-usage":
			key.device = msg.UsageDeviceID
			sub.interval = time.Duration(msg.UsageRefreshSeconds) * time.Second
		}
		if h.feeds[owner] == nil {
			h.feeds[owner] = map[feedKey]*feed{}
		}
		f := h.feeds[owner][key]
		if f == nil {
			ctx, cancel := context.WithCancel(h.ctx)
			f = &feed{hub: h, ctx: ctx, cancel: cancel, owner: owner, key: key, wake: make(chan struct{}, 1), members: map[*subscription]bool{}}
			h.feeds[owner][key] = f
			h.workers.Go(f.run)
		}
		sub.feed = f
		f.members[sub] = true
		cl.subs = append(cl.subs, sub)
		if publicTopic(name) && time.Since(f.cachedAt) < time.Minute {
			cl.send(f.public.data)
			sub.last = f.public.hash
			continue
		}
		f.signal()
	}
	return true
}

func (h *Hub) remove(cl *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.owners[cl.owner]--
	if h.owners[cl.owner] == 0 {
		delete(h.owners, cl.owner)
	}
	for _, sub := range cl.subs {
		f := sub.feed
		delete(f.members, sub)
		if len(f.members) == 0 {
			f.cancel()
			delete(h.feeds[f.owner], f.key)
			if len(h.feeds[f.owner]) == 0 {
				delete(h.feeds, f.owner)
			}
		}
	}
}

func (h *Hub) ack(cl *client, values map[string]string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sub := range cl.subs {
		if sub.feed.key.name != "mailbox" || sub.after == nil {
			continue
		}
		// Ignore stale or forged cursors. A client may only advance up to
		// the exact per-account cursor offered to that connection.
		next := maps.Clone(sub.after)
		for account, cursor := range values {
			if cursor != "" && sub.offered[account] == cursor {
				next[account] = cursor
			}
		}
		if len(next) > 32 {
			for id := range next {
				if sub.offered[id] == "" {
					delete(next, id)
				}
			}
		}
		sub.after = next
		return true
	}
	return false
}

func (s *subscription) mark(names []string) {
	for _, name := range names {
		if slices.Contains(directories, name) {
			s.dirty[name] = true
		}
	}
}

func (f *feed) signal() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *feed) run() {
	var tick <-chan time.Time
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-f.wake:
			// Coalesce transaction bursts, retaining a signal arriving during a read.
			select {
			case <-f.ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			select {
			case <-f.wake:
			default:
			}
		case <-tick:
		}
		delay := f.refresh()
		tick = nil
		if delay > 0 {
			tick = time.After(delay)
		}
	}
}
