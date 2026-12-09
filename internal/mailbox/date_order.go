package mailbox

import (
	"cmp"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	sortthread "github.com/emersion/go-imap-sortthread"
	"github.com/emersion/go-imap/client"
)

const smallDateIndex = 256

// Each account exposes the same date order before the clients merge their page heads.
func (s *service) listByDate(c *client.Client, accountID, folder, before string) (messagePage, error) {
	page := messagePage{Messages: []summary{}}
	if !validFolder(folder) {
		return page, invalid()
	}
	box, err := c.Select(folder, true)
	if err != nil {
		return page, notFound()
	}
	var anchor uint32
	if before != "" {
		if anchor, err = parseUID(before, box.UidValidity); err != nil {
			return page, err
		}
	}
	key := orderKey{accountID, folder, box.UidValidity, box.UidNext, box.Messages}
	ids, indexed, err := s.dateIndex(c, key)
	if err != nil {
		return page, err
	}
	if !indexed {
		page, err = s.windowDatePage(c, key, anchor)
	} else {
		page, err = anchoredPage(c, key.validity, anchor, ids)
	}
	page.Total = box.Messages
	return page, err
}

func anchoredPage(c *client.Client, validity, anchor uint32, ids []uint32) (messagePage, error) {
	if anchor != 0 {
		index := slices.Index(ids, anchor)
		if index < 0 {
			return messagePage{}, changed()
		}
		ids = ids[index+1:]
	}
	return fetchOrderedPage(c, validity, ids)
}

func (s *service) dateIndex(c *client.Client, key orderKey) ([]uint32, bool, error) {
	if ids, ok := s.dateOrders.lookup(key); ok || key.count == 0 {
		return ids, true, nil
	}
	ids, supported, err := serverDateOrder(c, imap.NewSearchCriteria())
	if err != nil {
		return nil, false, err
	}
	if !supported || len(ids) != int(key.count) {
		if key.count > smallDateIndex {
			return nil, false, nil
		}
		all := new(imap.SeqSet)
		all.AddRange(1, 0)
		dates, err := fetchDateHeaders(c, all)
		if err != nil {
			return nil, false, err
		}
		ids = orderedDates(dates)
	}
	s.dateOrders.remember(key, ids)
	return ids, true, nil
}

func fetchOrderedPage(c *client.Client, validity uint32, ids []uint32) (messagePage, error) {
	page := messagePage{Messages: []summary{}}
	for len(ids) > 0 && len(page.Messages) < int(pageSize) {
		size := min(len(ids), int(pageSize)-len(page.Messages))
		set := new(imap.SeqSet)
		set.AddNum(ids[:size]...)
		rows, err := fetchSummaries(c.UidFetch, set, validity, true)
		if err != nil {
			return page, err
		}
		page.Messages = append(page.Messages, orderedSummaries(rows, ids[:size])...)
		ids = ids[size:]
	}
	if len(ids) > 0 {
		page.Next = page.Messages[len(page.Messages)-1].ID
	}
	return page, nil
}

func serverDateOrder(c *client.Client, criteria *imap.SearchCriteria) ([]uint32, bool, error) {
	sorter := sortthread.NewSortClient(c)
	supported, err := sorter.SupportSort()
	if err != nil {
		return nil, false, unavailable()
	}
	if !supported {
		return nil, false, nil
	}
	ids, err := sorter.UidSort([]sortthread.SortCriterion{{Field: sortthread.SortDate}}, criteria)
	if err != nil {
		// A server may advertise SORT yet reject this command. SEARCH and FETCH still work on a selected mailbox.
		if c.State() == imap.SelectedState {
			return nil, false, nil
		}
		return nil, false, unavailable()
	}
	// RFC 5256 breaks ties by ascending sequence number; reverse the complete result to reverse ties too.
	slices.Reverse(ids)
	return ids, true, nil
}

type datedUID struct {
	uid     uint32
	seconds int64
}

func dateHeaderSection() *imap.BodySectionName {
	return &imap.BodySectionName{
		BodyPartName: imap.BodyPartName{Specifier: imap.HeaderSpecifier, Fields: []string{"Date"}},
		Peek:         true,
	}
}

func fetchDateHeaders(c *client.Client, set *imap.SeqSet) ([]datedUID, error) {
	dateHeader := dateHeaderSection()
	items := []imap.FetchItem{imap.FetchUid, imap.FetchInternalDate, dateHeader.FetchItem()}
	ch := make(chan *imap.Message)
	done := make(chan error, 1)
	go func() { done <- c.UidFetch(set, items, ch) }()
	type parts struct {
		sent, arrival time.Time
		gotHeader     bool
	}
	byUID := make(map[uint32]parts)
	for m := range ch {
		header := m.GetBody(dateHeader)
		if m.Uid == 0 || (header == nil && m.InternalDate.IsZero()) {
			continue
		}
		part := byUID[m.Uid]
		if header != nil {
			part.gotHeader = true
			part.sent = headerDate(header, time.Time{})
		}
		if !m.InternalDate.IsZero() {
			part.arrival = m.InternalDate
		}
		byUID[m.Uid] = part
	}
	err := <-done
	dates := make([]datedUID, 0, len(byUID))
	for uid, part := range byUID {
		date := part.sent
		if date.IsZero() {
			// With an interrupted split FETCH, arrival alone cannot establish that Date was actually absent.
			if err != nil && (!part.gotHeader || part.arrival.IsZero()) {
				continue
			}
			date = part.arrival
		}
		dates = append(dates, datedUID{uid, date.Unix()})
	}
	if err != nil {
		return dates, unavailable()
	}
	return dates, nil
}

func compareDatedUID(a, b datedUID) int {
	if d := cmp.Compare(b.seconds, a.seconds); d != 0 {
		return d
	}
	return cmp.Compare(b.uid, a.uid)
}

func orderedDates(dates []datedUID) []uint32 {
	slices.SortFunc(dates, compareDatedUID)
	ids := make([]uint32, len(dates))
	for i, row := range dates {
		ids[i] = row.uid
	}
	return ids
}

func headerDate(header imap.Literal, fallback time.Time) time.Time {
	if header == nil {
		return fallback
	}
	if message, err := mail.ReadMessage(header); err == nil {
		if date, err := message.Header.Date(); err == nil {
			return normalizeMailZone(date, message.Header.Get("Date"))
		}
	}
	return fallback
}

// net/mail leaves named zones unknown to time.Local at offset zero. RFC 5322 defines these legacy US offsets.
var legacyZoneHours = map[string]int{"EST": -5, "EDT": -4, "CST": -6, "CDT": -5,
	"MST": -7, "MDT": -6, "PST": -8, "PDT": -7}

func normalizeMailZone(date time.Time, raw string) time.Time {
	zone, offset := date.Zone()
	hours, known := legacyZoneHours[zone]
	if !known || offset == hours*60*60 {
		return date
	}
	// A numeric zone can also inherit a name from time.Local (e.g. +0800 called CST on a Chinese host).
	beforeComment, _, _ := strings.Cut(raw, "(")
	fields := strings.Fields(beforeComment)
	if len(fields) == 0 || !strings.EqualFold(fields[len(fields)-1], zone) {
		return date
	}
	return time.Date(date.Year(), date.Month(), date.Day(), date.Hour(), date.Minute(), date.Second(), date.Nanosecond(),
		time.FixedZone(zone, hours*60*60))
}
