package mailbox

import (
	"context"
	"encoding/json"
	"fmt"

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
	credential, err := s.accessCredential(ctx, a)
	if err != nil {
		return observation{}
	}
	lease, err := s.checkout(ctx, a, credential, metadataIMAP)
	if err != nil {
		return observation{}
	}
	success := false
	defer func() { lease.release(success) }()
	conn := lease.conn
	status, err := inboxStatus(conn)
	if err != nil {
		return observation{}
	}
	var result observation
	cut := a.cutoff(credential.orderScope(a.ID))
	if after != nil {
		result.update, _ = arrivals(conn, status, after[a.ID], cut)
	}
	result.count = cut.unreadCount(conn, status)
	success = result.count != nil
	if status.UidValidity != 0 && status.UidNext != 0 {
		result.version = fmt.Sprintf("%d.%d.%d.%d", status.UidValidity, status.UidNext, status.Messages, status.Unseen)
		if !cut.before.IsZero() {
			result.version += fmt.Sprintf(".%d", cut.before.UnixMicro())
		}
	}
	return result
}

func (s *service) unread(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), operationTimeout)
	defer cancel()
	var after map[string]string
	if raw, ok := c.GetQuery("after"); ok {
		if len(raw) > 4096 || json.Unmarshal([]byte(raw), &after) != nil || len(after) > maxAccounts {
			platform.Respond(c, nil, invalid())
			return
		}
	}
	var accounts []account
	err := s.deps.DB.WithContext(ctx).Where("owner_id = ?", platform.User(c).ID).Find(&accounts).Error
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	const maxConnections = 4
	results := make([]observation, len(accounts))
	var workers errgroup.Group
	workers.SetLimit(maxConnections)
	for i := range accounts {
		workers.Go(func() error {
			if ctx.Err() == nil {
				results[i] = s.observe(ctx, accounts[i], after)
			}
			return nil
		})
	}
	_ = workers.Wait()
	counts := make(map[string]*uint32, len(accounts))
	updates := map[string]inboxUpdate{}
	versions := map[string]string{}
	for i, a := range accounts {
		counts[a.ID] = results[i].count
		versions[a.ID] = results[i].version
		if results[i].update.Cursor != "" {
			updates[a.ID] = results[i].update
		}
	}
	var seconds int
	err = s.deps.DB.WithContext(c.Request.Context()).Raw("SELECT "+refreshSecondsSQL,
		platform.User(c).ID, defaultRefreshSeconds).Scan(&seconds).Error
	data := gin.H{"counts": counts, "versions": versions, "refreshSeconds": seconds}
	if after != nil {
		data["updates"] = updates
	}
	platform.Respond(c, data, err)
}
