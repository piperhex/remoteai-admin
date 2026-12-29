package devices

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestWebhookInputBoundaries(t *testing.T) {
	for _, call := range []hookCall{
		{Action: "message", Message: "review"}, {Action: "conversation.list", Search: "review", Cursor: "b/=="},
		{Action: "device.list"}, {Action: "device.list", Cwd: "/repo"},
		{Action: "message", Message: "a", Cwd: "/project"}, {Action: "project.list", Cwd: "/secret"},
		{Action: "conversation.create", RequestID: "review-1", Message: "start", Cwd: "/code/project"},
		{Action: "conversation.read", ThreadID: "th"}, {Action: "conversation.append", RequestID: "tx", ThreadID: "th", Message: "go"},
		{Action: "conversation.stop", ThreadID: "th", TurnID: "turn-1"},
		{Action: "project.list"}, {Action: "project.list", Search: "review", Cursor: "50"},
		{Action: "conversation.list", Cwd: "/code"},
		{Action: "conversation.append", Cwd: "/code", ThreadID: "th", RequestID: "tx", Message: "review"},
		{Action: "conversation.read", Cwd: "/code", ThreadID: "th"},
	} {
		if !call.valid() {
			t.Errorf("valid request rejected for %s", call.Action)
		}
	}
	for _, call := range []hookCall{
		{Action: "conversation.list", Message: "run"}, {Action: "conversation.list", Cursor: strings.Repeat("x", 2049)},
		{Action: "conversation.create", Message: "missing retry id"}, {Action: "conversation.read", ThreadID: "../t"},
		{Action: "conversation.stop", ThreadID: "t"}, {Action: "conversation.append", RequestID: "1", Message: "missing target"},
		{Action: "message", Message: "\t"}, {Action: "message", Message: "a", Cwd: "relative"},
		{Action: "message", Message: strings.Repeat("中", 22000)}, {Action: "message", Message: "a", Title: "x\r\n"},
		{Action: "message", RequestID: strings.Repeat("x", 65), Message: "a"}, {Action: "remote-command", Message: "x"},
		{Action: "project.check", Cwd: "/code"}, {Action: "project.list", Cwd: "//server/share"},
		{Action: "project.list", ThreadID: "th"}, {Action: "project.list", RequestID: "one"},
		{Action: "project.list", Message: "run"}, {Action: "project.list", Search: strings.Repeat("s", 513)},
		{Action: "device.list", Cwd: "D:repo"}, {Action: "device.list", Search: "pc"},
		{Action: "device.list", Message: "go"}, {Action: "device.list", RequestID: "send"},
		{Action: "device.list", ThreadID: "thread"}, {Action: "device.list", Cursor: "more"},
	} {
		if call.valid() {
			t.Errorf("invalid request accepted for %s", call.Action)
		}
	}
}

func TestWebhookOfflineProjectPaths(t *testing.T) {
	for _, action := range []string{"message", "device.list", "project.list"} {
		call := hookCall{Action: action}
		if action == "message" {
			call.Message = "review"
		}
		for _, cwd := range []string{`D:\Projects\我的 项目`, "c:/dev", "/Users/alice/my project", "/"} {
			call.Cwd = cwd
			if !call.valid() {
				t.Errorf("%s rejected a local project %q", action, cwd)
			}
		}
		for _, cwd := range []string{`\\host\share`, "//host/share", `/\host/share`, "relative", "D:folder",
			"  ", "/a\x00b", "/a\nb", "/" + strings.Repeat("a", 4096)} {
			call.Cwd = cwd
			if call.valid() {
				t.Errorf("%s accepted an invalid project %q", action, cwd)
			}
		}
	}
}

