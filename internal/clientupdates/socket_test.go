package clientupdates

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

type frame struct {
	Type   string          `json:"type"`
	Topic  string          `json:"topic"`
	Topics []string        `json:"topics"`
	Code   string          `json:"code"`
	Data   json.RawMessage `json:"data"`
}

type fixture struct {
	hub     *Hub
	server  *httptest.Server
	revoked atomic.Bool
	version atomic.Int32
	reads   atomic.Int32
}

func testHub(t *testing.T, configure func(*platform.ClientUpdates)) *fixture {
	t.Helper()
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	deps := &platform.Dependencies{}
	h := New(deps)
	f := &fixture{hub: h}
	deps.Updates.Principal = func(_ context.Context, id string) (*platform.Principal, error) {
		if f.revoked.Load() {
			return nil, platform.NewError(401, "revoked")
		}
		p := &platform.Principal{ID: id}
		if id != "restricted" {
			p.Permissions = []string{"self.accounts.read", "self.accounts.write"}
		}
		return p, nil
	}
	deps.Updates.Authenticate = func(ctx context.Context, token string) (*platform.Principal, time.Time, string, error) {
		if token == "bad" {
			return nil, time.Time{}, "", platform.NewError(401, "invalid")
		}
		p, err := deps.Updates.Principal(ctx, token)
		expiry := time.Now().Add(time.Minute)
		if token == "short" {
			expiry = time.Now().Add(500 * time.Millisecond)
		}
		return p, expiry, "", err
	}
	deps.Updates.Content = func(ctx context.Context, topic string) (any, error) {
		f.reads.Add(1)
		if topic == "faqs" {
			return nil, errors.New("private database detail")
		}
		return platform.JSON{"version": f.version.Load()}, nil
	}
	deps.Updates.Accounts = func(ctx context.Context, p *platform.Principal, views []platform.AccountView) (map[platform.AccountView]any, error) {
		result := map[platform.AccountView]any{}
		for _, view := range views {
			result[view] = platform.JSON{"owner": p.ID, "device": view.DeviceID}
		}
		return result, nil
	}
	if configure != nil {
		configure(&deps.Updates)
	}
	r.Use(h.AfterWrite, func(c *gin.Context) { c.Set("principal", &platform.Principal{ID: c.GetHeader("owner")}) })
	r.PUT("/api/v1/notes/:id", func(c *gin.Context) {
		if c.Param("id") == "failed" {
			c.Status(500)
			return
		}
		c.Status(200)
	})
	r.PATCH("/admin/api/announcement", func(c *gin.Context) { f.version.Add(1); c.Status(200) })
	h.Register(r)
	f.server = httptest.NewServer(r)
	t.Cleanup(func() { h.close(); f.server.Close() })
	return f
}

func (f *fixture) connect(t *testing.T, msg request, origin string) *websocket.Conn {
	t.Helper()
	return f.connectPath(t, Path, msg, origin)
}

func (f *fixture) connectPath(t *testing.T, path string, msg request, origin string) *websocket.Conn {
	t.Helper()
	headers := http.Header{}
	if origin != "" {
		headers.Set("Origin", origin)
	}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.server.URL, "http")+path, headers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.WriteJSON(msg); err != nil {
		t.Fatal(err)
	}
	return conn
}

func read(t *testing.T, conn *websocket.Conn, kind string) frame {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	var msg frame
	if err := conn.ReadJSON(&msg); err != nil || msg.Type != kind {
		t.Fatalf("want %s, got %+v, err=%v", kind, msg, err)
	}
	return msg
}

func expectClose(t *testing.T, conn *websocket.Conn, code int) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err := conn.ReadMessage()
	if !websocket.IsCloseError(err, code) {
		t.Fatalf("expected close %d, got %v", code, err)
	}
}

func TestTopicAccessAndRevocation(t *testing.T) {
	f := testHub(t, nil)
	for _, token := range []string{"", "bad"} {
		c := f.connect(t, request{Type: "subscribe", Topics: []string{"profile"}, AccessToken: token}, "")
		expectClose(t, c, 4001)
	}
	c := f.connect(t, request{Type: "subscribe", Topics: []string{"profile", "web-accounts"}, AccessToken: "restricted"}, "")
	if ready := read(t, c, "ready"); !slices.Equal(ready.Topics, []string{"profile"}) {
		t.Fatal(ready)
	}
	if msg := read(t, c, "error"); msg.Code != "forbidden" || msg.Topic != "web-accounts" {
		t.Fatal(msg)
	}
	read(t, c, "snapshot")
	device := uuid.NewString()
	for _, origin := range []string{"https://web.test", ""} {
		conn := f.connect(t, request{Type: "subscribe", Topics: []string{"accounts", "web-accounts"}, AccessToken: "allowed", DeviceID: device}, origin)
		ready := read(t, conn, "ready")
		if origin != "" {
			if slices.Contains(ready.Topics, "accounts") || read(t, conn, "error").Code != "forbidden" {
				t.Fatal(ready)
			}
		}
		for range ready.Topics {
			msg := read(t, conn, "snapshot")
			if (msg.Topic == "accounts") != strings.Contains(string(msg.Data), device) {
				t.Fatal("device identity crossed projections")
			}
		}
	}
	f.revoked.Store(true)
	f.hub.publish("restricted", "profile")
	expectClose(t, c, 4001)
}

