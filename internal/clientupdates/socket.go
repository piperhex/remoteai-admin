package clientupdates

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const (
	maxTopics        = 24
	maxSubscriptions = 48
	maxQueuedBytes   = 64 << 20
	pingInterval     = 25 * time.Second
	readTimeout      = 75 * time.Second
)

type request struct {
	Type                string                `json:"type"`
	Topics              []string              `json:"topics"`
	AccessToken         string                `json:"accessToken"`
	DeviceID            string                `json:"deviceId"`
	After               map[string]string     `json:"after"`
	SessionID           string                `json:"sessionId"`
	Embedded            bool                  `json:"embedded"`
	UsageDeviceID       string                `json:"usageDeviceId"`
	UsageRefreshSeconds int                   `json:"usageRefreshSeconds"`
	Traffic             platform.TrafficQuery `json:"traffic"`
	TrafficUser         platform.TrafficQuery `json:"trafficUser"`
}

type client struct {
	hub       *Hub
	conn      *websocket.Conn
	out       chan []byte
	done      chan struct{}
	closeOnce sync.Once
	bytes     atomic.Int64
	owner     string
	admin     bool
	session   string
	expires   time.Time
	subs      []*subscription
}

func (h *Hub) serve(c *gin.Context) {
	// Cross-origin Web clients authenticate explicitly, never by cookie or URL.
	if c.Request.URL.RawQuery != "" || !websocket.IsWebSocketUpgrade(c.Request) {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	select {
	case h.connections <- struct{}{}:
		defer func() { <-h.connections }()
	default:
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	cl := &client{hub: h, conn: conn, admin: c.FullPath() == AdminPath, out: make(chan []byte, maxTopics+8), done: make(chan struct{})}
	defer cl.close(websocket.CloseNormalClosure)
	stop := context.AfterFunc(h.ctx, func() { cl.close(websocket.CloseGoingAway) })
	defer stop()
	conn.SetReadLimit(16 << 10)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	msg, err := cl.read()
	if err != nil || msg.Type != "subscribe" || len(msg.Topics) == 0 || len(msg.Topics) > maxTopics || !validCursors(msg.After) {
		cl.close(4002)
		return
	}
	if !cl.subscribe(msg, c.GetHeader("Origin") != "") {
		return
	}
	defer h.remove(cl)
	go cl.write()
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(readTimeout)) })
	window, count := time.Now(), 0
	for {
		message, err := cl.read()
		if err != nil {
			return
		}
		if time.Since(window) > time.Minute {
			window, count = time.Now(), 0
		}
		count++
		if count > 120 {
			cl.close(4008)
			return
		}
		switch message.Type {
		case "ping":
			cl.send([]byte(`{"type":"pong"}`))
		case "mailbox-ack":
			if !cl.admin && message.After != nil && validCursors(message.After) && h.ack(cl, message.After) {
				continue
			}
			cl.sendError("mailbox", "invalid_ack")
		default:
			cl.sendError("", "invalid_message")
		}
	}
}

func (cl *client) read() (request, error) {
	kind, data, err := cl.conn.ReadMessage()
	var value request
	if err != nil || kind != websocket.TextMessage || json.Unmarshal(data, &value) != nil {
		return value, errors.New("invalid frame")
	}
	return value, nil
}

func validCursors(after map[string]string) bool {
	if len(after) > 32 {
		return false
	}
	data, _ := json.Marshal(after)
	return len(data) <= 4096
}

func (cl *client) subscribe(msg request, browser bool) bool {
	if cl.admin && msg.AccessToken == "" {
		cl.close(4001)
		return false
	}
	var user *platform.Principal
	if msg.AccessToken != "" {
		ctx, cancel := platform.DatabaseContext(cl.hub.ctx)
		var err error
		var session string
		user, cl.expires, session, err = cl.hub.sources.Authenticate(ctx, msg.AccessToken)
		cancel()
		if err != nil || user == nil || user.ID == "" || !cl.expires.After(time.Now()) {
			var failure *platform.HTTPError
			if err != nil && !errors.As(err, &failure) {
				cl.close(websocket.CloseInternalServerErr)
			} else {
				cl.close(4001)
			}
			return false
		}
		cl.owner = user.ID
		if session != "" {
			cl.session = revocationKey(user.ID, session)
			if !cl.hub.verifySessions([]*client{cl}, true) {
				return false
			}
		}
	}
	topics := []string{}
	rejected := map[string]string{}
	validate := validateTopic
	if cl.admin {
		validate = validateAdminTopic
	}
	for _, name := range msg.Topics {
		if slices.Contains(topics, name) {
			continue
		}
		if code := validate(user, name, msg, browser); code != "" {
			rejected[name] = code
		} else {
			topics = append(topics, name)
		}
	}
	if cl.admin && len(topics) == 0 {
		code := 4002
		for _, reason := range rejected {
			if reason == "forbidden" {
				code = 4003
			}
		}
		cl.close(code)
		return false
	}
	if len(topics) == 0 && user == nil {
		for _, code := range rejected {
			if code == "unauthorized" {
				cl.close(4001)
				return false
			}
		}
	}
	cl.sendJSON(platform.JSON{"type": "ready", "topics": topics})
	for name, code := range rejected {
		cl.sendError(name, code)
	}
	if !cl.hub.add(cl, topics, msg) {
		if cl.hub.revocations.contains(cl.session) {
			cl.close(4001)
		} else {
			cl.close(4008)
		}
		return false
	}
	return true
}

