package devices

import (
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	maxInboxHeaders  = 50
	maxInboxStatuses = 200
)

type inboxHeader struct {
	ID        string    `json:"id"`
	DeviceID  string    `json:"deviceId"`
	Cwd       string    `json:"cwd,omitempty"`
	HookID    string    `json:"hookId"`
	Source    string    `json:"source"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"createdAt"`
}

// Delivery fields are immutable. A status sync needs only the fields that can
// change under an existing ID. The timestamp is used solely for the cursor.
type inboxStatus struct {
	ID              string    `json:"id"`
	Handled         bool      `json:"handled"`
	ThreadID        *string   `json:"threadId,omitempty"`
	ForwardDeviceID *string   `json:"forwardDeviceId,omitempty"`
	CreatedAt       time.Time `json:"-"`
}

func (s hookSettings) validInboxRead(device string) bool {
	if device != "" || s.DeviceID != "" || s.ID != "" || s.Cwd != nil ||
		s.Name != "" || s.Message != "" || s.ThreadID != "" {
		return false
	}
	if s.Action == "inboxIndex" {
		return s.IDs == nil && len(s.Cursor) <= 128 && len(s.Search) <= 1024 && !strings.ContainsRune(s.Search, 0)
	}
	limit := maxInboxHeaders
	if s.Action == "inboxStatuses" {
		limit = maxInboxStatuses
	}
	if s.Search != "" || s.Cursor != "" || len(s.IDs) == 0 || len(s.IDs) > limit {
		return false
	}
	seen := make(map[string]bool, len(s.IDs))
	for _, id := range s.IDs {
		if !deviceIDPattern.MatchString(id) || seen[strings.ToLower(id)] {
			return false
		}
		seen[strings.ToLower(id)] = true
	}
	return true
}

// Use the original sort pair so a concurrent deletion cannot invalidate a page boundary.
func (g *ControlGateway) hookIndex(c *gin.Context, cursor, search string) gin.H {
	db := g.scopedHooks(c).Model(&inboxEntry{})
	if cursor != "" {
		stamp, id, ok := strings.Cut(cursor, "/")
		created, err := time.Parse(time.RFC3339Nano, stamp)
		if !ok || err != nil || !deviceIDPattern.MatchString(id) {
			hookFailure(c, 400, "invalid_request")
			return nil
		}
		db = db.Where("(created_at, id) < (?, ?)", created, id)
	}
	if term := strings.TrimSpace(search); term != "" {
		// Literal substring search, including % and _, without sending the body to the client.
		db = db.Where("(strpos(lower(source), lower(?)) > 0 OR strpos(lower(title), lower(?)) > 0 OR "+
			"strpos(lower(message), lower(?)) > 0)", term, term, term)
	}
	var index []inboxStatus
	err := db.Select("id,handled,thread_id,forward_device_id,created_at").
		Order("created_at DESC, id DESC").Limit(maxInbox + 1).Find(&index).Error
	if err != nil {
		hookWriteError(c, err)
		return nil
	}
	reply := gin.H{}
	if len(index) > maxInbox {
		index = index[:maxInbox]
		last := index[len(index)-1]
		reply["nextCursor"] = last.CreatedAt.UTC().Format(time.RFC3339Nano) + "/" + last.ID
	}
	reply["index"] = index
	return reply
}

func (g *ControlGateway) hookHeaders(c *gin.Context, ids []string) {
	var items []inboxHeader
	result := g.scopedHooks(c).Model(&inboxEntry{}).
		Select("id,device_id,cwd,hook_id,source,title,created_at").Where("id IN ?", ids).
		Order("created_at DESC, id DESC").Find(&items)
	if result.Error != nil {
		hookWriteError(c, result.Error)
		return
	}
	// Foreign and removed IDs are indistinguishable. Do not return a partial selection.
	if len(items) != len(ids) {
		hookFailure(c, 409, "changed")
		return
	}
	c.JSON(200, gin.H{"headers": items})
}

// Keep missing and foreign messages indistinguishable. Return one result per input in request
// order so the caller can distinguish an unavailable message from an incomplete response.
func (g *ControlGateway) hookStatuses(c *gin.Context, ids []string) {
	type status struct {
		ID      string `json:"id"`
		Handled *bool  `json:"handled"`
	}
	var rows []status
	result := g.scopedHooks(c).Model(&inboxEntry{}).Select("id,handled").Where("id IN ?", ids).Find(&rows)
	if result.Error != nil {
		hookWriteError(c, result.Error)
		return
	}
	byID := make(map[string]*bool, len(rows))
	for _, row := range rows {
		byID[row.ID] = row.Handled
	}
	statuses := make([]status, len(ids))
	for i, id := range ids {
		statuses[i] = status{ID: id, Handled: byID[strings.ToLower(id)]}
	}
	c.JSON(200, gin.H{"statuses": statuses})
}
