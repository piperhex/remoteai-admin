package devices

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestDesktopRegistrationDiscoveryIsOptionalAndContainsOnlyBindingEndpoints(t *testing.T) {
	ice, err := iceServers(platform.Config{"CHAT_STUN_URLS": "stun:udp.example:3478"})
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		sessions := newChatSessions(nil)
		sessions.hot.nativeConfig = platform.JSON{"servers": []string{"udp://peer.example:11010"},
			"secret": "private-key", "stunServers": []string{"native.example:3478"}}
		desktop := queuedPeer()
		identity := chatIdentity{owner: "owner", device: "pc", role: "desktop", expires: time.Now().Add(time.Minute)}
		auth := platform.JSON{"transportVersion": float64(2)}
		if enabled {
			auth["p2pDiscovery"] = true
		}
		if err := sessions.join(desktop, identity, auth, ice); err != nil {
			t.Fatal(err)
		}
		frame := updateFrame(t, desktop)
		if frame["type"] != "registered" || (frame["p2pDiscovery"] != nil) != enabled {
			t.Fatalf("unexpected discovery capability: %v", frame)
		}
		body, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{"udp.example", "native.example"} {
			if strings.Contains(string(body), host) != enabled {
				t.Fatalf("unexpected binding endpoint: %s", host)
			}
		}
		if strings.Contains(string(body), "tcpPunch") {
			t.Fatal("registration advertised retired TCP discovery")
		}
		if strings.Contains(string(body), "private-key") || strings.Contains(string(body), "peer.example") {
			t.Fatal("registration leaked peer configuration")
		}
	}
}

// Older clients still offer the retired capability. It must never alter pairing or recovery.
func TestRetiredTCPHandshakeCannotAddAnotherPath(t *testing.T) {
	for _, native := range []bool{false, true} {
		sessions := newChatSessions(nil)
		sessions.hot.nativeConfig = platform.JSON{
			"servers": []string{"tcp://peer.example:11010"}, "stunServers": []string{"stun.example:3478"}}
		desktop, mobile := queuedPeer(), queuedPeer()
		identity := chatIdentity{owner: "owner", device: "pc", role: "desktop", expires: time.Now().Add(time.Minute)}
		auth := platform.JSON{"transportVersion": float64(2), "tcpPunch": true, "nativeTraversal": native}
		if err := sessions.join(desktop, identity, auth, nil); err != nil {
			t.Fatal(err)
		}
		updateFrame(t, desktop)
		identity.role = "mobile"
		auth["publicKey"] = strings.Repeat("ab", 32)
		if err := sessions.join(mobile, identity, auth, nil); err != nil {
			t.Fatal(err)
		}
		check := func(frame platform.JSON, kind string) {
			t.Helper()
			_, retired := frame["tcpPunch"]
			if frame["type"] != kind || retired || (frame["nativeTraversal"] != nil) != native {
				t.Fatalf("unexpected %s transport negotiation", kind)
			}
		}
		check(updateFrame(t, desktop), "peer-open")
		paired := updateFrame(t, mobile)
		check(paired, "paired")
		checkSignals := webRTCSignalCheck(t, sessions, desktop, paired["sessionId"])
		checkSignals(mobile)
		mobile.closeOnce.Do(func() { mobile.closed.Store(true) })
		resumed := queuedPeer()
		auth["resume"] = platform.JSON{"sessionId": paired["sessionId"], "resumeToken": paired["resumeToken"]}
		if err := sessions.join(resumed, identity, auth, nil); err != nil {
			t.Fatal(err)
		}
		check(updateFrame(t, desktop), "resumed")
		check(updateFrame(t, resumed), "resumed")
		checkSignals(resumed)
	}
}

func webRTCSignalCheck(t *testing.T, sessions *chatSessions, desktop *peer, id interface{}) func(*peer) {
	return func(mobile *peer) {
		t.Helper()
		signal := platform.JSON{"type": "signal", "sessionId": id, "payload": platform.JSON{
			"kind": "tcp", "publicKey": strings.Repeat("cd", 32), "addresses": []interface{}{}}}
		if err := sessions.route(mobile, signal); err == nil {
			t.Fatal("accepted a retired TCP signal")
		}
		signal["payload"] = platform.JSON{"kind": "sdp", "type": "offer", "sdp": "v=0"}
		if err := sessions.route(mobile, signal); err != nil {
			t.Fatal(err)
		}
		if updateFrame(t, desktop)["payload"].(platform.JSON)["kind"] != "sdp" {
			t.Fatal("expected only the WebRTC offer")
		}
	}
}
