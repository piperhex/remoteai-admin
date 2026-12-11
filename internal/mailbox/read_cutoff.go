package mailbox

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type readCutoff struct {
	before time.Time
	cursor string
}

func (a account) cutoff(scope string) readCutoff {
	if a.ReadSource == "" || a.ReadSource != sourceTag(scope) {
		return readCutoff{}
	}
	return readCutoff{a.ReadBefore, a.ReadCursor}
}

func (cut readCutoff) covers(id string, received time.Time) bool {
	if cut.before.IsZero() {
		return false
	}
	gen, _, _ := strings.Cut(id, ".")
	validity, err := strconv.ParseUint(gen, 10, 32)
	if err == nil {
		first, cursorErr := parseUID(cut.cursor, uint32(validity))
		uid, idErr := parseUID(id, uint32(validity))
		if cursorErr == nil && idErr == nil {
			return uid < first
		}
	}
	// Providers may renumber an existing inbox. Use arrival time, never the sender's Date header.
	return !received.IsZero() && !received.After(cut.before)
}

func (s *service) markInboxRead(c *gin.Context) {
	received := time.Now().UTC()
	var input struct {
		ClickedAt time.Time `json:"clickedAt"`
		Observed  string    `json:"observed"`
	}
	if decodeSized(c, &input, 256) != nil {
		platform.Respond(c, nil, invalid())
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), operationTimeout)
	defer cancel()
	a, credential, err := s.accountAccess(ctx, c)
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	conn, closeConn, err := s.openIMAP(ctx, a, credential)
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	defer closeConn()
	before := input.ClickedAt
	if before.IsZero() || before.After(received) || received.Sub(before) > operationTimeout {
		before = received
	}
	status, err := inboxStatus(conn)
	if err != nil {
		platform.Respond(c, nil, unavailable())
		return
	}
	if status.UidValidity == 0 || status.UidNext == 0 {
		platform.Respond(c, nil, unavailable())
		return
	}
	first, err := firstAfterClick(conn, status, before, input.Observed)
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	status.UidNext = first
	cut := readCutoff{before, fmt.Sprintf("%d.%d", status.UidValidity, first)}
	scope := sourceTag(credential.orderScope(a.ID))
	err = s.deps.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.saveReadCutoff(tx, a, scope, cut); err != nil {
			return err
		}
		return markThroughSnapshot(conn, status)
	})
	platform.Respond(c, gin.H{"source": scope, "cursor": cut.cursor}, err)
}

func markThroughSnapshot(conn *client.Client, status *imap.MailboxStatus) error {
	if status.UidNext == 1 {
		return nil
	}
	box, err := conn.Select("INBOX", false)
	if err != nil || box.ReadOnly {
		return unavailable()
	}
	if box.UidValidity != status.UidValidity {
		return changed()
	}
	set := new(imap.SeqSet)
	// A finite UID range excludes mail delivered while the bulk STORE is running.
	set.AddRange(1, status.UidNext-1)
	if err := conn.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.SeenFlag}, nil); err != nil {
		return unavailable()
	}
	return nil
}

func (s *service) saveReadCutoff(tx *gorm.DB, a account, source string, cut readCutoff) error {
	var current account
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND owner_id=?", a.ID, a.OwnerID).Take(&current).Error
	if err != nil {
		return err
	}
	if current.EncryptedSecret != a.EncryptedSecret {
		credential, err := s.openCredential(current)
		if err != nil || sourceTag(credential.orderScope(current.ID)) != source {
			return changed()
		}
	}
	// A later click can finish first. Never move the badge boundary backwards.
	if current.ReadSource == source && (current.ReadBefore.After(cut.before) ||
		(readCutoff{current.ReadBefore, current.ReadCursor}).covers(cut.cursor, time.Time{})) {
		return nil
	}
	return tx.Exec(`UPDATE mailbox_accounts SET read_before=?,read_cursor=?,read_source=? WHERE id=? AND owner_id=?`,
		cut.before, cut.cursor, source, a.ID, a.OwnerID).Error
}

func (cut readCutoff) unreadCount(c *client.Client, status *imap.MailboxStatus) *uint32 {
	if _, ok := status.Items[imap.StatusUnseen]; !ok {
		return nil
	}
	if cut.before.IsZero() || status.Unseen == 0 {
		return &status.Unseen
	}
	first, cursorErr := parseUID(cut.cursor, status.UidValidity)
	var count uint32
	if cursorErr == nil && first >= status.UidNext {
		return &count
	}
	box, err := c.Select("INBOX", true)
	if err != nil || box.UidValidity != status.UidValidity {
		return nil
	}
	criteria := &imap.SearchCriteria{WithoutFlags: []string{imap.SeenFlag}}
	if cursorErr == nil {
		criteria.Uid = new(imap.SeqSet)
		criteria.Uid.AddRange(first, status.UidNext-1)
	} else {
		criteria.Since = utcDay(cut.before).AddDate(0, 0, -1)
	}
	ids, err := c.UidSearch(criteria)
	if err != nil {
		return nil
	}
	if cursorErr == nil {
		count = uint32(len(ids))
		return &count
	}
	after, err := arrivalsAfterDate(c, ids, cut.before)
	if err != nil {
		return nil
	}
	count = uint32(len(after))
	return &count
}
