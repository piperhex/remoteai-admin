//go:build integration

package devices

import (
	"encoding/json"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func (f *webhookFixture) account(body string, status int) platform.JSON {
	f.t.Helper()
	return f.call(AccountHooksPath, "account", body, status)
}

func (f *webhookFixture) connectWebhooks() func(device string) *websocket.Conn {
	t := f.t
	secret := uuid.NewString()
	f.gateway.service.deps.Config = platform.Config{"KONG_JWT_SECRET": secret}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": f.owner, "exp": time.Now().Add(time.Minute).Unix(),
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 3)
	f.router.GET("/device-switch", func(c *gin.Context) {
		defer func() { done <- struct{}{} }()
		f.gateway.serve(c)
	})
	server := httptest.NewServer(f.router)
	t.Cleanup(server.Close)
	return func(device string) *websocket.Conn {
		t.Helper()
		socket, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/device-switch", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			socket.Close()
			// Finish each lastSeenAt write before closing the next socket on the fixture transaction.
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("webhook peer did not disconnect")
			}
		})
		subscribeWebhookPeer(t, socket, device, token)
		return socket
	}
}

func subscribeWebhookPeer(t *testing.T, socket *websocket.Conn, device, token string) {
	t.Helper()
	request := platform.JSON{"type": "subscribe-devices", "accessToken": token, "capabilities": []string{accountHookCapability}}
	want := "devices-snapshot"
	if device != "" {
		request["type"], request["deviceId"], request["platform"], request["name"] = "authenticate", device, "windows", "Desktop"
		request["capabilities"] = []string{webhookCapability, accountHookCapability, hookAppendAccessCapability}
		want = "authenticated"
	}
	if err := socket.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	if err := socket.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var event platform.JSON
	if err := socket.ReadJSON(&event); err != nil || event["type"] != want {
		t.Fatalf("expected %s, got %v: %v", want, event, err)
	}
}

func TestWebhookAccountLivePushOverDeviceSwitch(t *testing.T) {
	f := setupWebhookFixture(t)
	key := f.account(`{"action":"create","name":"Dot","deviceId":"`+f.device+`"}`, 201)
	connect := f.connectWebhooks()
	web := connect("")
	peers := map[*websocket.Conn]string{web: ""}
	check := func(kind string) {
		t.Helper()
		for peer, device := range peers {
			want := map[string]string{"type": kind}
			if device != "" {
				want["deviceId"] = device
			}
			var event map[string]string
			if err := peer.ReadJSON(&event); err != nil || !maps.Equal(event, want) {
				t.Fatalf("expected %v, got %v: %v", want, event, err)
			}
		}
	}
	// The target change follows the existing presence event. Only subscribers
	// and other computers should have to refresh their view of the target.
	presence := func(kind string) {
		t.Helper()
		var event platform.JSON
		if err := web.ReadJSON(&event); err != nil || event["type"] != kind {
			t.Fatalf("expected %s, got %v: %v", kind, event, err)
		}
		check("webhook-changed")
	}
	one := connect(f.device)
	presence("device-online")
	peers[one] = f.device
	two := connect(f.second)
	presence("device-online")
	peers[two] = f.second
	path, token := "/api/v1/webhooks/"+key["id"].(string), key["key"].(string)
	const review = `{"requestId":"once","message":"private"}`
	id := f.call(path, token, review, 200)["messageId"].(string)
	check("webhook-message")
	f.call(path, token, review, 200)
	f.account(`{"action":"resolve","id":"`+id+`"}`, 200)
	check("webhook-changed")
	delete(peers, two)
	two.Close()
	presence("device-offline")
	computers := f.account("", 200)["computers"].([]any)
	if len(computers) != 2 {
		t.Fatalf("unexpected number of targets: %d", len(computers))
	}
	for _, item := range computers {
		computer := item.(map[string]any)
		ready := computer["deviceId"] == f.device
		if computer["connected"] != ready || computer["projects"] != ready {
			t.Fatalf("stale forwarding target: %v", computer)
		}
	}
	f.gateway.notifyHooks(f.owner, f.device)
	check("webhook-message")
}

