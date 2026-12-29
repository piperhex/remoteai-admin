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
