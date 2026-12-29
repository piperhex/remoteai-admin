package clientupdates

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

const retryDelay = 10 * time.Second

type recipient struct {
	*subscription
	cursors map[string]string
}

func (f *feed) recipients() []recipient {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	group := make([]recipient, 0, len(f.members))
	for sub := range f.members {
		group = append(group, recipient{sub, sub.after})
	}
	return group
}

func (f *feed) principal() (*platform.Principal, error) {
	if f.owner == "" {
		return nil, nil
	}
	// A burst of topics for the same account shares an in-flight live check.
	// Authorization decisions are never cached between reads.
	value, err, _ := f.hub.principals.Do(f.owner, func() (any, error) {
		ctx, cancel := platform.DatabaseContext(f.hub.ctx)
		defer cancel()
		return f.hub.sources.Principal(ctx, f.owner)
	})
	user, _ := value.(*platform.Principal)
	if err == nil && (user == nil || user.ID != f.owner || !allowed(user, f.key.name)) {
		return nil, platform.NewError(401, "Unauthorized")
	}
	return user, err
}

func (f *feed) refresh() (delay time.Duration) {
	group := f.recipients()
	if len(group) == 0 || f.ctx.Err() != nil {
		return 0
	}
	defer func() {
		if recover() != nil {
			slog.Error("client snapshot failed", "topic", f.key.name)
			delay = f.failure(group, errors.New("snapshot error"))
		}
	}()
	user, err := f.principal()
	if err != nil {
		return f.failure(group, err)
	}
	if f.key.name == "directories" {
		return f.sendDirectories(group, user)
	}
	if f.key.name == "mailbox" {
		return f.mailbox(group)
	}
	if f.key.name == "profile" {
		clients := make([]*client, 0, len(group))
		for _, sub := range group {
			if sub.client.session != "" {
				clients = append(clients, sub.client)
			}
		}
		f.hub.verifySessions(clients, false)
	}
	if f.key.name == "accounts" {
		return f.accounts(group, user)
	}
	value, delay, err := f.load(group, user)
	if err != nil {
		return f.failure(group, err)
	}
	if f.key.name == "account-usage" || f.key.name == "oauth" || adminTopic(f.key.name) {
		// A slow upstream call must not outlive a permission revocation.
		if _, err := f.principal(); err != nil {
			return f.failure(group, err)
		}
		if adminTopic(f.key.name) {
			clients := make([]*client, 0, len(group))
			for _, sub := range group {
				if sub.client.session != "" {
					clients = append(clients, sub.client)
				}
			}
			f.hub.verifySessions(clients, true)
		}
	}
	frame, err := snapshot(f.key.name, value)
	if err != nil {
		return f.failure(group, err)
	}
	if publicTopic(f.key.name) {
		f.hub.mu.Lock()
		if len(f.wake) == 0 {
			f.public, f.cachedAt = frame, time.Now()
		}
		f.hub.mu.Unlock()
	}
	for _, sub := range group {
		if sub.last == frame.hash {
			continue
		}
		if f.key.name == "profile" && !sub.revalidate(user) {
			sub.client.close(4001)
			continue
		}
		if !sub.hidden {
			sub.client.send(frame.data)
		}
		sub.last = frame.hash
	}
	return delay
}

// Profile revisions can change permissions without changing the access JWT.
// Recheck active scopes and recompute metadataEditable on a committed role edit.
func (sub *subscription) revalidate(user *platform.Principal) bool {
	for _, other := range sub.client.subs {
		if !allowed(user, other.feed.key.name) {
			return false
		}
		if sub.last != ([sha256.Size]byte{}) && other.feed.key.name == "accounts" {
			other.feed.signal()
		}
	}
	return true
}

func (f *feed) load(group []recipient, user *platform.Principal) (any, time.Duration, error) {
	sources, name := f.hub.sources, f.key.name
	ctx, cancel := context.WithTimeout(f.ctx, 45*time.Second)
	defer cancel()
	switch name {
	case "profile":
		return user, 30 * time.Second, nil
	case "devices", "providers", "port-mappings", "screen-power":
		return sources.Devices(ctx, name, f.owner, f.key.device)
	case "usage-quotas":
		return sources.Quotas(ctx, f.owner)
	case "releases":
		return sources.Releases(), 5 * time.Minute, nil
	case "codex-status":
		return readCodexStatus(ctx)
	case "oauth":
		return sources.OAuth(ctx, user, f.key.session, f.key.embedded)
	case "admin-official-oauth":
		return sources.OfficialOAuth(ctx, user, f.key.session)
	case "admin-lounge-presence":
		return sources.AdminPresence(), 5 * time.Second, nil
	case "admin-bandwidth", "admin-turn-quota", "admin-traffic", "admin-traffic-user":
		return sources.AdminContent(ctx, name, f.key.traffic)
	case "account-usage":
		interval := group[0].interval
		for _, sub := range group[1:] {
			interval = min(interval, sub.interval)
		}
		data, err := sources.AccountUsage(f.ctx, f.owner, f.key.device, interval)
		return data, interval, err
	default:
		data, err := sources.Content(ctx, name)
		if name == "currency-rates" {
			return data, 15 * time.Minute, err
		}
		return data, 0, err
	}
}

