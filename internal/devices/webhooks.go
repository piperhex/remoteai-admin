package devices

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// These routes have dedicated bounded decoders after their respective auth checks.
const (
	HookPath              = "/api/v1/webhooks/:hookId"
	HookSettingsPath      = "/api/v1/devices/:deviceId/webhooks"
	AccountHooksPath      = "/api/v1/account/webhooks"
	webhookCapability     = "webhooks-v1"
	accountHookCapability = "webhooks-account-v1"
	maxHookBody           = 128 << 10
	maxHooks              = 20
	maxInbox              = 500
)

// The original webhook protocol can append without checking a saved permission change.
const hookAppendAccessCapability = "webhooks-append-access-v1"

type deviceHook struct {
	ID         string     `json:"id"`
	OwnerID    string     `json:"-"`
	DeviceID   *string    `json:"deviceId"`
	DefaultCwd string     `json:"defaultCwd,omitempty"`
	Name       string     `json:"name"`
	SecretHash []byte     `json:"-"`
	Enabled    bool       `json:"enabled"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	// An old fixed key may predate the per-request target journal.
	LegacyDeviceID  *string `json:"-"`
	TargetsComplete bool    `json:"-"`
}

func (deviceHook) TableName() string { return "device_webhooks" }

type inboxEntry struct {
	ID              string    `json:"id"`
	OwnerID         string    `json:"-"`
	DeviceID        string    `json:"deviceId"`
	Cwd             string    `json:"cwd,omitempty"`
	HookID          string    `json:"hookId"`
	Source          string    `json:"source"`
	RequestID       string    `json:"-"`
	Title           string    `json:"title"`
	Message         string    `json:"message,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
	Handled         bool      `json:"handled"`
	ThreadID        *string   `json:"threadId,omitempty"`
	ForwardDeviceID *string   `json:"forwardDeviceId,omitempty"`
	ForwardTracked  bool      `json:"-"`
}

func (inboxEntry) TableName() string { return "webhook_messages" }

// Keep routing metadata out of the strict PC command protocol.
type incomingHook struct {
	hookCall
	DeviceID *string `json:"deviceId"`
}

