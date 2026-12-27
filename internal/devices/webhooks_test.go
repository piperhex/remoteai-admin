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
		{Action: "conversation.create", RequestID: "review-1", Message: "start", Cwd: "/code/project"},
		{Action: "conversation.read", ThreadID: "th"}, {Action: "conversation.append", RequestID: "tx", ThreadID: "th", Message: "go"},
		{Action: "conversation.stop", ThreadID: "th", TurnID: "turn-1"},
	} {
		if !call.valid() {
			t.Errorf("valid request rejected for %s", call.Action)
		}
	}
	for _, call := range []hookCall{
		{Action: "conversation.list", Message: "run"}, {Action: "conversation.list", Cursor: strings.Repeat("x", 2049)},
		{Action: "conversation.create", Message: "missing retry id"}, {Action: "conversation.read", ThreadID: "../t"},
		{Action: "conversation.stop", ThreadID: "t"}, {Action: "conversation.append", RequestID: "1", Message: "missing target"},
		{Action: "message", Message: "\t"}, {Action: "message", Message: "a", Cwd: "/project"},
		{Action: "message", Message: strings.Repeat("中", 22000)}, {Action: "message", Message: "a", Title: "x\r\n"},
		{Action: "message", RequestID: strings.Repeat("x", 65), Message: "a"}, {Action: "remote-command", Message: "x"},
	} {
		if call.valid() {
			t.Errorf("invalid request accepted for %s", call.Action)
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
	for _, path := range []string{"/api/v1/webhooks/" + id, "/api/v1/devices/" + id + "/webhooks"} {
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
