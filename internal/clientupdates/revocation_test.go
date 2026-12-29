package clientupdates

import (
	"context"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
)

func TestRevocationDuringBrokerOutage(t *testing.T) {
	broker := redis.NewClient(&redis.Options{Addr: "127.0.0.1:16380"})
	if err := broker.Close(); err != nil {
		t.Fatal(err)
	}
	deps := &platform.Dependencies{Redis: broker}
	owner, session := uuid.NewString(), uuid.NewString()
	deps.Updates.Authenticate = func(context.Context, string) (*platform.Principal, time.Time, string, error) {
		return &platform.Principal{ID: owner}, time.Now().Add(time.Minute), session, nil
	}
	h := New(deps)
	defer h.close()
	r := gin.New()
	r.GET(Path, h.serve)
	f := fixture{hub: h, server: httptest.NewServer(r)}
	defer f.server.Close()
	msg := request{Type: "subscribe", Topics: []string{"profile"}, AccessToken: "fixture"}
	expectClose(t, f.connect(t, msg, ""), websocket.CloseInternalServerErr)
	h.revoke(owner, session, time.Minute)
	expectClose(t, f.connect(t, msg, ""), 4001)
	key := revocationKey(owner, session)
	if !h.revocations.contains(key) || h.revocations.contains(revocationKey(owner, uuid.NewString())) {
		t.Fatal("local session invalidation failed")
	}
	h.revocations.mu.Lock()
	_, pending := h.revocations.pending[key]
	h.revocations.mu.Unlock()
	if !pending {
		t.Fatal("lost pending invalidation")
	}
}

func TestRevocationRetryExpiresOnBroker(t *testing.T) {
	if os.Getenv("CLIENT_UPDATES_TEST") != "1" {
		t.Skip("CLIENT_UPDATES_TEST=1 requires isolated local Redis")
	}
	broker := redis.NewClient(&redis.Options{Addr: "127.0.0.1:16380", DB: 13})
	defer broker.Close()
	h := New(&platform.Dependencies{Redis: broker})
	defer h.close()
	key := revocationKey(uuid.NewString(), uuid.NewString())
	h.revocations.record(key, time.Now().Add(time.Minute), true)
	if err := h.flushRevocations(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer broker.Del(context.Background(), key)
	if ttl, err := broker.PTTL(t.Context(), key).Result(); err != nil || ttl <= 0 || ttl > time.Minute || len(h.revocations.pending) != 0 {
		t.Fatalf("revocation not persisted with correct expiry: %v %v", ttl, err)
	}
}
