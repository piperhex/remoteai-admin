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
		sessions.hot.tcpConfig = platform.JSON{"servers": []platform.JSON{{"host": "tcp.example", "port": 3478}}}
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
		for _, host := range []string{"udp.example", "tcp.example", "native.example"} {
			if strings.Contains(string(body), host) != enabled {
				t.Fatalf("unexpected binding endpoint: %s", host)
			}
		}
		if strings.Contains(string(body), "private-key") || strings.Contains(string(body), "peer.example") {
			t.Fatal("registration leaked peer configuration")
		}
	}
}
