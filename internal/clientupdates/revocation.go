package clientupdates

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Logout is scoped to one login, including its refresh-token rotations. Redis
// receives a digest and expiry only. Older tokens have no sid and retain their
// original user, permission and expiry checks.
type revocations struct {
	mu             sync.Mutex
	local, pending map[string]time.Time
	pruned         time.Time
}

func revocationKey(owner, session string) string {
	hash := sha256.Sum256([]byte(owner + "\x00" + session))
	return "remoteai:client-updates:revoked:" + hex.EncodeToString(hash[:])
}

func (r *revocations) contains(key string) bool {
	if key == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Before(r.local[key])
}

func (r *revocations) record(key string, expires time.Time, remote bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.local == nil {
		r.local = map[string]time.Time{}
		r.pending = map[string]time.Time{}
	}
	if time.Since(r.pruned) >= time.Minute {
		r.pruned = time.Now()
		for key, until := range r.local {
			if !until.After(r.pruned) {
				delete(r.local, key)
				delete(r.pending, key)
			}
		}
	}
	if r.local[key].Before(expires) {
		r.local[key] = expires
	}
	if remote {
		r.pending[key] = r.local[key]
	}
}

func (h *Hub) revoke(owner, session string, lifetime time.Duration) {
	key := revocationKey(owner, session)
	h.revocations.record(key, time.Now().Add(lifetime), h.broker != nil)
	h.mu.Lock()
	if profile := h.feeds[owner][feedKey{name: "profile"}]; profile != nil {
		for sub := range profile.members {
			if sub.client.session == key {
				go sub.client.close(4001)
			}
		}
	}
	h.mu.Unlock()
	if h.broker != nil {
		ctx, cancel := context.WithTimeout(h.ctx, time.Second)
		// The publisher retries pending writes if the broker was unavailable.
		_ = h.flushRevocations(ctx)
		cancel()
		h.publish(owner, "profile")
	}
}

func (h *Hub) flushRevocations(ctx context.Context) error {
	r := &h.revocations
	r.mu.Lock()
	pending := maps.Clone(r.pending)
	r.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	pipe := h.broker.Pipeline()
	for key, expiry := range pending {
		if ttl := time.Until(expiry); ttl > 0 {
			pipe.Set(ctx, key, "1", ttl)
		}
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, expiry := range pending {
		if r.pending[key] == expiry {
			delete(r.pending, key)
		}
	}
	return nil
}

// Batch all active sessions for a user. A transient broker failure rejects
// new authenticated connections with a transport error, never a token error.
// Existing connections retain their local checks until broker recovery.
func (h *Hub) verifySessions(clients []*client, opening bool) bool {
	if len(clients) == 0 {
		return true
	}
	var keys []string
	current := map[string][]*client{}
	valid := true
	for _, cl := range clients {
		if h.revocations.contains(cl.session) {
			valid = false
			cl.close(4001)
			continue
		}
		if len(current[cl.session]) == 0 {
			keys = append(keys, cl.session)
		}
		current[cl.session] = append(current[cl.session], cl)
	}
	if len(keys) == 0 || h.broker == nil {
		return valid
	}
	ctx, cancel := context.WithTimeout(h.ctx, time.Second)
	defer cancel()
	flags, err := h.broker.MGet(ctx, keys...).Result()
	if err != nil {
		if opening {
			for _, cl := range clients {
				cl.close(websocket.CloseInternalServerErr)
			}
			return false
		}
		return valid
	}
	for i, flag := range flags {
		if flag == nil {
			continue
		}
		valid = false
		for _, cl := range current[keys[i]] {
			h.revocations.record(cl.session, cl.expires, false)
			cl.close(4001)
		}
	}
	return valid
}
