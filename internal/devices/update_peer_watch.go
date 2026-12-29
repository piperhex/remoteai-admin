package devices

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/piperhex/remoteai-admin/internal/updatesharing"
)

// A notice is only a hint. A fresh find still checks the policy, rate limit,
// pair exclusion and available slots before creating a transfer grant.
type availabilityChange struct {
	Seed     sharedUpdateSeed
	Previous *sharedUpdateSeed `json:",omitempty"`
	Released string            `json:",omitempty"`
}

func (change availabilityChange) newSource() bool {
	old, seed := change.Previous, change.Seed
	if old == nil || old.OwnOnly && !seed.OwnOnly || !old.Ranges && seed.Ranges || old.Protocol < 2 && seed.Protocol >= 2 {
		return true
	}
	for _, id := range seed.Artifacts {
		if !slices.Contains(old.Artifacts, id) {
			return true
		}
	}
	return false
}

type updateWatch struct {
	client             *peer
	receiver           sharedUpdateSeed
	artifact           string
	own, multi, refill bool
	protocol           int
	until, next        time.Time
	due, expiry        *time.Timer
	pending            map[string]bool
	rescan             bool
	except             string
}

type updateWatchSet struct {
	mu      sync.Mutex
	items   map[*peer]*updateWatch
	service *Service
	check   func(context.Context, *updateWatch, updateFilter) bool
	slots   chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
}

type updateFilter struct {
	changed map[string]bool
	rescan  bool
	except  string
	scope   string
}

func newUpdateWatchSet(service *Service, check func(context.Context, *updateWatch, updateFilter) bool) *updateWatchSet {
	ctx, cancel := context.WithCancel(context.Background())
	return &updateWatchSet{ctx: ctx, cancel: cancel, items: map[*peer]*updateWatch{}, service: service, check: check, slots: make(chan struct{}, 32)}
}

func (b *updateWatchSet) stop() {
	b.cancel()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, watch := range b.items {
		b.remove(watch)
	}
}

func (b *updateWatchSet) remove(w *updateWatch) {
	if w == nil || b.items[w.client] != w {
		return
	}
	delete(b.items, w.client)
	if w.due != nil {
		w.due.Stop()
	}
	w.expiry.Stop()
}

func (b *updateWatchSet) forget(client *peer) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.remove(b.items[client])
}

func (b *updateWatchSet) register(client *peer, receiver sharedUpdateSeed, expires time.Time, message platform.JSON, next time.Time, catchup bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	catchup = catchup && b.items[client] == nil
	b.remove(b.items[client])
	watch, _ := message["watch"].(bool)
	artifact, _ := message["artifact"].(string)
	request, _ := message["requestId"].(string)
	if !watch || request == "" || len(request) > 80 || !validUpdateArtifact(artifact) || client.closed.Load() || b.ctx.Err() != nil {
		return
	}
	until := time.Now().Add(updateTransferLifetime)
	if !expires.IsZero() && expires.Before(until) {
		until = expires
	}
	if !until.After(time.Now()) {
		return
	}
	own, _ := message["ownOnly"].(bool)
	count, _ := message["maxPeers"].(float64)
	protocol, _ := message["packageProtocol"].(float64)
	refill, _ := message["refill"].(bool)
	w := &updateWatch{client: client, receiver: receiver, artifact: artifact, own: own, multi: count >= 2,
		protocol: int(protocol), refill: refill, until: until, next: next, pending: map[string]bool{}}
	b.items[client] = w
	w.expiry = time.AfterFunc(time.Until(until), func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.remove(w)
	})
	// A reconnect during the existing 10 s find window can miss an advertisement.
	// Check once at the end of that window instead of asking the client to poll.
	if catchup {
		w.rescan = true
		b.schedule(w)
	}
}

func (w *updateWatch) accepts(seed sharedUpdateSeed) bool {
	return seed.Endpoint != w.receiver.Endpoint && (!(w.own || seed.OwnOnly) || seed.Owner == w.receiver.Owner) &&
		(!w.multi || seed.Ranges) && (w.protocol < 2 || seed.Protocol >= 2) && slices.Contains(seed.Artifacts, w.artifact)
}

