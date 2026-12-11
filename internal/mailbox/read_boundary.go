package mailbox

import (
	"slices"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// The IMAP login can finish after the click. UIDs observed by the last poll already existed,
// while INTERNALDATE distinguishes arrivals during the connection from older, unobserved mail.
func firstAfterClick(c *client.Client, status *imap.MailboxStatus, clicked time.Time, observed string) (uint32, error) {
	next := status.UidNext
	first, err := parseUID(observed, status.UidValidity)
	if next == 1 || err == nil && first == next {
		return next, nil
	}
	box, err := c.Select("INBOX", true)
	if err != nil || box.UidValidity != status.UidValidity {
		return 0, changed()
	}
	criteria := &imap.SearchCriteria{Since: utcDay(clicked).AddDate(0, 0, -1)}
	if first == 0 || first >= next {
		first = 1
	}
	criteria.Uid = new(imap.SeqSet)
	criteria.Uid.AddRange(first, next-1)
	ids, err := c.UidSearch(criteria)
	if err != nil {
		return 0, unavailable()
	}
	after, err := arrivalsAfterDate(c, ids, clicked)
	if err != nil {
		return 0, err
	}
	for _, uid := range after {
		if uid >= first {
			next = min(next, uid)
		}
	}
	return next, nil
}

func arrivalsAfterDate(c *client.Client, ids []uint32, before time.Time) ([]uint32, error) {
	var after []uint32
	for batch := range slices.Chunk(ids, dateFetchBatch) {
		set := new(imap.SeqSet)
		set.AddNum(batch...)
		ch, done := make(chan *imap.Message), make(chan error, 1)
		go func() { done <- c.UidFetch(set, []imap.FetchItem{imap.FetchUid, imap.FetchInternalDate}, ch) }()
		dates := make(map[uint32]time.Time, len(batch))
		for m := range ch {
			if m.Uid != 0 && !m.InternalDate.IsZero() {
				dates[m.Uid] = m.InternalDate
			}
		}
		if err := <-done; err != nil {
			return nil, unavailable()
		}
		for _, uid := range batch {
			date, ok := dates[uid]
			if !ok {
				return nil, changed()
			}
			if date.After(before) {
				after = append(after, uid)
			}
		}
	}
	return after, nil
}
