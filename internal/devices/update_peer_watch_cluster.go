package devices

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

const updateAvailabilityTopic = updateRedisPrefix + "availability"

func (c *updatePeerCluster) publishAvailability(ctx context.Context, change availabilityChange) {
	data, err := json.Marshal(change)
	if err == nil {
		c.redis.Publish(ctx, updateAvailabilityTopic, data)
	}
}

func updateWatchKey(endpoint string) string { return updateRedisPrefix + "watch:" + endpoint }

func (c *updatePeerCluster) watch(ctx context.Context, client *peer, receiver sharedUpdateSeed, expires time.Time,
	message platform.JSON, rateKey string, allowed bool) {
	if watch, _ := message["watch"].(bool); !watch {
		c.watches.forget(client)
		return
	}
	delay := updateFindInterval
	if !allowed {
		ttl, err := c.redis.PTTL(ctx, rateKey).Result()
		if err != nil {
			return
		}
		delay = max(0, ttl)
	}
	// A login on another instance supersedes this endpoint's old watcher.
	if err := c.redis.Set(ctx, updateWatchKey(receiver.Endpoint), receiver.Generation, updateTransferLifetime).Err(); err != nil {
		return
	}
	c.watches.register(client, receiver, expires, message, time.Now().Add(delay+25*time.Millisecond), !allowed)
}

func (c *updatePeerCluster) remotelyAvailable(ctx context.Context, w *updateWatch, filter updateFilter) bool {
	c.mu.Lock()
	endpoint, active := c.endpoints[w.client]
	c.mu.Unlock()
	if !active || endpoint.seed.Generation != w.receiver.Generation || w.client.serviceHost.Load() || !c.ready.Load() {
		return false
	}
	receiver := w.receiver
	rateKey := updateRedisPrefix + "find:" + updateIdentity(receiver.Owner, receiver.Device)
	minScore := strconv.FormatInt(time.Now().UnixMilli(), 10)
	key := updateReceiverSlots(receiver.Endpoint)
	pipe := c.redis.Pipeline()
	latest := pipe.Get(ctx, updateWatchKey(receiver.Endpoint))
	recent := pipe.Exists(ctx, rateKey)
	activeTransfers := pipe.ZCount(ctx, updateRedisPrefix+"transfers", minScore, "+inf")
	pipe.ZRemRangeByScore(ctx, key, "-inf", minScore)
	_, err := pipe.Exec(ctx)
	if err != nil || latest.Val() != receiver.Generation || recent.Val() != 0 || activeTransfers.Val() >= maxUpdateTransfers {
		return false
	}
	opts := platform.JSON{"refill": w.refill, "packageProtocol": float64(w.protocol)}
	if c.refillCapacity(ctx, key, w.artifact, opts) == 0 {
		return false
	}
	seeds, err := c.candidates(ctx, w.artifact, receiver.Owner)
	if err != nil {
		return false
	}
	for _, seed := range seeds {
		if !filter.allows(w, seed) {
			continue
		}
		lease := sharedUpdateLease{Seed: seed, Receiver: receiver}
		check := c.redis.Pipeline()
		blocked := check.Exists(ctx, updateFailureKey(receiver, seed), updatePairKey(lease))
		uploads := check.ZCount(ctx, updateSeedSlots(seed), minScore, "+inf")
		if _, err := check.Exec(ctx); err == nil && blocked.Val() == 0 && uploads.Val() < maxUpdateUploads {
			return true
		}
	}
	return false
}