type hookCall struct {
	Action    string `json:"action"`
	RequestID string `json:"requestId,omitempty"`
	Message   string `json:"message,omitempty"`
	Title     string `json:"title,omitempty"`
	ThreadID  string `json:"threadId,omitempty"`
	TurnID    string `json:"turnId,omitempty"`
	Search    string `json:"search,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
}

var hookIdentifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var hookKey = regexp.MustCompile(`^whk_[A-Za-z0-9_-]{43}$`)

// The gateway can receive a message while the PC is offline. Accept local absolute
// paths for either OS without looking up a directory on the gateway or waking the PC.
var hookLocalPath = regexp.MustCompile(`^([a-zA-Z]:[\\/]|/([^\\/]|$))`)

func hookText(text string) bool {
	return strings.TrimSpace(text) != "" && len(text) <= 64000 && !strings.ContainsRune(text, 0)
}

func hookLabel(text string, limit int) bool {
	return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= limit &&
		strings.IndexFunc(text, unicode.IsControl) == -1
}

func (a hookCall) validProject() bool {
	if a.Cwd == "" {
		return true
	}
	if !hookLabel(a.Cwd, 4096) {
		return false
	}
	switch a.Action {
	case "message", "device.list", "project.list":
		return hookLocalPath.MatchString(a.Cwd)
	default:
		// Conversation commands retain their existing validation on the target PC.
		return true
	}
}

func (a hookCall) valid() bool {
	if a.RequestID != "" && (!hookIdentifier.MatchString(a.RequestID) || len(a.RequestID) > 64) {
		return false
	}
	if a.Title != "" && !hookLabel(a.Title, 120) || !a.validProject() {
		return false
	}
	// Reject irrelevant inputs rather than turning an ambiguous request into a different operation.
	if a.Action != "conversation.list" && a.Action != "project.list" && (a.Cursor != "" || a.Search != "") ||
		a.Action != "conversation.stop" && a.TurnID != "" {
		return false
	}
	if a.Action == "message" || a.Action == "conversation.create" {
		return hookText(a.Message) && a.ThreadID == "" && (a.Action == "message" || a.RequestID != "")
	}
	if a.Title != "" {
		return false
	}
	if a.Action == "conversation.append" {
		return hookText(a.Message) && a.RequestID != "" && hookIdentifier.MatchString(a.ThreadID)
	}
	if a.Message != "" || a.RequestID != "" {
		return false
	}
	switch a.Action {
	case "device.list":
		return a.ThreadID == ""
	case "project.list", "conversation.list":
		return a.ThreadID == "" && len(a.Cursor) <= 2048 && len(a.Search) <= 512 &&
			!strings.ContainsRune(a.Search+a.Cursor, 0)
	case "conversation.read":
		return hookIdentifier.MatchString(a.ThreadID)
	case "conversation.stop":
		return hookIdentifier.MatchString(a.ThreadID) && hookIdentifier.MatchString(a.TurnID)
	default:
		return false
	}
}

func (g *ControlGateway) registerWebhooks(router *gin.Engine) {
	router.POST(HookPath, noHookCache, g.receiveHook)
	owner := router.Group(HookSettingsPath, noHookCache, g.service.deps.RequireAuth(), g.ownHookDevice)
	owner.GET("", g.hookDashboard)
	owner.POST("", g.manageHook)
	account := router.Group(AccountHooksPath, noHookCache, g.service.deps.RequireAuth())
	account.GET("", g.hookDashboard)
	account.POST("", g.manageHook)
}

func noHookCache(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Set("skipETag", true)
	c.Next()
}

func hookFailure(c *gin.Context, status int, code string) {
	c.AbortWithStatusJSON(status, gin.H{"error": code})
}

// encoding/json accepts duplicate and case-insensitive fields. A second action, message or
// destination must never silently replace what the sender reviewed.
func unambiguousHookObject(raw []byte) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for d.More() {
		name, err := d.Token()
		key, ok := name.(string)
		key = strings.ToLower(key)
		if err != nil || !ok || seen[key] {
			return false
		}
		seen[key] = true
		// Only account inbox reads accept bounded ID lists. Each operation enforces its own limit.
		if key == "ids" {
			var ids []string
			if d.Decode(&ids) != nil || len(ids) == 0 || len(ids) > maxInboxStatuses {
				return false
			}
			continue
		}
		var field *string
		if d.Decode(&field) != nil {
			return false
		}
	}
	return true
}

func hookJSON(c *gin.Context, target any) bool {
	if c.ContentType() != "application/json" {
		hookFailure(c, 415, "json_required")
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxHookBody))
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		hookFailure(c, 413, "too_large")
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err != nil || !utf8.Valid(raw) || !unambiguousHookObject(raw) ||
		decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		hookFailure(c, 400, "invalid_request")
		return false
	}
	return true
}

func issueHookKey() (string, []byte) {
	var seed [32]byte
	rand.Read(seed[:])
	key := "whk_" + base64.RawURLEncoding.EncodeToString(seed[:])
	hash := sha256.Sum256([]byte(key))
	return key, hash[:]
}

func (g *ControlGateway) authenticateHook(c *gin.Context) *deviceHook {
	id := c.Param("hookId")
	auth := c.Request.Header.Values("Authorization")
	key, bearer := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	if len(auth) != 1 || !bearer || !hookKey.MatchString(key) || !deviceIDPattern.MatchString(id) {
		hookFailure(c, 401, "invalid_key")
		return nil
	}
	var hook deviceHook
	err := g.service.deps.DB.WithContext(c.Request.Context()).Where("id = ?", id).Take(&hook).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		hookFailure(c, 503, "unavailable")
		return nil
	}
	digest := sha256.Sum256([]byte(key))
	if subtle.ConstantTimeCompare(hook.SecretHash, digest[:]) != 1 || !hook.Enabled {
		hookFailure(c, 401, "invalid_key")
		return nil
	}
	return &hook
}

func (g *ControlGateway) receiveHook(c *gin.Context) {
	hook := g.authenticateHook(c)
	if hook == nil {
		return
	}
	var call incomingHook
	if !hookJSON(c, &call) {
		return
	}
	if call.Action == "" {
		call.Action = "message"
	}
	if !call.valid() {
		hookFailure(c, 400, "invalid_request")
		return
	}
	if !g.webhookLimits.allow(hook.ID, time.Now()) {
		hookFailure(c, 429, "rate_limited")
		return
	}
	if call.Action == "device.list" {
		g.listHookDevices(c, hook, call)
		return
	}
	device, ok := g.resolveHookDevice(c, hook, call.DeviceID)
	if !ok {
		return
	}
	if call.Action == "message" {
		if call.RequestID == "" {
			call.RequestID = uuid.NewString()
		}
		g.deliverHook(c, hook, device, call.hookCall)
		return
	}
	g.dispatchHook(c, hook, device, call)
}