type encoded struct {
	data []byte
	hash [sha256.Size]byte
}

func snapshot(topic string, value any) (encoded, error) {
	data := platform.JSONValue(value)
	raw, err := json.Marshal(platform.JSON{"type": "snapshot", "topic": topic, "data": data})
	if err != nil {
		return encoded{}, err
	}
	frame := encoded{data: raw, hash: sha256.Sum256(raw)}
	if topic == "usage-quotas" || topic == "admin-turn-quota" {
		// Ignore observation timestamps when comparing quota revisions.
		if projection, ok := data.(platform.JSON); ok {
			projection = maps.Clone(projection)
			if topic == "admin-turn-quota" {
				delete(projection, "checkedAt")
			} else {
				delete(projection, "updatedAt")
			}
			fields, _ := json.Marshal(projection)
			frame.hash = sha256.Sum256(fields)
		}
	}
	return frame, nil
}

func (f *feed) accounts(group []recipient, user *platform.Principal) time.Duration {
	byView := map[platform.AccountView][]recipient{}
	views := []platform.AccountView{}
	for _, sub := range group {
		if len(byView[sub.view]) == 0 {
			views = append(views, sub.view)
		}
		byView[sub.view] = append(byView[sub.view], sub)
	}
	ctx, cancel := platform.DatabaseContext(f.ctx)
	defer cancel()
	results, err := f.hub.sources.Accounts(ctx, user, views)
	if err != nil {
		return f.failure(group, err)
	}
	if _, err = f.principal(); err != nil {
		return f.failure(group, err)
	}
	for _, view := range views {
		data, ok := results[view]
		if !ok {
			return f.failure(group, errors.New("missing account projection"))
		}
		frame, err := snapshot(view.Topic, data)
		if err != nil {
			return f.failure(group, err)
		}
		for _, sub := range byView[view] {
			if sub.last != frame.hash {
				sub.client.send(frame.data)
				sub.last = frame.hash
			}
		}
	}
	return 0
}

func (f *feed) sendDirectories(group []recipient, user *platform.Principal) time.Duration {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	for _, sub := range group {
		if len(sub.dirty) == 0 {
			continue
		}
		changed := []string{}
		for _, name := range directories {
			if sub.dirty[name] && (name != "official-usage" || allowed(user, "usage-quotas")) {
				changed = append(changed, name)
			}
		}
		clear(sub.dirty)
		if len(changed) > 0 {
			sub.client.sendJSON(platform.JSON{"type": "snapshot", "topic": "directories", "data": platform.JSON{"changed": changed}})
		}
	}
	return 0
}

func (f *feed) mailbox(group []recipient) time.Duration {
	after := make([]map[string]string, len(group))
	for i, sub := range group {
		after[i] = sub.cursors
	}
	values, interval, err := f.hub.sources.Mailbox(f.ctx, f.owner, after)
	if err != nil || len(values) != len(group) {
		return f.failure(group, err)
	}
	if _, err := f.principal(); err != nil {
		return f.failure(group, err)
	}
	for i, sub := range group {
		value := values[i]
		frame, err := snapshot("mailbox", value.Data)
		if err != nil {
			return f.failure(group, err)
		}
		f.hub.mu.Lock()
		if maps.Equal(sub.after, sub.cursors) {
			sub.offered = value.Cursors
			pending := false
			for account, cursor := range value.Cursors {
				pending = pending || sub.cursors[account] != cursor
			}
			if pending || sub.last != frame.hash {
				sub.client.send(frame.data)
				sub.last = frame.hash
			}
		} else {
			f.signal()
		}
		f.hub.mu.Unlock()
	}
	return interval
}

func (f *feed) failure(group []recipient, err error) time.Duration {
	if f.ctx.Err() != nil {
		return 0
	}
	code, delay := "unavailable", retryDelay
	var failure *platform.HTTPError
	if errors.As(err, &failure) {
		switch failure.Status {
		case 401:
			for _, sub := range group {
				sub.client.close(4001)
			}
			return 0
		case 403:
			code, delay = "forbidden", 0
		case 404:
			if f.key.name == "oauth" || f.key.name == "admin-official-oauth" {
				code, delay = "expired", 0
			}
		case 409:
			if f.key.name == "screen-power" {
				code, delay = "device_offline", 5*time.Second
			}
			if f.key.name == "account-usage" {
				code, delay = "device_offline", time.Minute
			}
		}
	}
	for _, sub := range group {
		if !sub.hidden {
			topic := f.key.name
			if sub.view.Topic != "" {
				topic = sub.view.Topic
			}
			sub.client.sendError(topic, code)
			sub.last = [sha256.Size]byte{}
		}
	}
	return delay
}
