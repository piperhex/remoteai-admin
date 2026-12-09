package mailbox

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const maxQueryRunes = 256

type listRequest struct {
	folder, before, query, imapHost string
	byDate                          bool
}

func (s *service) mailPage(c *client.Client, scope string, request listRequest) (messagePage, error) {
	if !validFolder(request.folder) || !validMailQuery(request.query) {
		return messagePage{}, invalid()
	}
	request.query = strings.TrimSpace(request.query)
	if request.query != "" {
		return s.searchMessages(c, scope, request)
	}
	if request.byDate {
		return s.listByDate(c, scope, request.folder, request.before)
	}
	return listMessages(c, request.folder, request.before)
}

func validMailQuery(query string) bool {
	return utf8.ValidString(query) && utf8.RuneCountInString(query) <= maxQueryRunes &&
		strings.IndexFunc(query, unicode.IsControl) < 0
}

func (s *service) searchMessages(c *client.Client, scope string, request listRequest) (messagePage, error) {
	box, err := c.Select(request.folder, true)
	if err != nil {
		return messagePage{}, notFound()
	}
	key := orderKey{scope, request.folder, box.UidValidity, box.UidNext, box.Messages}
	var anchor uint32
	if request.before != "" {
		if anchor, err = parseUID(request.before, key.validity); err != nil {
			return messagePage{}, err
		}
	}
	ids, sorted, err := searchIDs(c, request)
	if err != nil {
		return messagePage{}, err
	}
	if sorted {
		return matchedPage(c, key.validity, anchor, ids)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if request.byDate {
		return s.matchedByDate(c, key, anchor, ids)
	}
	slices.Reverse(ids)
	return matchedPage(c, key.validity, anchor, ids)
}

func searchIDs(c *client.Client, request listRequest) ([]uint32, bool, error) {
	if request.imapHost == providers["qq"].imapHost {
		ids, err := qqSearch(c, request.query)
		return ids, false, err
	}
	criteria := &imap.SearchCriteria{Text: []string{request.query}}
	if request.byDate {
		ids, sorted, err := serverDateOrder(c, criteria)
		if sorted || err != nil {
			return ids, sorted, err
		}
	}
	ids, err := c.UidSearch(criteria)
	if err != nil {
		return nil, false, unavailable()
	}
	return ids, false, nil
}

func matchedPage(c *client.Client, validity, anchor uint32, ids []uint32) (messagePage, error) {
	page, err := anchoredPage(c, validity, anchor, ids)
	page.Total = uint32(len(ids))
	return page, err
}

func (s *service) matchedByDate(c *client.Client, key orderKey, anchor uint32, ids []uint32) (messagePage, error) {
	if anchor != 0 && !slices.Contains(ids, anchor) {
		return messagePage{}, changed()
	}
	if len(ids) <= smallDateIndex {
		w := newDateWindow(key, datedUID{})
		if err := w.collect(c, &s.dateFacts, ids); err != nil {
			return messagePage{}, err
		}
		page, err := anchoredPage(c, key.validity, anchor, orderedDates(w.rows))
		page.Total = uint32(len(ids))
		return page, err
	}
	pivot, err := windowAnchor(c, anchor)
	if err != nil {
		return messagePage{}, err
	}
	w := newDateWindow(key, pivot)
	w.matches = make(map[uint32]bool, len(ids))
	for _, uid := range ids {
		w.matches[uid] = true
	}
	page, err := s.pageInWindow(c, w, len(ids))
	page.Total = uint32(len(ids))
	return page, err
}
