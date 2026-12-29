package devices

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func watchedFind(artifact string) platform.JSON {
	return platform.JSON{"type": "update-peer-find", "watch": true, "artifact": artifact, "requestId": uuid.NewString(),
		"maxPeers": float64(3), "packageProtocol": float64(2), "refill": true}
}

func watchedAdvertisement(artifact string, own bool) platform.JSON {
	return platform.JSON{"type": "update-peer-advertise", "artifacts": []any{artifact}, "ownOnly": own, "ranges": true, "packageProtocol": float64(2)}
}

func finishWatchCooldown(t *testing.T, book *updateWatchSet, client *peer) {
	t.Helper()
	book.mu.Lock()
	defer book.mu.Unlock()
	w := book.items[client]
	if w == nil {
		t.Fatal("missing watch")
	}
	w.next = time.Now().Add(-time.Second)
	if w.due != nil {
		w.due.Reset(time.Millisecond)
	}
}

func expectAvailability(t *testing.T, client *peer, artifact string) {
	t.Helper()
	frame := clusterFrame(t, client)
	if len(frame) != 2 || frame["type"] != "update-peer-available" || frame["artifact"] != artifact {
		t.Fatal("availability leaked metadata or named the wrong package")
	}
}

func localWatchCooldown(t *testing.T, g *ControlGateway, client *peer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	session := g.sessions[client]
	delete(g.updatePeers.accountFind, session.owner+":"+session.device)
	finishWatchCooldown(t, g.updatePeers.watches, client)
}

func TestUpdateWatchCoalescesDuringCooldownAndIgnoresHeartbeats(t *testing.T) {
	g, seed, receiver := updatePeersFixture()
	book := g.updatePeers.watches
	t.Cleanup(book.stop)
	artifact := strings.Repeat("a", 64)
	g.receiveUpdatePeer(receiver, g.sessions[receiver], watchedFind(artifact))
	if updateFrame(t, receiver)["type"] != "update-peer-unavailable" {
		t.Fatal("missing negative response")
	}
	g.receiveUpdatePeer(seed, g.sessions[seed], watchedAdvertisement(artifact, true))
	book.mu.Lock()
	if book.items[receiver].due != nil {
		t.Error("private advertisement woke another account")
	}
	book.mu.Unlock()
	for range 4 {
		g.receiveUpdatePeer(seed, g.sessions[seed], watchedAdvertisement(artifact, false))
	}
	book.mu.Lock()
	w := book.items[receiver]
	if len(w.pending) != 1 || w.due == nil || time.Until(w.next) < 8*time.Second || len(receiver.queue) != 0 {
		t.Error("missed or premature capacity notification")
	}
	book.mu.Unlock()
	localWatchCooldown(t, g, receiver)
	expectAvailability(t, receiver, artifact)
	g.receiveUpdatePeer(seed, g.sessions[seed], watchedAdvertisement(artifact, false))
	book.mu.Lock()
	if w.due != nil || len(w.pending) != 0 {
		t.Error("keepalive rearmed availability")
	}
	book.mu.Unlock()
	g.updatePeers.disconnect(receiver)
	book.mu.Lock()
	defer book.mu.Unlock()
	if len(book.items) != 0 {
		t.Error("disconnected watch retained")
	}
}

