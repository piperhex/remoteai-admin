package platform

import (
	"context"
	"time"
)

// ClientUpdates binds the WebSocket transport to the existing HTTP services.
// Readers are installed once during startup. Only identifiers are published.
type ClientUpdates struct {
	Authenticate  func(context.Context, string) (*Principal, time.Time, string, error)
	RevokeSession func(string, string, time.Duration)
	Principal     func(context.Context, string) (*Principal, error)
	Content       func(context.Context, string) (any, error)
	AdminContent  func(context.Context, string, TrafficQuery) (any, time.Duration, error)
	AdminPresence func() JSON
	OfficialOAuth func(context.Context, *Principal, string) (any, time.Duration, error)
	Accounts      func(context.Context, *Principal, []AccountView) (map[AccountView]any, error)
	Quotas        func(context.Context, string) (any, time.Duration, error)
	Devices       func(context.Context, string, string, string) (any, time.Duration, error)
	Mailbox       func(context.Context, string, []map[string]string) ([]MailboxUpdate, time.Duration, error)
	OAuth         func(context.Context, *Principal, string, bool) (any, time.Duration, error)
	AccountUsage  func(context.Context, string, string, time.Duration) (any, error)
	Releases      func() JSON
	Changed       func(owner string, topics ...string)
	Close         func()
}

// TrafficQuery is part of a feed's identity. List and detail views use
// separate queries, since a drawer can display another month.
type TrafficQuery struct {
	Month     string `json:"month"`
	Search    string `json:"search"`
	Page      int    `json:"page"`
	PageSize  int    `json:"pageSize"`
	SortBy    string `json:"sortBy"`
	SortOrder string `json:"sortOrder"`
	UserID    string `json:"userId"`
}

type MailboxUpdate struct {
	Data    any
	Cursors map[string]string
}

type AccountView struct {
	Topic    string
	DeviceID string
}

func (u *ClientUpdates) Notify(owner string, topics ...string) {
	if u.Changed != nil {
		u.Changed(owner, topics...)
	}
}
