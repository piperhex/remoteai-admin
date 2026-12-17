package mailbox

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuthRefreshSharesFlightAndRotatedGrant(t *testing.T) {
	var cache accessTokens
	var calls atomic.Int32
	key := oauthSettings{}.tokenKey(poolAccount, "refresh")
	defer cache.invalidate(key.account)
	started, finish := make(chan struct{}), make(chan struct{})
	exchange := func(ctx context.Context) (oauthTokens, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-ctx.Done():
			return oauthTokens{}, ctx.Err()
		case <-finish:
			return oauthTokens{Access: "access", Refresh: "rotated", ExpiresIn: 3600}, nil
		}
	}
	cancelled, cancel := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() {
		_, err := cache.access(cancelled, key, exchange)
		left <- err
	}()
	<-started
	var readers sync.WaitGroup
	for range 12 {
		readers.Go(func() {
			if token, err := cache.access(t.Context(), key, exchange); err != nil || token != "access" {
				t.Error("shared refresh failed", err)
			}
		})
	}
	cancel()
	if err := <-left; err == nil {
		t.Fatal("cancelled caller kept waiting")
	}
	close(finish)
	readers.Wait()
	current := oauthSettings{}.tokenKey(poolAccount, "rotated")
	if v, err := cache.access(t.Context(), current, exchange); v != "access" || err != nil || calls.Load() != 1 {
		t.Fatal("refresh token rotation triggered another exchange", err, calls.Load())
	}
}

func TestOAuthGrantIsolationAndRetirement(t *testing.T) {
	var cache accessTokens
	var calls atomic.Int32
	exchange := func(context.Context) (oauthTokens, error) {
		calls.Add(1)
		return oauthTokens{Access: "access", ExpiresIn: 180}, nil
	}
	opts := oauthSettings{clientID: "client", secret: "first"}
	key := opts.tokenKey(poolAccount, "refresh")
	defer cache.invalidate(key.account)
	read := func(k tokenKey, want int32) {
		t.Helper()
		if _, err := cache.access(t.Context(), k, exchange); err != nil || calls.Load() != want {
			t.Fatal("unexpected reuse or exchange count", err, calls.Load(), want)
		}
	}
	read(key, 1)
	read(key, 1)
	another := key
	another.account.owner = "bob"
	defer cache.invalidate(another.account)
	read(another, 2)
	read(opts.tokenKey(poolAccount, "other-login"), 3)
	opts.secret = "rotated"
	key = opts.tokenKey(poolAccount, "other-login")
	read(key, 4)
	cache.mu.Lock()
	cache.grants[key.account].expires = time.Now().Add(-time.Second)
	cache.mu.Unlock()
	read(key, 5)
	cache.invalidate(key.account)
	read(key, 6)
}

func TestOAuthGrantNeverReusesFailureOrUnknownLifetime(t *testing.T) {
	var cache accessTokens
	key := oauthSettings{}.tokenKey(poolAccount, "refresh")
	exchange := func(context.Context) (oauthTokens, error) { return oauthTokens{}, unavailable() }
	if _, err := cache.access(t.Context(), key, exchange); err == nil {
		t.Fatal("failed exchange was accepted")
	}
	for _, raw := range []string{"null", "0", "20", "60", "-1", "false", `"invalid"`, "1e999"} {
		value := "fresh" + raw
		got, err := cache.access(t.Context(), key, func(context.Context) (oauthTokens, error) {
			var tokens oauthTokens
			err := json.Unmarshal([]byte(`{"expires_in":`+raw+`}`), &tokens)
			tokens.Access = value
			return tokens, err
		})
		if err != nil || got != value {
			t.Fatal("expired grant reused", err)
		}
	}
	now := time.Now()
	for lifetime, expected := range map[string]time.Duration{`"180"`: 2 * time.Minute, "3600": tokenRetention} {
		var tokens oauthTokens
		if err := json.Unmarshal([]byte(`{"expires_in":`+lifetime+`}`), &tokens); err != nil {
			t.Fatal(err)
		}
		if got := tokens.validUntil(now).Sub(now); got != expected {
			t.Fatalf("grant %q retained for %v, want %v", lifetime, got, expected)
		}
	}
}

func TestOAuthGrantCannotReturnAfterUnlink(t *testing.T) {
	var cache accessTokens
	key := oauthSettings{}.tokenKey(poolAccount, "refresh")
	_, err := cache.access(t.Context(), key, func(context.Context) (oauthTokens, error) {
		cache.invalidate(key.account)
		return oauthTokens{Access: "late", ExpiresIn: 7200}, nil
	})
	if err == nil {
		t.Fatal("retired token refreshed after disconnect")
	}
}