func TestUpdateWatchRespectsScopeReplacementAndExpiry(t *testing.T) {
	g, seed, receiver := updatePeersFixture()
	book := g.updatePeers.watches
	t.Cleanup(book.stop)
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	g.receiveUpdatePeer(receiver, g.sessions[receiver], watchedFind(first))
	updateFrame(t, receiver)
	localWatchCooldown(t, g, receiver)
	find := watchedFind(second)
	find["ownOnly"] = true
	g.receiveUpdatePeer(receiver, g.sessions[receiver], find)
	updateFrame(t, receiver)
	g.receiveUpdatePeer(seed, g.sessions[seed], watchedAdvertisement(first, false))
	g.receiveUpdatePeer(seed, g.sessions[seed], watchedAdvertisement(second, false))
	book.mu.Lock()
	w := book.items[receiver]
	if len(book.items) != 1 || w.artifact != second || w.due != nil {
		t.Error("old artifact or restricted source woke a receiver")
	}
	book.mu.Unlock()
	expiring := g.sessions[receiver]
	expiring.expires = time.Now().Add(100 * time.Millisecond)
	g.receiveUpdatePeer(receiver, expiring, find)
	updateFrame(t, receiver)
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		book.mu.Lock()
		expired := book.items[receiver] == nil
		book.mu.Unlock()
		if expired {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("watch survived access expiry")
}

func TestUpdateWatchRechecksFreedCapacity(t *testing.T) {
	g, seed, receiver := updatePeersFixture()
	t.Cleanup(g.updatePeers.watches.stop)
	artifact := strings.Repeat("e", 64)
	g.receiveUpdatePeer(seed, g.sessions[seed], watchedAdvertisement(artifact, false))
	for _, id := range []string{"a", "b"} {
		g.updatePeers.transfers[id] = updateTransfer{seed: seed, receiver: queuedPeer(), expires: time.Now().Add(time.Minute),
			seedKey: "alice:pc-a", receiverKey: "owner:" + id, protocol: 2, artifact: artifact}
	}
	g.receiveUpdatePeer(receiver, g.sessions[receiver], watchedFind(artifact))
	if updateFrame(t, receiver)["type"] != "update-peer-unavailable" {
		t.Fatal("full seed matched")
	}
	localWatchCooldown(t, g, receiver)
	g.receiveUpdatePeer(seed, g.sessions[seed], platform.JSON{"type": "update-peer-done", "sessionId": "a"})
	expectAvailability(t, receiver, artifact)
}

func TestUpdateClusterWatchCarriesOnlyArtifactAcrossInstances(t *testing.T) {
	a, b := clusterFixture(t)
	host, receiver := queuedPeer(), queuedPeer()
	owner := uuid.NewString()
	source := controlSession{owner: uuid.NewString(), device: "seed", kind: "device"}
	session := controlSession{owner: owner, device: "receiver", kind: "device"}
	artifact := updateIdentity(owner, "watch")
	b.receive(receiver, session, watchedFind(artifact))
	if clusterFrame(t, receiver)["type"] != "update-peer-unavailable" {
		t.Fatal("unexpected initial match")
	}
	key := updateRedisPrefix + "find:" + updateIdentity(owner, session.device)
	if err := b.redis.Del(t.Context(), key).Err(); err != nil {
		t.Fatal(err)
	}
	finishWatchCooldown(t, b.watches, receiver)
	a.receive(host, source, watchedAdvertisement(artifact, true))
	a.receive(host, source, watchedAdvertisement(artifact, false))
	expectAvailability(t, receiver, artifact)
	finishWatchCooldown(t, b.watches, receiver)
	for range 3 {
		a.receive(host, source, watchedAdvertisement(artifact, false))
	}
	if err := a.publishSeed(t.Context(), sharedUpdateSeed{Endpoint: updateIdentity(source.owner, source.device)}); err != nil {
		t.Fatal(err)
	}
	b.receive(receiver, session, watchedFind(artifact))
	if clusterFrame(t, receiver)["type"] != "update-peer-unavailable" {
		t.Fatal("repeated keepalive notification")
	}
	b.disconnect(receiver)
	replacement := queuedPeer()
	a.receive(replacement, session, watchedFind(artifact))
	if clusterFrame(t, replacement)["type"] != "update-peer-unavailable" {
		t.Fatal("reconnect bypassed rate limit")
	}
	a.receive(host, source, watchedAdvertisement(artifact, false))
	if err := a.redis.Del(t.Context(), key).Err(); err != nil {
		t.Fatal(err)
	}
	finishWatchCooldown(t, a.watches, replacement)
	expectAvailability(t, replacement, artifact)
	if len(receiver.queue) != 0 {
		t.Fatal("stale connection notified")
	}
}
