package devices

import (
	"maps"
	"testing"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestWebhookTargetChangesOnlyReachOtherAccountClients(t *testing.T) {
	g := newControlGateway(&Service{&platform.Dependencies{}})
	pc := func(device string, account bool) *peer {
		p := queuedPeer()
		g.sessions[p] = controlSession{kind: "device", owner: "owner", device: device, webhooks: true, accountHooks: account}
		g.sockets["owner:"+device] = p
		return p
	}
	sub := func(owner string, expires time.Time) *peer {
		p := queuedPeer()
		g.sessions[p] = controlSession{kind: "subscriber", owner: owner, accountHooks: true, expires: expires}
		return p
	}
	stale, target := pc("target", true), pc("target", true)
	desktop, legacy := pc("desktop", true), pc("legacy", false)
	web := sub("owner", time.Time{})
	foreign, expired := sub("other", time.Time{}), sub("owner", time.Now().Add(-time.Minute))
	check := func(changed bool) {
		t.Helper()
		if changed {
			if !maps.Equal(updateFrame(t, desktop), platform.JSON{"type": "webhook-changed", "deviceId": "desktop"}) ||
				!maps.Equal(updateFrame(t, web), platform.JSON{"type": "webhook-changed"}) {
				t.Fatal("unexpected fields in a target change")
			}
		}
		for _, p := range []*peer{desktop, web, target, stale, legacy, foreign, expired} {
			if len(p.queue) != 0 {
				t.Fatal("unexpected or duplicate target notification")
			}
		}
	}
	modern := g.sessions[target]
	old := modern
	old.accountHooks = false
	unavailable := modern
	unavailable.webhooks = false
	g.notifyHookTarget(controlSession{}, unavailable, target)
	g.notifyHookTarget(g.sessions[stale], modern, target)
	g.disconnect(stale)
	if err := g.receive(target, platform.JSON{"type": "heartbeat"}, nil); err != nil {
		t.Fatal(err)
	}
	g.disconnect(sub("owner", time.Time{}))
	check(false)
	g.notifyHookTarget(controlSession{}, old, target)
	check(true)
	g.notifyHookTarget(old, modern, target)
	check(true)
	g.notifyHookTarget(modern, old, target)
	check(true)
	g.notifyHookTarget(modern, unavailable, target)
	check(true)
}
