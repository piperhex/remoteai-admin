package mailbox

import (
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const pageSize uint32 = 30

type summary struct {
	ID      string `json:"id"`
	Subject string `json:"subject"`
	From    string `json:"from"`
	Date    string `json:"date"`
	Unread  bool   `json:"unread"`
}
type messagePage struct {
	Messages []summary `json:"messages"`
	Next     string    `json:"next"`
}
type detail struct {
	summary
	ReplyTo           string `json:"replyTo"`
	InternetMessageID string `json:"internetMessageId,omitempty"`
	Body              string `json:"body"`
	Truncated         bool   `json:"truncated"`
}

func validFolder(value string) bool {
	return len(value) > 0 && len(value) <= 2048 && strings.IndexFunc(value, unicode.IsControl) < 0
}
func addressList(values []*imap.Address, showName bool) string {
	names := []string{}
	for _, v := range values {
		if v == nil || v.HostName == "" || v.MailboxName == "" {
			continue
		}
		address := v.Address()
		if showName && v.PersonalName != "" {
			address = v.PersonalName + " <" + address + ">"
		}
		names = append(names, address)
	}
	return strings.Join(names, ", ")
}

func messageSummary(m *imap.Message, validity uint32) summary {
	id := strconv.FormatUint(uint64(validity), 10) + "." + strconv.FormatUint(uint64(m.Uid), 10)
	seen := slices.ContainsFunc(m.Flags, func(flag string) bool { return strings.EqualFold(flag, imap.SeenFlag) })
	s := summary{ID: id, Unread: !seen}
	if m.Envelope != nil {
		s.Subject = m.Envelope.Subject
		s.From = addressList(m.Envelope.From, true)
		if !m.Envelope.Date.IsZero() {
			s.Date = m.Envelope.Date.Format(time.RFC3339)
		}
	}
	return s
}

// UIDVALIDITY distinguishes a mailbox that has been recreated since a client loaded its list.
func parseUID(token string, validity uint32) (uint32, error) {
	before, after, ok := strings.Cut(token, ".")
	v, err := strconv.ParseUint(before, 10, 32)
	if !ok || err != nil {
		return 0, invalid()
	}
	id, err := strconv.ParseUint(after, 10, 32)
	if err != nil || id == 0 {
		return 0, invalid()
	}
	if uint32(v) != validity {
		return 0, changed()
	}
	return uint32(id), nil
}

func fetchOne(c *client.Client, uid uint32, items ...imap.FetchItem) (*imap.Message, error) {
	set := new(imap.SeqSet)
	set.AddNum(uid)
	ch := make(chan *imap.Message)
	done := make(chan error, 1)
	go func() { done <- c.UidFetch(set, items, ch) }()
	var m *imap.Message
	for candidate := range ch {
		if candidate.Uid == uid && (m == nil || len(candidate.Items) > len(m.Items)) {
			m = candidate
		}
	}
	if err := <-done; err != nil {
		return nil, unavailable()
	}
	if m == nil || m.Uid != uid {
		return nil, notFound()
	}
	return m, nil
}

func listMessages(c *client.Client, folder, before string) (messagePage, error) {
	page := messagePage{Messages: []summary{}}
	if !validFolder(folder) {
		return page, invalid()
	}
	box, err := c.Select(folder, true)
	if err != nil {
		return page, notFound()
	}
	end := box.Messages
	if before != "" {
		uid, err := parseUID(before, box.UidValidity)
		if err != nil {
			return page, err
		}
		last, err := fetchOne(c, uid, imap.FetchUid)
		if err != nil {
			return page, changed()
		}
		end = last.SeqNum - 1
	}
	if end == 0 {
		return page, nil
	}
	start := uint32(1)
	if end > pageSize {
		start = end - pageSize + 1
	}
	page.Messages, err = fetchPage(c, box.UidValidity, start, end)
	if err == nil && start > 1 && len(page.Messages) > 0 {
		page.Next = page.Messages[len(page.Messages)-1].ID
	}
	return page, err
}

func fetchPage(c *client.Client, validity, start, end uint32) ([]summary, error) {
	set := new(imap.SeqSet)
	set.AddRange(start, end)
	ch := make(chan *imap.Message)
	done := make(chan error, 1)
	go func() { done <- c.Fetch(set, []imap.FetchItem{imap.FetchEnvelope, imap.FetchFlags, imap.FetchUid}, ch) }()
	messages := make(map[uint32]*imap.Message)
	for m := range ch {
		if m.Envelope != nil && m.Uid != 0 {
			messages[m.Uid] = m
		}
	}
	if err := <-done; err != nil {
		return nil, unavailable()
	}
	ids := make([]uint32, 0, len(messages))
	for uid := range messages {
		ids = append(ids, uid)
	}
	slices.Sort(ids)
	result := make([]summary, 0, len(ids))
	for i := len(ids) - 1; i >= 0; i-- {
		result = append(result, messageSummary(messages[ids[i]], validity))
	}
	return result, nil
}

func readMessage(c *client.Client, folder, id string) (detail, error) {
	var d detail
	if !validFolder(folder) {
		return d, invalid()
	}
	box, err := c.Select(folder, false)
	if err != nil {
		return d, notFound()
	}
	uid, err := parseUID(id, box.UidValidity)
	if err != nil {
		return d, err
	}
	m, err := fetchOne(c, uid, imap.FetchEnvelope, imap.FetchFlags, imap.FetchUid, imap.FetchBodyStructure)
	if err != nil {
		return d, err
	}
	d.summary = messageSummary(m, box.UidValidity)
	if m.Envelope != nil {
		d.ReplyTo = addressList(m.Envelope.ReplyTo, false)
		if validMessageID(m.Envelope.MessageId) {
			d.InternetMessageID = m.Envelope.MessageId
		}
		if d.ReplyTo == "" {
			d.ReplyTo = addressList(m.Envelope.From, false)
		}
	}
	d.Body, d.Truncated, err = readBody(c, m)
	if err != nil {
		return d, err
	}
	if d.Unread && !box.ReadOnly {
		set := new(imap.SeqSet)
		set.AddNum(m.Uid)
		err = c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.SeenFlag}, nil)
		if err == nil {
			d.Unread = false
		}
	}
	return d, nil
}
