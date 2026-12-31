package devices

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

type controlSession struct {
	owner, device, kind string
	expires             time.Time
	accountAuthSync     bool
	webhooks            bool
	accountHooks        bool
	appendAccess        bool
}
type pendingCommand struct {
	peer     *peer
	readOnly bool
	result   chan commandReply
}
type commandReply struct {
	data platform.JSON
	err  error
}
type commandTarget struct {
	owner, id    string
	interactive  bool
	readOnly     bool
	webhooks     bool
	accountHooks bool
	appendAccess bool
}

var errInteractiveHostRequired = errors.New("interactive desktop host required")

type ControlGateway struct {
	revokeDesktopService func(string, string)
	service              *Service
	mu                   sync.Mutex
	sessions             map[*peer]controlSession
	sockets              map[string]*peer
	subscribers          map[string]map[*peer]bool
	pending              map[string]pendingCommand
	updates              map[string]pendingAppUpdate
	updateWatches        map[*peer]string
	commands             map[string]pendingRemoteCommand
	commandPolicyMu      sync.Mutex
	commandLimit         atomic.Int64
	accountUsage         map[string]pendingAccountUsage
	usageStream          *usageStream
	updatePeers          *updatePeerTracker
	updateCluster        *updatePeerCluster
	webhookLimits        webhookLimits
	webhookOrigin        string
}

func newControlGateway(service *Service) *ControlGateway {
	gateway := &ControlGateway{service: service, webhookOrigin: uuid.NewString(),
		sessions: map[*peer]controlSession{}, sockets: map[string]*peer{},
		subscribers: map[string]map[*peer]bool{}, pending: map[string]pendingCommand{},
		updates: map[string]pendingAppUpdate{}, commands: map[string]pendingRemoteCommand{},
		updateWatches: map[*peer]string{},
		accountUsage:  map[string]pendingAccountUsage{},
		updatePeers:   newUpdatePeerTracker(service), updateCluster: newUpdatePeerCluster(service)}
	gateway.updatePeers.watches = newUpdateWatchSet(service, gateway.locallyAvailable)
	if service != nil && service.deps != nil {
		gateway.refreshRemoteCommandPolicy()
		service.deps.RemoteCommandPolicyChanged = gateway.refreshRemoteCommandPolicy
	}
	return gateway
}

func (g *ControlGateway) serve(c *gin.Context) {
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(100 * 1024 * 1024) // Matches ws' device gateway default, separate from chat's 48 KiB cap.
	client := newPeer(conn)
	timer := time.AfterFunc(authTimeout, func() { client.close(4001, "Authentication timed out") })
	defer timer.Stop()
	defer client.terminate()
	defer g.disconnect(client)
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		message, err := parseObject(raw)
		if err == nil {
			err = g.receive(client, message, timer)
		}
		if err != nil {
			client.close(4001, "Invalid message")
			return
		}
	}
}

func (g *ControlGateway) receive(client *peer, message platform.JSON, timer *time.Timer) error {
	g.mu.Lock()
	session, authenticated := g.sessions[client]
	g.mu.Unlock()
	if !authenticated {
		if message["type"] == "authenticate" {
			return g.authenticateDevice(client, message, timer)
		}
		if message["type"] == "subscribe-devices" {
			return g.subscribe(client, message, timer)
		}
		return errors.New("authentication required")
	}
	if session.kind == "subscriber" && message["type"] == "app-update" {
		if !session.expires.IsZero() && !time.Now().Before(session.expires) {
			return errors.New("authentication expired")
		}
		g.requestAppUpdate(client, session, message)
		return nil
	}
	if session.kind == "subscriber" && message["type"] == "account-usage" {
		if !session.expires.IsZero() && !time.Now().Before(session.expires) {
			return errors.New("authentication expired")
		}
		g.requestAccountUsage(client, session, message)
		return nil
	}
	if session.kind == "device" && message["type"] == "account-usage-result" {
		g.receiveAccountUsage(client, session, message)
		return nil
	}
	if message["type"] == "update-peer-advertise" || message["type"] == "update-peer-find" ||
		message["type"] == "update-peer-done" {
		g.receiveUpdatePeer(client, session, message)
		return nil
	}
	if session.kind == "device" && message["type"] == "app-update-result" {
		g.receiveAppUpdate(client, session, message)
		return nil
	}
	if session.kind == "device" && message["type"] == "app-update-progress" {
		g.pushUpdateProgress(client, session, message)
		return nil
	}
	if session.kind == "subscriber" && message["type"] == "remote-command" {
		if !session.expires.IsZero() && !time.Now().Before(session.expires) {
			return errors.New("authentication expired")
		}
		g.requestRemoteCommand(client, session, message)
		return nil
	}
	if session.kind == "device" && message["type"] == "remote-command-result" {
		g.receiveRemoteCommand(client, session, message)
		return nil
	}
	if session.kind != "device" || message["type"] != "switch-result" {
		return nil
	}
	command, _ := message["commandId"].(string)
	g.mu.Lock()
	pending, exists := g.pending[command]
	if !exists || pending.peer != client {
		g.mu.Unlock()
		return nil
	}
	delete(g.pending, command)
	g.mu.Unlock()
	var result error
	if !javascriptTruthy(message["success"]) {
		detail, _ := message["error"].(string)
		if detail == "" {
			detail = "The device command failed"
		}
		result = errors.New(detail)
	}
	data, _ := message["data"].(map[string]any)
	pending.result <- commandReply{data: data, err: result}
	if pending.readOnly {
		return nil
	}
	return g.service.touch(session.owner, session.device)
}