func TestWebhookAccountRemovedForwardingTarget(t *testing.T) {
	f := setupWebhookFixture(t)
	f.account(`{"action":"create","name":"PC","deviceId":"`+f.second+`"}`, 201)
	observer := f.computer(f.owner, f.device)
	f.router.DELETE("/devices/:deviceId", f.gateway.service.deps.RequireAuth(), f.gateway.remove)
	remove := func(device string, status int) {
		t.Helper()
		req := httptest.NewRequest("DELETE", "/devices/"+device, nil)
		req.Header.Set("Authorization", "Bearer account")
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("unexpected removal status %d, want %d", w.Code, status)
		}
	}
	remove(f.device, 409)
	remove(f.insertComputer(f.owner, "iOS"), 204)
	if len(observer.queue) != 0 {
		t.Fatal("unchanged target list caused a refresh")
	}
	remove(f.second, 204)
	expectHookEvent(t, observer, "webhook-changed", f.device)
	status := f.account("", 200)
	if len(status["computers"].([]any)) != 1 || len(status["hooks"].([]any)) != 0 || len(observer.queue) != 0 {
		t.Fatal("unexpected inbox state after removing the offline computer")
	}
}

func (f *webhookFixture) computer(owner, device string) *peer {
	p := &peer{queue: make(chan outputFrame, 32), done: make(chan struct{})}
	f.gateway.sockets[owner+":"+device] = p
	f.gateway.sessions[p] = controlSession{kind: "device", owner: owner, device: device,
		webhooks: true, accountHooks: true, appendAccess: true}
	return p
}

func expectHookEvent(t *testing.T, p *peer, kind, device string) {
	t.Helper()
	select {
	case frame := <-p.queue:
		var raw map[string]string
		expected := map[string]string{"type": kind}
		if device != "" {
			expected["deviceId"] = device
		}
		if json.Unmarshal(frame.bytes, &raw) != nil || !maps.Equal(raw, expected) {
			t.Fatalf("unexpected notification %s", frame.bytes)
		}
	default:
		t.Fatal("missing event", kind)
	}
}

func TestWebhookAccountSharesInboxAndPushesOnlyNewMessages(t *testing.T) {
	f := setupWebhookFixture(t)
	key := f.settings(f.device, `{"action":"create","name":"legacy"}`, 201)
	path := "/api/v1/webhooks/" + key["id"].(string)
	token := key["key"].(string)
	one, two := f.computer(f.owner, f.device), f.computer(f.owner, f.second)
	other := f.computer(uuid.NewString(), f.second)
	service := f.computer(f.owner, uuid.NewString())
	service.serviceHost.Store(true)
	web := &peer{queue: make(chan outputFrame, 8)}
	f.gateway.sessions[web] = controlSession{kind: "subscriber", owner: f.owner, accountHooks: true}
	expired := &peer{queue: make(chan outputFrame, 8)}
	f.gateway.sessions[expired] = controlSession{kind: "subscriber", owner: f.owner, accountHooks: true, expires: time.Now().Add(-time.Minute)}
	check := func(kind string) {
		t.Helper()
		expectHookEvent(t, one, kind, f.device)
		expectHookEvent(t, two, kind, f.second)
		expectHookEvent(t, web, kind, "")
		if len(other.queue)+len(service.queue)+len(expired.queue) != 0 {
			t.Fatal("cross-owner, expired or service push")
		}
	}
	f.account(`{"action":"create","deviceId":"`+f.second+`","name":"new"}`, 201)
	check("webhook-changed")
	body := `{"requestId":"one","message":"private review"}`
	id := f.call(path, token, body, 200)["messageId"].(string)
	check("webhook-message")
	f.call(path, token, body, 200)
	if len(one.queue)+len(two.queue)+len(web.queue) != 0 {
		t.Fatal("duplicate wakeup")
	}
	f.call(AccountHooksPath, token, "", 401)
	snapshot := f.account("", 200)
	if len(snapshot["hooks"].([]any)) != 2 || len(snapshot["messages"].([]any)) != 1 ||
		len(snapshot["computers"].([]any)) != 2 || snapshot["messages"].([]any)[0].(map[string]any)["deviceId"] != f.device {
		t.Fatal("account dashboard lost a device or duplicated a message")
	}
	if len(f.settings(f.second, "", 200)["messages"].([]any)) != 0 {
		t.Fatal("legacy scopes merged")
	}
	f.principal = uuid.NewString()
	if len(f.account("", 200)["hooks"].([]any)) != 0 {
		t.Fatal("key exposed")
	}
	f.account(`{"action":"open","id":"`+id+`"}`, 404)
	f.account(`{"action":"rotate","id":"`+key["id"].(string)+`"}`, 404)
	f.account(`{"action":"setProject","id":"`+key["id"].(string)+`","cwd":"/repo"}`, 404)
	f.account(`{"action":"projects","deviceId":"`+f.device+`"}`, 404)
	f.principal = f.owner
	for i, action := range []string{"resolve", "reopen", "remove"} {
		if f.account(`{"action":"pending"}`, 200)["pending"] != float64(1-i%2) {
			t.Fatal("pending count")
		}
		f.account(`{"action":"`+action+`","id":"`+id+`"}`, 200)
		check("webhook-changed")
	}
	if f.account(`{"action":"pending"}`, 200)["pending"] != float64(0) {
		t.Fatal("count after delete")
	}
}

