package mailbox

import (
	"context"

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

func (s *service) accountUnread(ctx context.Context, a account) *uint32 {
	credential, err := s.accessCredential(ctx, a)
	if err != nil {
		return nil
	}
	conn, closeConn, err := s.openIMAP(ctx, a, credential)
	if err != nil {
		return nil
	}
	defer closeConn()
	count, _ := inboxUnread(conn)
	return count
}

func (s *service) unread(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), operationTimeout)
	defer cancel()
	var accounts []account
	err := s.deps.DB.WithContext(ctx).Where("owner_id = ?", platform.User(c).ID).Find(&accounts).Error
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	const maxConnections = 4
	results := make([]*uint32, len(accounts))
	var workers errgroup.Group
	workers.SetLimit(maxConnections)
	for i := range accounts {
		workers.Go(func() error {
			if ctx.Err() == nil {
				results[i] = s.accountUnread(ctx, accounts[i])
			}
			return nil
		})
	}
	_ = workers.Wait()
	counts := make(map[string]*uint32, len(accounts))
	for i, a := range accounts {
		counts[a.ID] = results[i]
	}
	platform.Respond(c, gin.H{"counts": counts}, nil)
}