func javascriptTruthy(value interface{}) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case float64:
		return typed != 0
	default:
		return true
	}
}

var deviceIDPattern = regexp.MustCompile(
	`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`,
)

func (g *ControlGateway) authenticateDevice(client *peer, message platform.JSON, timer *time.Timer) error {
	token, _ := message["accessToken"].(string)
	id, _ := message["deviceId"].(string)
	owner, expires, err := g.service.deviceIdentity(token, id)
	if err != nil {
		return err
	}
	client.serviceHost.Store(isServiceCredential(token))
	if !deviceIDPattern.MatchString(id) {
		return errors.New("invalid device id")
	}
	var device *Device
	if client.serviceHost.Load() {
		device, err = g.service.owned(owner, id)
	} else {
		device, err = g.service.register(owner, message)
	}
	if err != nil {
		return err
	}
	if client.closed.Load() {
		return errors.New("connection closed")
	}
	timer.Stop()
	g.mu.Lock()
	previous := g.sockets[owner+":"+id]
	if client.serviceHost.Load() && previous != nil && !previous.closed.Load() && !previous.serviceHost.Load() {
		g.mu.Unlock()
		client.close(4008, "Interactive host is active")
		return nil
	}
	before := g.sessions[previous]
	session := controlSession{owner: owner, device: id, kind: "device", expires: expires,
		accountAuthSync: hasAccountAuthSync(message), webhooks: acceptsWebhooks(client, message),
		accountHooks: acceptsAccountHooks(message), appendAccess: acceptsHookAppendAccess(message)}
	g.sessions[client] = session
	g.sockets[owner+":"+id] = client
	g.mu.Unlock()
	if client.serviceHost.Load() {
		time.AfterFunc(time.Until(expires), func() { client.close(4001, "Service session expired") })
	}
	if previous != nil && previous != client {
		previous.close(4000, "Replaced by a newer connection")
	}
	client.send(platform.JSON{"type": "authenticated", "deviceId": id}, nil)
	if g.usageStream != nil {
		g.usageStream.presence(owner, id, true)
	}
	g.service.deps.Updates.Notify(owner, "devices", "account-usage")
	g.broadcast(owner, platform.JSON{"type": "device-online", "device": deviceStatus{*device, true}})
	g.notifyHookTarget(before, session, client)
	return nil
}

func (g *ControlGateway) subscribe(client *peer, message platform.JSON, timer *time.Timer) error {
	token, _ := message["accessToken"].(string)
	owner, expires, err := socketIdentity(g.service.deps, token)
	if err != nil {
		return err
	}
	timer.Stop()
	g.mu.Lock()
	g.sessions[client] = controlSession{owner: owner, kind: "subscriber", expires: expires,
		accountHooks: acceptsAccountHooks(message)}
	if g.subscribers[owner] == nil {
		g.subscribers[owner] = map[*peer]bool{}
	}
	g.subscribers[owner][client] = true
	g.mu.Unlock()
	devices, err := g.statuses(owner)
	if err != nil {
		return err
	}
	client.send(platform.JSON{"type": "devices-snapshot", "devices": devices}, nil)
	return nil
}

