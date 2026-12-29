package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/piperhex/remoteai-admin/internal/clientupdates"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestClientUpdatesReadOnlyCommandsOnAnotherInstance(t *testing.T) {
	f := updatesFixture(t)
	desktopServer, _ := f.serve()
	clientServer, _ := f.serve()
	host := f.connect(desktopServer, "/device-switch", platform.JSON{
		"type": "authenticate", "accessToken": f.token, "deviceId": f.device, "platform": "windows", "name": "PC",
		"capabilities": []string{"account-usage", "screen-power", "screen-power-status"},
	})
	f.read(host, "authenticated")
	watch := platform.JSON{"type": "subscribe", "topics": []string{"devices", "account-usage", "screen-power"},
		"accessToken": f.token, "deviceId": f.device, "usageDeviceId": f.device, "usageRefreshSeconds": 60}
	phone := f.connect(clientServer, clientupdates.Path, watch)
	if len(f.read(phone, "ready")["topics"].([]any)) != 3 {
		t.Fatal("missing device subscription")
	}
	commands := map[string]bool{}
	for range 2 {
		var cmd platform.JSON
		_ = host.SetReadDeadline(time.Now().Add(10 * time.Second))
		if err := host.ReadJSON(&cmd); err != nil {
			t.Fatal(err)
		}
		kind := cmd["type"].(string)
		if commands[kind] {
			t.Fatal("duplicate command", kind)
		}
		commands[kind] = true
		reply := platform.JSON{"commandId": cmd["commandId"]}
		switch kind {
		case "account-usage":
			if cmd["action"] != "refresh" || cmd["accountId"] != f.account {
				t.Fatal("unexpected account operation")
			}
			reply["type"] = "account-usage-result"
			reply["data"] = platform.JSON{"usage": platform.JSON{"plan": "Plus", "auth": "must-not-forward",
				"primary": platform.JSON{"remainingPercent": 72, "privateDetails": "must-not-forward"}}}
		case "screen-power-status":
			if cmd["action"] != nil {
				t.Fatal("screen command can change state")
			}
			reply["type"], reply["success"], reply["data"] = "switch-result", true, platform.JSON{"state": "on"}
		default:
			t.Fatal("unexpected command", kind)
		}
		if err := host.WriteJSON(reply); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for range 3 {
		msg := f.read(phone, "snapshot")
		name := msg["topic"].(string)
		if seen[name] {
			t.Fatal("duplicate device snapshot", name)
		}
		seen[name] = true
		data := msg["data"].(platform.JSON)
		switch name {
		case "screen-power":
			if data["state"] != "on" || len(data) != 1 {
				t.Fatal("invalid power response")
			}
		case "devices":
			row := data["devices"].([]any)[0].(platform.JSON)
			if row["deviceId"] != f.device || row["online"] != true {
				t.Fatal("remote presence lost")
			}
		case "account-usage":
			encoded, _ := json.Marshal(data)
			if strings.Contains(string(encoded), "must-not-forward") || !strings.Contains(string(encoded), "remainingPercent") {
				t.Fatal("unexpected usage fields")
			}
			row := data["accounts"].([]any)[0].(platform.JSON)
			if row["id"] != f.account || row["usage"].(platform.JSON)["plan"] != "Plus" {
				t.Fatal("wrong usage summary")
			}
		default:
			t.Fatal("missing device data")
		}
	}
	// A second subscriber to the same PC must reuse a fresh summary. No
	// additional desktop response is provided here.
	watch["topics"] = []string{"account-usage"}
	other := f.connect(desktopServer, clientupdates.Path, watch)
	f.read(other, "ready")
	if result := f.read(other, "snapshot"); result["topic"] != "account-usage" {
		t.Fatal("usage not shared")
	}
	host.Close()
	msg := f.read(phone, "snapshot")
	if msg["topic"] != "devices" || msg["data"].(platform.JSON)["devices"].([]any)[0].(platform.JSON)["online"] != false {
		t.Fatal("device disconnect did not reach the other instance")
	}
}
