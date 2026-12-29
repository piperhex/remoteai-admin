package mailbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"golang.org/x/sync/errgroup"
)

func inboxStatus(conn *client.Client) (*imap.MailboxStatus, error) {
	return conn.Status("INBOX", []imap.StatusItem{imap.StatusUnseen, imap.StatusUidValidity, imap.StatusUidNext,
		imap.StatusMessages})
}

type observation struct {
	count   *uint32
	update  inboxUpdate
	version string
}

func (s *service) observe(ctx context.Context, a account, after map[string]string) observation {
	result, updates := s.observeCursors(ctx, a, []map[string]string{after})
	result.update = updates[after[a.ID]]
	return result
}

// One IMAP STATUS and unread count per account, even when several browsers
// and phones subscribe. Distinct Android cursors share the same IMAP lease.
func (s *service) observeCursors(ctx context.Context, a account, cursors []map[string]string) (observation, map[string]inboxUpdate) {
	credential, err := s.accessCredential(ctx, a)
	if err != nil {
		return observation{}, nil
	}
	lease, err := s.checkout(ctx, a, credential, metadataIMAP)
	if err != nil {
		return observation{}, nil
	}
	success := false
	defer func() { lease.release(success) }()
	conn := lease.conn
	status, err := inboxStatus(conn)
	if err != nil {
		return observation{}, nil
	}
	var result observation
	cut := a.cutoff(credential.orderScope(a.ID))
	updates := map[string]inboxUpdate{}
	for _, after := range cursors {
		previous := after[a.ID]
		if _, seen := updates[previous]; after != nil && !seen && ctx.Err() == nil {
			updates[previous], _ = arrivals(conn, status, previous, cut)
		}
	}
	result.count = cut.unreadCount(conn, status)
	success = result.count != nil
	if status.UidValidity != 0 && status.UidNext != 0 {
		result.version = fmt.Sprintf("%d.%d.%d.%d", status.UidValidity, status.UidNext, status.Messages, status.Unseen)
		if !cut.before.IsZero() {
			result.version += fmt.Sprintf(".%d", cut.before.UnixMicro())
		}
	}
	return result, updates
}

func (s *service) unread(c *gin.Context) {
	var after map[string]string
	if raw, ok := c.GetQuery("after"); ok {
		if len(raw) > 4096 || json.Unmarshal([]byte(raw), &after) != nil || len(after) > maxAccounts {
			platform.Respond(c, nil, invalid())
			return
		}
	}
	values, _, err := s.unreadSnapshots(c.Request.Context(), platform.User(c).ID, []map[string]string{after})
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	platform.Respond(c, values[0].Data, nil)
}

func (s *service) unreadSnapshots(parent context.Context, owner string, cursors []map[string]string) ([]platform.MailboxUpdate, time.Duration, error) {
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	var accounts []account
	err := s.deps.DB.WithContext(ctx).Where("owner_id = ?", owner).Find(&accounts).Error
	if err != nil {
		return nil, 0, err
	}
	const maxConnections = 4
	results := make([]observation, len(accounts))
	arrivalsByCursor := make([]map[string]inboxUpdate, len(accounts))
	var workers errgroup.Group
	workers.SetLimit(maxConnections)
	for i := range accounts {
		workers.Go(func() error {
			if ctx.Err() == nil {
				results[i], arrivalsByCursor[i] = s.observeCursors(ctx, accounts[i], cursors)
			}
			return nil
		})
	}
	_ = workers.Wait()
	counts := make(map[string]*uint32, len(accounts))
	versions := map[string]string{}
	for i, a := range accounts {
		counts[a.ID] = results[i].count
		versions[a.ID] = results[i].version
	}
	var seconds int
	err = s.deps.DB.WithContext(parent).Raw("SELECT "+refreshSecondsSQL,
		owner, defaultRefreshSeconds).Scan(&seconds).Error
	values := make([]platform.MailboxUpdate, len(cursors))
	for i, after := range cursors {
		data := gin.H{"counts": counts, "versions": versions, "refreshSeconds": seconds}
		values[i].Data = data
		if after == nil {
			continue
		}
		updates := map[string]inboxUpdate{}
		values[i].Cursors = map[string]string{}
		for j, a := range accounts {
			if update := arrivalsByCursor[j][after[a.ID]]; update.Cursor != "" {
				updates[a.ID] = update
				values[i].Cursors[a.ID] = update.Cursor
			}
		}
		data["updates"] = updates
	}
	if len(accounts) == 0 {
		// Account creation and OAuth completion wake the feed on every instance.
		return values, 0, err
	}
	return values, time.Duration(max(minRefreshSeconds, min(maxRefreshSeconds, seconds))) * time.Second, err
}
