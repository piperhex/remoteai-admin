package mailbox

import (
	"fmt"
	"slices"
	"strings"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const arrivalBatch = 8
const previewBytes = 4096

type arrival struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	Subject string `json:"subject"`
	Preview string `json:"preview"`
}
type inboxUpdate struct {
	Cursor   string    `json:"cursor"`
	Messages []arrival `json:"messages,omitempty"`
}

func compact(value string, limit int) string {
	chars := []rune(strings.Join(strings.Fields(value), " "))
	return string(chars[:min(len(chars), limit)])
}

// A cursor contains the first UID not yet examined, including across deletions and reconnects.
func arrivals(c *client.Client, status *imap.MailboxStatus, previous string, cut readCutoff) (inboxUpdate, error) {
	if status.UidValidity == 0 || status.UidNext == 0 {
		return inboxUpdate{}, unavailable()
	}
	result := inboxUpdate{Cursor: fmt.Sprintf("%d.%d", status.UidValidity, status.UidNext)}
	first, err := parseUID(previous, status.UidValidity)
	if floor, e := parseUID(cut.cursor, status.UidValidity); e == nil {
		first = max(first, floor)
	}
	if err != nil || first >= status.UidNext {
		return result, nil
	}
	box, err := c.Select("INBOX", true)
	if err != nil || box.UidValidity != status.UidValidity {
		return inboxUpdate{}, unavailable()
	}
	criteria := imap.NewSearchCriteria()
	criteria.Uid = new(imap.SeqSet)
	criteria.Uid.AddRange(first, status.UidNext-1)
	criteria.WithoutFlags = []string{imap.SeenFlag, imap.DeletedFlag}
	ids, err := c.UidSearch(criteria)
	if err != nil {
		return inboxUpdate{}, err
	}
	slices.Sort(ids)
	if len(ids) > arrivalBatch {
		result.Cursor = fmt.Sprintf("%d.%d", status.UidValidity, ids[arrivalBatch])
		ids = ids[:arrivalBatch]
	}
	for _, uid := range ids {
		if uid < first || uid >= status.UidNext {
			continue
		}
		msg, err := fetchOne(c, uid, imap.FetchUid, imap.FetchEnvelope, imap.FetchBodyStructure, imap.FetchFlags, imap.FetchInternalDate)
		if err != nil {
			return inboxUpdate{}, err
		}
		row := messageSummary(msg, status.UidValidity)
		if !row.Unread || cut.covers(row.ID, msg.InternalDate) {
			continue
		}
		preview, err := mailPreview(c, msg)
		if err != nil {
			return inboxUpdate{}, err
		}
		result.Messages = append(result.Messages, arrival{row.ID, compact(row.From, 80), compact(row.Subject, 120), preview})
	}
	return result, nil
}

func mailPreview(c *client.Client, msg *imap.Message) (string, error) {
	parts := bodyParts(msg.BodyStructure, nil)
	part := parts.plain
	if part.part == nil {
		part = parts.html
	}
	if part.part == nil {
		return "", nil
	}
	section := &imap.BodySectionName{BodyPartName: imap.BodyPartName{Path: part.path}, Peek: true, Partial: []int{0, previewBytes}}
	body, err := fetchOne(c, msg.Uid, imap.FetchUid, section.FetchItem())
	if err != nil {
		return "", err
	}
	literal := body.GetBody(section)
	if literal == nil {
		return "", nil
	}
	value, _, _ := decodePartPrefix(literal, part.part, previewBytes)
	if part.part.MIMESubType == "html" {
		value = htmlText(value)
	}
	return compact(value, 160), nil
}
