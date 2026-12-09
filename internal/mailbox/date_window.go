package mailbox

import (
	"slices"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const (
	initialWindowDays   = 2
	windowGrowth        = 4
	dateSearchPadding   = 2 // IMAP SEARCH compares calendar dates without normalizing time zones.
	maxWindowCandidates = 512
	dateFetchBatch      = 256
)

type dateWindow struct {
	key        orderKey
	anchor     datedUID
	seen       map[uint32]bool
	matches    map[uint32]bool
	rows       []datedUID
	end, upper time.Time
	days       int
}

func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func windowAnchor(c *client.Client, uid uint32) (datedUID, error) {
	if uid == 0 {
		return datedUID{}, nil
	}
	set := new(imap.SeqSet)
	set.AddNum(uid)
	rows, err := fetchDateHeaders(c, set)
	if err != nil {
		return datedUID{}, err
	}
	for _, row := range rows {
		if row.uid == uid {
			return row, nil
		}
	}
	return datedUID{}, changed()
}

func newDateWindow(key orderKey, anchor datedUID) *dateWindow {
	w := &dateWindow{key: key, anchor: anchor, seen: make(map[uint32]bool), days: initialWindowDays}
	w.end = utcDay(time.Now()).AddDate(0, 0, 1)
	if anchor.uid != 0 {
		w.upper = utcDay(time.Unix(anchor.seconds, 0)).AddDate(0, 0, 1)
		if w.upper.Before(w.end) {
			w.end = w.upper
		}
	}
	return w
}

func dateRangeIDs(c *client.Client, from, until time.Time) ([]uint32, error) {
	if from.IsZero() && until.IsZero() {
		ids, err := c.UidSearch(imap.NewSearchCriteria())
		if err != nil {
			return nil, unavailable()
		}
		return ids, nil
	}
	if !from.IsZero() {
		from = from.AddDate(0, 0, -dateSearchPadding)
	}
	if !until.IsZero() {
		until = until.AddDate(0, 0, dateSearchPadding)
		if until.Year() > 9999 {
			until = time.Time{}
		}
	}
	// Query each side of the union independently. Some servers propagate a malformed Date error through
	// an OR, dropping a message even when its arrival date matches.
	sent, err := c.UidSearch(&imap.SearchCriteria{SentSince: from, SentBefore: until})
	if err != nil {
		return nil, unavailable()
	}
	arrival, err := c.UidSearch(&imap.SearchCriteria{Since: from, Before: until})
	if err != nil {
		return nil, unavailable()
	}
	ids := append(sent, arrival...)
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func (w *dateWindow) fresh(ids []uint32) []uint32 {
	return slices.DeleteFunc(ids, func(uid uint32) bool {
		return w.seen[uid] || uid == 0 || (w.key.next != 0 && uid >= w.key.next) || (w.matches != nil && !w.matches[uid])
	})
}

func (w *dateWindow) keep(rows []datedUID) {
	for _, row := range rows {
		if w.anchor.uid == 0 || compareDatedUID(row, w.anchor) > 0 {
			w.rows = append(w.rows, row)
		}
	}
}

func (w *dateWindow) collect(c *client.Client, facts *dateFacts, ids []uint32) error {
	known, missing := facts.lookup(w.key, ids)
	w.keep(known)
	for batch := range slices.Chunk(missing, dateFetchBatch) {
		set := new(imap.SeqSet)
		set.AddNum(batch...)
		rows, err := fetchDateHeaders(c, set)
		facts.remember(w.key, rows)
		if err != nil {
			return err
		}
		w.keep(rows)
	}
	for _, uid := range ids {
		w.seen[uid] = true
	}
	return nil
}

func (w *dateWindow) page(c *client.Client, lower time.Time, exhausted bool) (messagePage, bool, error) {
	slices.SortFunc(w.rows, compareDatedUID)
	rows := w.rows
	if !exhausted {
		if len(rows) <= int(pageSize) || rows[pageSize].seconds < lower.Unix() {
			return messagePage{}, false, nil
		}
		// Rows found only by their arrival date can be older than the fully searched interval.
		for len(rows) > 0 && rows[len(rows)-1].seconds < lower.Unix() {
			rows = rows[:len(rows)-1]
		}
	}
	ids := make([]uint32, len(rows))
	for i, row := range rows {
		ids[i] = row.uid
	}
	page, err := fetchOrderedPage(c, w.key.validity, ids)
	return page, exhausted || page.Next != "", err
}

func (w *dateWindow) scan(c *client.Client, facts *dateFacts) (time.Time, error) {
	for {
		lower := w.end.AddDate(0, 0, -w.days)
		if lower.Year() < 2 {
			lower = time.Time{}
		}
		ids, err := dateRangeIDs(c, lower, w.upper)
		if err != nil {
			return lower, err
		}
		ids = w.fresh(ids)
		if len(ids) > maxWindowCandidates && w.days > 1 {
			w.days /= 2
			continue
		}
		return lower, w.collect(c, facts, ids)
	}
}

func (s *service) windowDatePage(c *client.Client, key orderKey, uid uint32) (messagePage, error) {
	anchor, err := windowAnchor(c, uid)
	if err != nil {
		return messagePage{}, err
	}
	w := newDateWindow(key, anchor)
	return s.pageInWindow(c, w, int(key.count))
}

func (s *service) pageInWindow(c *client.Client, w *dateWindow, possible int) (messagePage, error) {
	counted := w.anchor.uid == 0
	for {
		lower, err := w.scan(c, &s.dateFacts)
		if err != nil {
			return messagePage{}, err
		}
		page, done, err := w.page(c, lower, lower.IsZero() || len(w.seen) >= possible)
		if done || err != nil {
			return page, err
		}
		if !counted {
			all, err := dateRangeIDs(c, time.Time{}, w.upper)
			if err != nil {
				return messagePage{}, err
			}
			possible = len(w.seen) + len(w.fresh(all))
			counted = true
			if len(w.seen) >= possible {
				page, _, err := w.page(c, lower, true)
				return page, err
			}
		}
		w.end, w.upper = lower, lower
		w.days *= windowGrowth
	}
}
