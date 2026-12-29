package clientupdates

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

// Management subscriptions have a separate path, no public topics, and the
// same permission alternatives as their corresponding administration routes.
var adminTopics = map[string][]string{
	"admin-bandwidth":       {"admin.dashboard.read"},
	"admin-traffic":         {"admin.chat-traffic.read"},
	"admin-traffic-user":    {"admin.chat-traffic.read"},
	"admin-turn-quota":      {"admin.chat-settings.read"},
	"admin-lounge-presence": {"admin.users.read"},
	"admin-official-oauth":  {"admin.official-accounts.manage", "admin.official-accounts.manage-own"},
}

var adminOAuthSession = regexp.MustCompile(`^[A-Za-z0-9_-]{40,50}$`)

func adminTopic(name string) bool {
	_, ok := adminTopics[name]
	return ok
}

func validateAdminTopic(user *platform.Principal, name string, msg request, _ bool) string {
	if !adminTopic(name) {
		return "unknown_topic"
	}
	if !allowed(user, name) {
		return "forbidden"
	}
	switch name {
	case "admin-traffic":
		q := msg.Traffic
		if !validMonth(q.Month) || q.UserID != "" || q.Page < 1 || q.Page > 1000000 ||
			q.PageSize < 1 || q.PageSize > 100 || len(q.Search) > 1024 || strings.ContainsRune(q.Search, 0) ||
			!slices.Contains([]string{"monthBytes", "monthUsedBytes", "totalBytes"}, q.SortBy) ||
			(q.SortOrder != "asc" && q.SortOrder != "desc") {
			return "invalid_settings"
		}
	case "admin-traffic-user":
		q := msg.TrafficUser
		id, err := uuid.Parse(q.UserID)
		if err != nil || !strings.EqualFold(id.String(), q.UserID) || !validMonth(q.Month) ||
			q != (platform.TrafficQuery{Month: q.Month, UserID: q.UserID}) {
			return "invalid_settings"
		}
	case "admin-official-oauth":
		if !adminOAuthSession.MatchString(msg.SessionID) {
			return "expired"
		}
	}
	return ""
}

func validMonth(value string) bool {
	month, err := time.Parse("2006-01", value)
	return err == nil && month.Year() >= 2000 && month.Year() <= 9999
}