func TestFirstFrameAndExpiry(t *testing.T) {
	f := testHub(t, nil)
	conn := f.connect(t, request{Type: "ping"}, "")
	expectClose(t, conn, 4002)
	conn = f.connect(t, request{Type: "subscribe", Topics: []string{"profile"}, AccessToken: "short"}, "")
	read(t, conn, "ready")
	read(t, conn, "snapshot")
	expectClose(t, conn, 4001)
	_, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.server.URL, "http")+Path+"?token=blocked", nil)
	if err == nil || response == nil || response.StatusCode != 400 {
		t.Fatal("accepted query string")
	}
	response.Body.Close()
}

func (f *fixture) write(t *testing.T, method, path, owner string, status int) {
	t.Helper()
	req, _ := http.NewRequest(method, f.server.URL+path, nil)
	req.Header.Set("owner", owner)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != status {
		t.Fatal(resp.StatusCode)
	}
}

func TestSharedPublicSnapshotAndWriteInvalidation(t *testing.T) {
	f := testHub(t, nil)
	msg := request{Type: "subscribe", Topics: []string{"announcement", "announcement"}}
	a, b := f.connect(t, msg, ""), f.connect(t, msg, "")
	for _, conn := range []*websocket.Conn{a, b} {
		if topics := read(t, conn, "ready").Topics; len(topics) != 1 {
			t.Fatal(topics)
		}
		read(t, conn, "snapshot")
	}
	before := f.reads.Load()
	for range 12 {
		f.hub.publish("", "announcement")
	}
	until := time.Now().Add(3 * time.Second)
	for f.reads.Load() == before && time.Now().Before(until) {
		time.Sleep(5 * time.Millisecond)
	}
	f.write(t, "PATCH", "/admin/api/announcement", "administrator", 200)
	for _, conn := range []*websocket.Conn{a, b} {
		if msg := read(t, conn, "snapshot"); string(msg.Data) != `{"version":1}` {
			t.Fatal("duplicate or stale snapshot", string(msg.Data))
		}
	}
	if f.reads.Load()-before != 2 {
		t.Fatal("expected one shared read per change")
	}
	c := f.connect(t, msg, "")
	read(t, c, "ready")
	if string(read(t, c, "snapshot").Data) != `{"version":1}` {
		t.Fatal("stale reconnect")
	}
}

func TestDirectoryIsolationAndErrorSanitization(t *testing.T) {
	f := testHub(t, nil)
	msg := request{Type: "subscribe", AccessToken: "owner", Topics: []string{"directories"}}
	c := f.connect(t, msg, "")
	read(t, c, "ready")
	if data := read(t, c, "snapshot").Data; !strings.Contains(string(data), "ssh-profiles") {
		t.Fatal(string(data))
	}
	f.write(t, "PUT", "/api/v1/notes/other", "other", 200)
	f.write(t, "PUT", "/api/v1/notes/failed", "owner", 500)
	f.hub.publish("owner", "boards", "workbooks")
	if data := read(t, c, "snapshot").Data; string(data) != `{"changed":["boards","workbooks"]}` {
		t.Fatal(string(data))
	}
	f.write(t, "PUT", "/api/v1/notes/success", "owner", 200)
	if data := read(t, c, "snapshot").Data; string(data) != `{"changed":["notes"]}` {
		t.Fatal(string(data))
	}
	errConn := f.connect(t, request{Type: "subscribe", Topics: []string{"faqs"}}, "")
	read(t, errConn, "ready")
	if failure := read(t, errConn, "error"); failure.Code != "unavailable" || failure.Topic != "faqs" || failure.Data != nil {
		t.Fatal(failure)
	}
}

func TestArrivalRetryUntilAcknowledgmentAndWorkerCancellation(t *testing.T) {
	cancelled := make(chan struct{})
	started := make(chan struct{})
	f := testHub(t, func(u *platform.ClientUpdates) {
		u.Mailbox = func(ctx context.Context, owner string, cursors []map[string]string) ([]platform.MailboxUpdate, time.Duration, error) {
			if cursors[0]["m"] == "1.2" {
				close(started)
				<-ctx.Done()
				close(cancelled)
				return nil, 0, ctx.Err()
			}
			return []platform.MailboxUpdate{{Data: platform.JSON{"version": 1}, Cursors: map[string]string{"m": "1.2"}}}, 150 * time.Millisecond, nil
		}
	})
	c := f.connect(t, request{Type: "subscribe", AccessToken: "owner", Topics: []string{"mailbox"}, After: map[string]string{}}, "")
	read(t, c, "ready")
	read(t, c, "snapshot")
	if err := c.WriteJSON(request{Type: "mailbox-ack", After: map[string]string{"m": "not-offered"}}); err != nil {
		t.Fatal(err)
	}
	read(t, c, "snapshot")
	if err := c.WriteJSON(request{Type: "mailbox-ack", After: map[string]string{"m": "1.2"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteJSON(request{Type: "ping"}); err != nil {
		t.Fatal(err)
	}
	read(t, c, "pong")
	f.hub.publish("owner", "mailbox")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("mailbox cursor not acknowledged")
	}
	c.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight mailbox read survived disconnect")
	}
}