func TestWebhookV1CredentialsAndLegacyDevices(t *testing.T) {
	key, digest := issueHookKey()
	next, nextDigest := issueHookKey()
	if !hookKey.MatchString(key) || key == next || len(digest) != 32 || bytes.Equal(digest, nextDigest) {
		t.Fatal("invalid credential generation")
	}
	wire, err := json.Marshal(deviceHook{OwnerID: "owner", SecretHash: digest, Name: "Dot"})
	if err != nil || strings.Contains(string(wire), "owner") || strings.Contains(strings.ToLower(string(wire)), "secret") {
		t.Fatal("private values in hook response")
	}
	old := platform.JSON{"capabilities": []any{"provider-switch", "account-usage"}}
	device := &peer{}
	if acceptsWebhooks(device, old) || acceptsWebhooks(device, platform.JSON{}) {
		t.Fatal("legacy host received new protocol")
	}
	current := platform.JSON{"capabilities": []any{webhookCapability}}
	if !acceptsWebhooks(device, current) {
		t.Fatal("compatible desktop rejected")
	}
	for _, os := range []string{" Android ", "iOS"} {
		if acceptsWebhooks(device, platform.JSON{"platform": os, "capabilities": []any{webhookCapability}}) {
			t.Fatalf("mobile device %s accepted as a forwarding target", os)
		}
	}
	device.serviceHost.Store(true)
	if acceptsWebhooks(device, current) {
		t.Fatal("service-only connection must never accept conversations")
	}
}

func TestWebhookV1RejectsUnauthorizedAndMalformedRequests(t *testing.T) {
	g := &ControlGateway{service: &Service{&platform.Dependencies{}}}
	router := gin.New()
	g.registerWebhooks(router)
	const id = "00000000-0000-4000-8000-000000000001"
	for _, path := range []string{"/api/v1/webhooks/" + id, "/api/v1/devices/" + id + "/webhooks", AccountHooksPath} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", path+"?key=invalid", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unprotected endpoint %s: %d", path, w.Code)
		}
	}
	for body, status := range map[string]int{`{"deviceId":"elsewhere"}`: 400, `{} {}`: 400, `{}`: 200,
		`{"action":"message","action":"conversation.create"}`: 400, `{"threadId":"a","ThreadId":"b"}`: 400,
		`{"message":"review","title":null}`: 200, `null`: 400, `{"message":["body"]}`: 400,
		strings.Repeat("a", maxHookBody+1): 413, "\xff": 400} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		hookJSON(c, &hookCall{})
		if w.Code != status {
			t.Fatalf("unexpected decoder status %d, expected %d", w.Code, status)
		}
	}
}

func TestWebhookRateLimitIsPerKey(t *testing.T) {
	now := time.Now()
	var limits webhookLimits
	for i := 0; i < 60; i++ {
		if !limits.allow("a", now) {
			t.Fatal("early throttle")
		}
	}
	if limits.allow("a", now) || !limits.allow("b", now) || !limits.allow("a", now.Add(time.Minute)) {
		t.Fatal("unexpected throttle scope")
	}
}

func TestWebhookPublicBase(t *testing.T) {
	for raw, want := range map[string]string{
		"https://codex.onepiper.cloud/":              "https://codex.onepiper.cloud",
		"https://hooks.example.org:8443/relay/v1///": "https://hooks.example.org:8443/relay/v1",
		"https://8.8.8.8":                            "https://8.8.8.8",
		"https://[2001:4860:4860::8888]/bridge":      "https://[2001:4860:4860::8888]/bridge",
	} {
		if got := publicWebhookBase(raw); got != want {
			t.Errorf("public base %q = %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{
		"//hooks.example.org", "http://hooks.example.org", "https://localhost", "https://host",
		"https://127.0.0.1", "https://127.1", "https://10.0.0.2", "https://100.64.0.1",
		"https://192.168.0.2", "https://[::1]", "https://[fd01::2]", "https://[::ffff:192.168.1.1]",
		"https://gateway.Local.", "https://proxy.LAN", "https://gateway.internal", "https://host.localhost",
		"https://[2001:db8::1]", "https://[2002::1]", "https://192.0.2.1", "https://home.arpa", "https://hooks.invalid",
		"https://user:pass@hooks.example.org", "https://hooks.example.org:0", "https://hooks.example.org:65536",
		"https://hooks.example.org/?key=secret", "https://hooks.example.org/#fragment", "https://a..example.org",
		"https://hooks.example.org/a/%2e%2E/b", "https://hooks.example.org/a%2fb", "https://hooks.example.org/%5c",
	} {
		if got := publicWebhookBase(raw); got != "" {
			t.Errorf("accepted private or ambiguous webhook base %q", raw)
		}
	}
}