func (g *ControlGateway) online(owner, id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	client := g.sockets[owner+":"+id]
	return client != nil && !client.closed.Load()
}

func (g *ControlGateway) broadcast(owner string, message platform.JSON) {
	g.mu.Lock()
	clients := make([]*peer, 0, len(g.subscribers[owner]))
	for client := range g.subscribers[owner] {
		clients = append(clients, client)
	}
	g.mu.Unlock()
	for _, client := range clients {
		client.send(message, nil)
	}
}

func (g *ControlGateway) command(owner, id string, command platform.JSON) error {
	_, err := g.requestCommand(context.Background(), commandTarget{owner: owner, id: id}, command)
	return err
}

func (g *ControlGateway) requestCommand(ctx context.Context, target commandTarget, command platform.JSON) (platform.JSON, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	commandID := uuid.NewString()
	g.mu.Lock()
	client := g.sockets[target.owner+":"+target.id]
	session := g.sessions[client]
	if target.webhooks && !session.webhooks || target.accountHooks && !session.accountHooks ||
		target.appendAccess && !session.appendAccess {
		g.mu.Unlock()
		return nil, errInteractiveHostRequired
	}
	if target.interactive && (client == nil || client.closed.Load() || client.serviceHost.Load()) {
		g.mu.Unlock()
		return nil, errInteractiveHostRequired
	}
	if client == nil || client.closed.Load() {
		g.mu.Unlock()
		return nil, errors.New("Device is offline")
	}
	result := make(chan commandReply, 1)
	g.pending[commandID] = pendingCommand{peer: client, readOnly: target.readOnly, result: result}
	command["commandId"] = commandID
	client.send(command, nil)
	g.mu.Unlock()
	timer := time.NewTimer(25 * time.Second)
	defer timer.Stop()
	defer func() { g.mu.Lock(); delete(g.pending, commandID); g.mu.Unlock() }()
	select {
	case reply := <-result:
		return reply.data, reply.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errors.New("Timed out while waiting for the device command")
	}
}

func (g *ControlGateway) disconnect(client *peer) {
	g.mu.Lock()
	g.disconnectAppUpdates(client)
	g.disconnectRemoteCommands(client)
	g.disconnectAccountUsage(client)
	g.updatePeers.disconnect(client)
	if g.updateCluster != nil {
		g.updateCluster.disconnect(client)
	}
	session, exists := g.sessions[client]
	delete(g.sessions, client)
	if !exists {
		g.mu.Unlock()
		return
	}
	if session.kind == "subscriber" {
		delete(g.subscribers[session.owner], client)
		if len(g.subscribers[session.owner]) == 0 {
			delete(g.subscribers, session.owner)
		}
		g.mu.Unlock()
		return
	}
	wasCurrent := g.sockets[session.owner+":"+session.device] == client
	if wasCurrent {
		delete(g.sockets, session.owner+":"+session.device)
	}
	for id, pending := range g.pending {
		if pending.peer != client {
			continue
		}
		delete(g.pending, id)
		pending.result <- commandReply{err: errors.New("Device disconnected before the command completed")}
	}
	g.mu.Unlock()
	if !wasCurrent {
		return
	}
	if g.usageStream != nil {
		g.usageStream.presence(session.owner, session.device, false)
	}
	if err := g.service.touch(session.owner, session.device); err != nil {
		slog.Warn("device last seen update failed", "error", err)
		g.service.deps.Updates.Notify(session.owner, "devices")
	}
	g.broadcast(session.owner, platform.JSON{"type": "device-offline", "deviceId": session.device,
		"lastSeenAt": time.Now().UTC()})
	if session.webhooks {
		g.notifyHooks(session.owner, "")
	}
}

type deviceStatus struct {
	Device
	Online bool `json:"online"`
}

func (g *ControlGateway) statuses(owner string) ([]deviceStatus, error) {
	return g.statusesContext(context.Background(), owner)
}

func (g *ControlGateway) statusesContext(ctx context.Context, owner string) ([]deviceStatus, error) {
	devices, err := g.service.cachedDirectory(ctx, owner)
	result := make([]deviceStatus, 0, len(devices))
	for _, device := range devices {
		if device.Capabilities == nil {
			device.Capabilities = []string{}
		}
		result = append(result, deviceStatus{device, g.online(owner, device.DeviceID)})
	}
	return result, err
}