func TestWebhookAccountPreservesHistoryAndAllPages(t *testing.T) {
	f := setupWebhookFixture(t)
	legacy := f.settings(f.device, `{"action":"create","name":"legacy"}`, 201)
	if err := f.db.Exec(`INSERT INTO webhook_messages(id,owner_id,device_id,hook_id,source,request_id,title,message)
		SELECT gen_random_uuid(),?,CASE WHEN n<=500 THEN ?::uuid ELSE ?::uuid END,?,'a',n::text,'a','review'
		FROM generate_series(1,501) n`, f.owner, f.device, f.second, legacy["id"]).Error; err != nil {
		t.Fatal(err)
	}
	dashboard := f.account("", 200)
	first := dashboard["messages"].([]any)
	last := f.account(`{"action":"older","id":"`+dashboard["nextCursor"].(string)+`"}`, 200)
	if len(first) != 500 || len(last["messages"].([]any)) != 1 || last["nextCursor"] != nil ||
		f.account(`{"action":"pending"}`, 200)["pending"] != float64(501) {
		t.Fatal("truncated inbox")
	}
	if err := f.db.Exec(`DELETE FROM remote_devices WHERE "ownerId"=? AND "deviceId"=?`, f.owner, f.device).Error; err != nil {
		t.Fatal(err)
	}
	if len(f.account("", 200)["hooks"].([]any)) != 0 || f.account(`{"action":"pending"}`, 200)["pending"] != float64(501) {
		t.Fatal("computer removal must revoke keys but preserve deliveries")
	}
}

// Answer commands on exactly one PC. A second PC must receive invalidations only.
func (f *webhookFixture) relay(p *peer) <-chan hookCall {
	calls := make(chan hookCall, 32)
	stop := make(chan struct{})
	f.t.Cleanup(func() { close(stop) })
	go func() {
		defer close(calls)
		for {
			select {
			case <-stop:
				return
			case frame := <-p.queue:
				var cmd struct {
					Type, CommandID string
					Request         hookCall
				}
				if json.Unmarshal(frame.bytes, &cmd) != nil {
					f.t.Error("invalid command")
					return
				}
				if cmd.Type != "webhook-call" {
					continue
				}
				if strings.Contains(string(frame.bytes), `"deviceId"`) {
					f.t.Error("routing metadata must not enter the strict PC command")
				}
				calls <- cmd.Request
				data := map[string]any{"status": "sent", "threadId": "thread"}
				switch cmd.Request.Action {
				case "project.check":
					data = map[string]any{"valid": cmd.Request.Cwd == "/repo" || cmd.Request.Cwd == "/other"}
				case "project.list":
					data = map[string]any{"projects": []any{map[string]any{"name": "Empty", "cwd": "/repo"}}}
				case "conversation.list":
					row := map[string]any{"threadId": "thread", "name": "Review", "cwd": cmd.Request.Cwd}
					data = map[string]any{"conversations": []any{row}}
				case "conversation.read", "conversation.append":
					if cmd.Request.ThreadID == "wrong" {
						data = map[string]any{"error": "project_mismatch"}
					}
				}
				err := f.gateway.receive(p, platform.JSON{"type": "switch-result", "commandId": cmd.CommandID, "success": true, "data": data}, nil)
				if err != nil {
					f.t.Error(err)
					return
				}
			}
		}
	}()
	return calls
}