func (f updateFilter) allows(w *updateWatch, seed sharedUpdateSeed) bool {
	return (f.changed[seed.Endpoint] || f.rescan && seed.Endpoint != f.except) &&
		(f.scope != updatesharing.Own || w.receiver.Owner == seed.Owner) && w.accepts(seed)
}

func (b *updateWatchSet) changed(change availabilityChange) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range b.items {
		if change.Released == w.receiver.Endpoint {
			w.rescan = true
			w.except = change.Seed.Endpoint
		} else if w.accepts(change.Seed) && (change.Previous == nil || !w.accepts(*change.Previous)) {
			if len(w.pending) < 128 {
				w.pending[change.Seed.Endpoint] = true
			} else {
				w.rescan = true
			}
		} else {
			continue
		}
		b.schedule(w)
	}
}

// Coalesce multiple eligible advertising PCs while the receiver is rate limited.
func (b *updateWatchSet) schedule(w *updateWatch) {
	if w.due == nil {
		w.due = time.AfterFunc(max(25*time.Millisecond, time.Until(w.next)), func() { b.dispatch(w) })
	}
}

func (b *updateWatchSet) dispatch(w *updateWatch) {
	b.mu.Lock()
	if b.items[w.client] != w || !time.Now().Before(w.until) || w.client.closed.Load() {
		b.remove(w)
		b.mu.Unlock()
		return
	}
	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	default:
		w.due = time.AfterFunc(250*time.Millisecond, func() { b.dispatch(w) })
		b.mu.Unlock()
		return
	}
	filter := updateFilter{changed: w.pending, rescan: w.rescan, except: w.except, scope: updatesharing.Everyone}
	w.pending, w.rescan, w.except = map[string]bool{}, false, ""
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(b.ctx, 3*time.Second)
	defer cancel()
	valid := b.authorize(ctx, w, &filter) && b.check(ctx, w, filter)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.items[w.client] != w {
		return
	}
	w.due = nil
	if valid && time.Now().Before(w.until) && !w.client.closed.Load() {
		w.next = time.Now().Add(updateFindInterval)
		w.client.send(platform.JSON{"type": "update-peer-available", "artifact": w.artifact}, nil)
	}
	if len(w.pending) > 0 || w.rescan {
		b.schedule(w)
	}
}

func (b *updateWatchSet) authorize(ctx context.Context, w *updateWatch, filter *updateFilter) bool {
	if b.service == nil || b.service.deps.DB == nil {
		return true
	}
	deps := b.service.deps
	if principal := deps.Updates.Principal; principal != nil {
		user, err := principal(ctx, w.receiver.Owner)
		if err != nil || user == nil || user.ID != w.receiver.Owner {
			return false
		}
	}
	settings, err := updatesharing.Read(deps.DB.WithContext(ctx))
	filter.scope = settings.Scope
	return err == nil && settings.Scope != updatesharing.Off
}

func localSeed(entry updateSeed) sharedUpdateSeed {
	return sharedUpdateSeed{Endpoint: entry.key, Owner: entry.owner, Artifacts: entry.artifacts,
		Ranges: entry.ranges, OwnOnly: entry.ownOnly, Protocol: entry.protocol}
}

func (g *ControlGateway) locallyAvailable(ctx context.Context, w *updateWatch, filter updateFilter) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	session, ok := g.sessions[w.client]
	if !ok || session.owner != w.receiver.Owner || w.client.serviceHost.Load() ||
		session.kind == "device" && g.sockets[w.receiver.Endpoint] != w.client || ctx.Err() != nil {
		return false
	}
	t := g.updatePeers
	if len(t.transfers) >= maxUpdateTransfers || time.Since(t.accountFind[w.receiver.Endpoint]) < updateFindInterval ||
		t.refillCapacity(w.client, w.artifact, platform.JSON{"refill": w.refill, "packageProtocol": float64(w.protocol)}) == 0 {
		return false
	}
	for _, client := range t.selectSeeds(w.client, w.artifact, w.receiver.Owner, 1) {
		seed := t.seeds[client]
		if time.Now().Before(seed.expires) && filter.allows(w, localSeed(seed)) &&
			!time.Now().Before(t.failed[w.receiver.Endpoint+"|"+seed.key]) && g.sockets[seed.key] == client {
			return true
		}
	}
	return false
}