func validateTopic(user *platform.Principal, name string, msg request, browser bool) string {
	if publicTopic(name) {
		return ""
	}
	switch name {
	case "profile", "mailbox", "providers", "devices", "directories", "accounts", "web-accounts", "native-accounts", "usage-quotas", "account-usage", "oauth", "port-mappings", "screen-power":
	default:
		return "unknown_topic"
	}
	if user == nil {
		return "unauthorized"
	}
	if !allowed(user, name) || name == "accounts" && (browser || !validDevice(msg.DeviceID)) {
		return "forbidden"
	}
	if name == "oauth" && (len(msg.SessionID) < 40 || len(msg.SessionID) > 90) {
		return "expired"
	}
	if name == "screen-power" && !validDevice(msg.DeviceID) {
		return "invalid_settings"
	}
	if name == "account-usage" && (msg.UsageRefreshSeconds < 60 || msg.UsageRefreshSeconds > 86400 ||
		msg.UsageDeviceID != "" && !validDevice(msg.UsageDeviceID)) {
		return "invalid_settings"
	}
	return ""
}

func validDevice(id string) bool {
	v, err := uuid.Parse(id)
	return err == nil && strings.EqualFold(v.String(), id) && v.Version() >= 1 && v.Version() <= 5 && v.Variant() == uuid.RFC4122
}

func allowed(user *platform.Principal, name string) bool {
	if permissions, ok := adminTopics[name]; ok {
		return user != nil && platform.HasPermissions(user, permissions, true)
	}
	switch name {
	case "accounts", "web-accounts", "native-accounts", "usage-quotas", "account-usage":
		return platform.HasPermissions(user, []string{"self.accounts.read"}, false)
	case "oauth":
		return platform.HasPermissions(user, []string{"self.accounts.write"}, false)
	default:
		return user != nil
	}
}

func publicTopic(name string) bool {
	switch name {
	case "announcement", "notifications", "faqs", "currency-rates", "token-cost-presets", "title-settings", "update-sharing", "releases", "codex-status":
		return true
	}
	return false
}

func (cl *client) sendError(topic, code string) {
	err := platform.JSON{"type": "error", "code": code}
	if topic != "" {
		err["topic"] = topic
	}
	cl.sendJSON(err)
}

func (cl *client) sendJSON(value any) {
	raw, err := json.Marshal(value)
	if err == nil {
		cl.send(raw)
	}
}

func (cl *client) send(data []byte) {
	select {
	case <-cl.done:
		return
	default:
	}
	if cl.bytes.Add(int64(len(data))) <= maxQueuedBytes {
		select {
		case cl.out <- data:
			return
		default:
		}
	}
	cl.bytes.Add(-int64(len(data)))
	// Never let a stalled connection block other subscribers.
	go cl.close(4008)
}

func (cl *client) write() {
	heartbeat := time.NewTicker(pingInterval)
	defer heartbeat.Stop()
	defer cl.close(websocket.CloseGoingAway)
	var expired <-chan time.Time
	if !cl.expires.IsZero() {
		timer := time.NewTimer(time.Until(cl.expires))
		defer timer.Stop()
		expired = timer.C
	}
	for {
		select {
		case <-cl.done:
			return
		case <-expired:
			cl.close(4001)
			return
		case data := <-cl.out:
			cl.bytes.Add(-int64(len(data)))
			select {
			case <-cl.done:
				return
			default:
			}
			if !cl.expires.IsZero() && !time.Now().Before(cl.expires) {
				cl.close(4001)
				return
			}
			_ = cl.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if cl.conn.WriteMessage(websocket.TextMessage, data) != nil {
				return
			}
		case <-heartbeat.C:
			if cl.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				return
			}
		}
	}
}

func (cl *client) close(code int) {
	cl.closeOnce.Do(func() {
		close(cl.done)
		_ = cl.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(time.Second))
		_ = cl.conn.Close()
	})
}