func TestWebhookAccountProjectDefaultsAndSingleExecution(t *testing.T) {
	f := setupWebhookFixture(t)
	second := f.computer(f.owner, f.second)
	calls := f.relay(f.computer(f.owner, f.device))
	check := func(action, cwd string) {
		t.Helper()
		select {
		case call := <-calls:
			if call.Action != action || call.Cwd != cwd {
				t.Fatalf("got %s in %q, want %s in %q", call.Action, call.Cwd, action, cwd)
			}
		default:
			t.Fatal("missing command", action)
		}
	}
	f.account(`{"action":"projects","deviceId":"`+f.device+`"}`, 200)
	check("project.list", "")
	key := f.account(`{"action":"create","deviceId":"`+f.device+`","name":"Dot","cwd":"/repo"}`, 201)
	check("project.check", "/repo")
	id := key["id"].(string)
	path, token := "/api/v1/webhooks/"+id, key["key"].(string)
	f.account(`{"action":"setProject","id":"`+id+`"}`, 400)
	f.account(`{"action":"setProject","id":"`+id+`","cwd":null}`, 400)
	f.call(path, token, `{"action":"project.check","cwd":"/repo"}`, 400)
	f.call(path, token, `{"action":"project.list","deviceId":"`+f.second+`"}`, 400)
	projects := f.call(path, token, `{"action":"project.list"}`, 200)
	if projects["defaultCwd"] != "/repo" || len(projects["projects"].([]any)) != 1 {
		t.Fatal("project list")
	}
	check("project.list", "")
	for action, fields := range map[string]string{
		"conversation.create": `,"requestId":"r1","message":"go"`,
		"conversation.read":   `,"threadId":"thread"`,
		"conversation.append": `,"requestId":"r2","message":"next","threadId":"thread"`,
		"conversation.list":   "",
		"conversation.stop":   `,"threadId":"thread","turnId":"t"`,
	} {
		f.call(path, token, `{"action":"`+action+`"`+fields+`}`, 200)
		check(action, "/repo")
	}
	f.call(path, token, `{"action":"conversation.read","threadId":"wrong"}`, 409)
	check("conversation.read", "/repo")
	f.call(path, token, `{"action":"conversation.create","cwd":"/override","requestId":"r3","message":"go"}`, 200)
	check("conversation.create", "/override")
	entry := f.call(path, token, `{"message":"test"}`, 200)["messageId"].(string)
	set := `{"action":"setProject","id":"` + id + `","cwd":"`
	f.account(set+`/invalid"}`, 400)
	check("project.check", "/invalid")
	f.account(set+`/other"}`, 200)
	check("project.check", "/other")
	f.account(`{"action":"conversations","id":"`+entry+`"}`, 200)
	check("conversation.list", "/other")
	f.account(`{"action":"forward","id":"`+entry+`","message":"review"}`, 200)
	check("conversation.create", "/other")
	f.account(set+`"}`, 200)
	f.call(path, token, `{"action":"conversation.list"}`, 200)
	check("conversation.list", "")
	for len(second.queue) > 0 {
		var msg platform.JSON
		if json.Unmarshal((<-second.queue).bytes, &msg) != nil || msg["type"] == "webhook-call" {
			t.Fatal("duplicate execution")
		}
	}
}
