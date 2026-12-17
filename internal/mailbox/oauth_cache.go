package mailbox

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"time"
)

const (
	tokenSkew       = time.Minute
	tokenRetention  = 5 * time.Minute
	maxCachedGrants = 2048
)

// A new login or a change to the provider configuration must not inherit the
// previous session. Only fingerprints are retained for comparisons.
type mailboxIdentity struct{ owner, id string }

func (a account) identity() mailboxIdentity { return mailboxIdentity{a.OwnerID, a.ID} }

type tokenKey struct {
	account mailboxIdentity
	client  [32]byte
	refresh [32]byte
}

func (opts oauthSettings) tokenKey(a account, refresh string) tokenKey {
	fields := []string{a.Provider, a.Email, opts.token, opts.clientID, opts.secret, opts.redirect, opts.scopes}
	return tokenKey{a.identity(), sha256.Sum256([]byte(strings.Join(fields, "\x00"))), sha256.Sum256([]byte(refresh))}
}

type accessGrant struct {
	key     tokenKey
	rotated [32]byte
	ready   chan struct{}
	value   string
	err     error
	expires time.Time
	timer   *time.Timer
}

type accessTokens struct {
	mu     sync.Mutex
	grants map[mailboxIdentity]*accessGrant
}

type exchangeToken func(context.Context) (oauthTokens, error)

func (tokens oauthTokens) validUntil(start time.Time) time.Time {
	seconds := int64(tokens.ExpiresIn)
	if seconds <= int64(tokenSkew/time.Second) {
		return time.Time{}
	}
	seconds = min(seconds, int64((tokenRetention+tokenSkew)/time.Second))
	return start.Add(time.Duration(seconds)*time.Second - tokenSkew)
}

func (cache *accessTokens) access(ctx context.Context, key tokenKey, exchange exchangeToken) (string, error) {
	for ctx.Err() == nil {
		entry := cache.findOrStart(ctx, key, exchange)
		select {
		case <-ctx.Done():
			return "", unavailable()
		case <-entry.ready:
			// During rotation, a request may have already read the new refresh token from the DB.
			if entry.key != key && entry.rotatedKey() != key {
				continue
			}
			return entry.value, entry.err
		}
	}
	return "", unavailable()
}

func (cache *accessTokens) findOrStart(ctx context.Context, key tokenKey, exchange exchangeToken) *accessGrant {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if prev := cache.grants[key.account]; prev != nil {
		if prev.timer == nil || ((prev.key == key || prev.rotatedKey() == key) && time.Now().Before(prev.expires)) {
			return prev
		}
		prev.timer.Stop()
	}
	if cache.grants == nil {
		cache.grants = make(map[mailboxIdentity]*accessGrant)
	}
	entry := &accessGrant{key: key, ready: make(chan struct{})}
	cache.grants[key.account] = entry
	// Cancelling one preview must not abort a refresh shared with the inbox or interrupt token rotation.
	go cache.load(context.WithoutCancel(ctx), entry, exchange)
	return entry
}

func (g *accessGrant) rotatedKey() tokenKey {
	key := g.key
	if g.rotated != ([32]byte{}) {
		key.refresh = g.rotated
	}
	return key
}

func (cache *accessTokens) load(parent context.Context, entry *accessGrant, exchange exchangeToken) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	tokens, err := exchange(ctx)
	id := entry.key.account
	cache.mu.Lock()
	defer cache.mu.Unlock()
	defer close(entry.ready)
	if cache.grants[id] != entry {
		entry.err = changed()
		return
	}
	entry.err = err
	if err == nil {
		entry.value = tokens.Access
		entry.expires = tokens.validUntil(start)
		if tokens.Refresh != "" {
			entry.rotated = sha256.Sum256([]byte(tokens.Refresh))
		}
	}
	ttl := time.Until(entry.expires)
	if ttl <= 0 || len(cache.grants) > maxCachedGrants {
		delete(cache.grants, id)
		return
	}
	entry.timer = time.AfterFunc(ttl, func() {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.grants[id] == entry {
			delete(cache.grants, id)
		}
	})
}

func (cache *accessTokens) invalidate(id mailboxIdentity) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if entry := cache.grants[id]; entry != nil {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		delete(cache.grants, id)
	}
}
