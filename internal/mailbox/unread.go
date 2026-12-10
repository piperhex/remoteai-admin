package mailbox

import (
	"context"
	"encoding/json"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"golang.org/x/sync/errgroup"
)

func inboxUnread(conn *client.Client) (*uint32, error) {
	status, err := conn.Status("INBOX", []imap.StatusItem{imap.StatusUnseen})
	if err != nil {
		return nil, err
	}
	if _, ok := status.Items[imap.StatusUnseen]; !ok {
		return nil, unavailable()
	}
	return &status.Unseen, nil
}

type observation struct {
	count  *uint32
	update inboxUpdate
}

func (s *service) observe(ctx context.Context, a account, after map[string]string) observation {
	credential, err := s.accessCredential(ctx, a)
	if err != nil {
		return observation{}
	}
	conn, closeConn, err := s.openIMAP(ctx, a, credential)
	if err != nil {
		return observation{}
	}
	defer closeConn()
	if after == nil {
		count, _ := inboxUnread(conn)
		return observation{count: count}
	}
	status, err := conn.Status("INBOX", []imap.StatusItem{imap.StatusUnseen, imap.StatusUidNext, imap.StatusUidValidity})
	if err != nil {
		return observation{}
	}
	update, _ := arrivals(conn, status, after[a.ID])
	var count *uint32
	if _, ok := status.Items[imap.StatusUnseen]; ok {
		count = &status.Unseen
	}
	return observation{count, update}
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
	for i, a := range accounts {
		counts[a.ID] = results[i].count
		if results[i].update.Cursor != "" {
			updates[a.ID] = results[i].update
		}
	}
	data := gin.H{"counts": counts}
	if after != nil {
		data["updates"] = updates
	}
	platform.Respond(c, data, nil)
}
