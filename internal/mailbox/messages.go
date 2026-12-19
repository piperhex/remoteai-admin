package mailbox

import (
	"maps"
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
	ID      string      `json:"id"`
	Subject string      `json:"subject"`
	From    string      `json:"from"`
	To      []recipient `json:"to"`
	Cc      []recipient `json:"cc,omitempty"`
	Date    string      `json:"date"`
	Unread  bool        `json:"unread"`
}
type messagePage struct {
	Source   string    `json:"source,omitempty"`
	Messages []summary `json:"messages"`
	Next     string    `json:"next"`
	Total    uint32    `json:"total"`
}
type detail struct {
	summary
	Attachments       []mailAttachment `json:"attachments"`
	ReplyTo           string           `json:"replyTo"`
	InternetMessageID string           `json:"internetMessageId,omitempty"`
	Body              string           `json:"body"`
	HTML              string           `json:"html,omitempty"`
	TemplateLayout    bool             `json:"templateLayout,omitempty"`
	TemplateVersion   int              `json:"templateVersion,omitempty"`
	Truncated         bool             `json:"truncated"`
}

func validFolder(value string) bool {
	return len(value) > 0 && len(value) <= 2048 && strings.IndexFunc(value, unicode.IsControl) < 0
}
func envelopeAddresses(values []*imap.Address) []recipient {
	addresses := make([]recipient, 0, len(values))
	for _, v := range values {
		// IMAP uses address records without a host as group delimiters.
		if v == nil || v.HostName == "" || v.MailboxName == "" {
			continue
		}
		addresses = append(addresses, recipient{Email: v.Address(), Name: v.PersonalName})
	}
	return addresses
}

func addressList(values []*imap.Address, showName bool) string {
	names := make([]string, 0, len(values))
	for _, v := range envelopeAddresses(values) {
		address := v.Email
		if showName && v.Name != "" {
			address = v.Name + " <" + address + ">"
		}
		names = append(names, address)
	}
	return strings.Join(names, ", ")
}

func messageSummary(m *imap.Message, validity uint32) summary {
	id := strconv.FormatUint(uint64(validity), 10) + "." + strconv.FormatUint(uint64(m.Uid), 10)
	seen := slices.ContainsFunc(m.Flags, func(flag string) bool { return strings.EqualFold(flag, imap.SeenFlag) })
	s := summary{ID: id, Unread: !seen, To: []recipient{}}
	date := m.InternalDate
	if m.Envelope != nil {
		s.Subject = m.Envelope.Subject
		s.From = addressList(m.Envelope.From, true)
		s.To = envelopeAddresses(m.Envelope.To)
		s.Cc = envelopeAddresses(m.Envelope.Cc)
		if !m.Envelope.Date.IsZero() {
			date = m.Envelope.Date
		}
	}
	if header := m.GetBody(dateHeaderSection()); header != nil {
		date = headerDate(header, m.InternalDate)
	}
	if !date.IsZero() {
		s.Date = date.Format(time.RFC3339)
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
		if candidate.Uid == uid {
			m = mergeFetchedMessage(m, candidate)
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

// An IMAP server can split one requested record into multiple FETCH responses.
func mergeFetchedMessage(current, part *imap.Message) *imap.Message {
	if current == nil {
		return part
	}
	if part.Uid != 0 {
		current.Uid = part.Uid
	}
	if part.Envelope != nil {
		current.Envelope = part.Envelope
	}
	if part.BodyStructure != nil {
		current.BodyStructure = part.BodyStructure
	}
	if part.Flags != nil {
		current.Flags = part.Flags
	}
	if !part.InternalDate.IsZero() {
		current.InternalDate = part.InternalDate
	}
	if len(part.Body) > 0 {
		if current.Body == nil {
			current.Body = make(map[*imap.BodySectionName]imap.Literal)
		}
		maps.Copy(current.Body, part.Body)
	}
	return current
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
	page.Total = box.Messages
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
	messages, err := fetchSummaries(c.Fetch, set, validity, false)
	if err != nil {
		return nil, err
	}
	ids := make([]uint32, 0, len(messages))
	for uid := range messages {
		ids = append(ids, uid)
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	return orderedSummaries(messages, ids), nil
}

type fetchFunc func(*imap.SeqSet, []imap.FetchItem, chan *imap.Message) error

func fetchSummaries(fetch fetchFunc, set *imap.SeqSet, validity uint32, byUID bool) (map[uint32]summary, error) {
	ch := make(chan *imap.Message)
	done := make(chan error, 1)
	items := []imap.FetchItem{imap.FetchEnvelope, imap.FetchInternalDate, imap.FetchFlags, imap.FetchUid,
		dateHeaderSection().FetchItem()}
	go func() { done <- fetch(set, items, ch) }()
	fragments := make(map[uint32]*imap.Message)
	for m := range ch {
		key := m.SeqNum
		if byUID {
			key = m.Uid
		}
		fragments[key] = mergeFetchedMessage(fragments[key], m)
	}
	if err := <-done; err != nil {
		return nil, unavailable()
	}
	messages := make(map[uint32]summary, len(fragments))
	for _, m := range fragments {
		if m.Envelope != nil && m.Uid != 0 {
			messages[m.Uid] = messageSummary(m, validity)
		}
	}
	return messages, nil
}

func orderedSummaries(messages map[uint32]summary, ids []uint32) []summary {
	result := make([]summary, 0, len(ids))
	for _, id := range ids {
		if row, ok := messages[id]; ok {
			result = append(result, row)
		}
	}
	return result
}

func readMessage(c *client.Client, folder, id string) (detail, error) {
	return loadMessage(c, folder, id, false)
}

func selectMessage(c *client.Client, folder, id string, readOnly bool) (*imap.MailboxStatus, uint32, error) {
	if !validFolder(folder) {
		return nil, 0, invalid()
	}
	box, err := c.Select(folder, readOnly)
	if err != nil {
		return nil, 0, notFound()
	}
	uid, err := parseUID(id, box.UidValidity)
	return box, uid, err
}

func loadMessage(c *client.Client, folder, id string, preview bool) (detail, error) {
	var d detail
	box, uid, err := selectMessage(c, folder, id, preview)
	if err != nil {
		return d, err
	}
	m, err := fetchOne(c, uid, imap.FetchEnvelope, imap.FetchInternalDate,
		imap.FetchFlags, imap.FetchUid, imap.FetchBodyStructure, dateHeaderSection().FetchItem())
	if err != nil {
		return d, err
	}
	d.summary = messageSummary(m, box.UidValidity)
	d.Attachments = attachmentList(m.BodyStructure)
	if m.Envelope != nil {
		d.ReplyTo = addressList(m.Envelope.ReplyTo, false)
		if validMessageID(m.Envelope.MessageId) {
			d.InternetMessageID = m.Envelope.MessageId
		}
		if d.ReplyTo == "" {
			d.ReplyTo = addressList(m.Envelope.From, false)
		}
	}
	body, err := readBody(c, m)
	if err != nil {
		return d, err
	}
	d.Body, d.HTML, d.Truncated = body.plain, body.html, body.truncated
	d.TemplateLayout = d.HTML != ""
	d.TemplateVersion = templateVersion
	if d.Unread && !preview && !box.ReadOnly {
		d.Unread = storeSeen(c, uid) != nil
	}
	return d, nil
}

func storeSeen(c *client.Client, uid uint32) error {
	set := new(imap.SeqSet)
	set.AddNum(uid)
	return c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.SeenFlag}, nil)
}

func markMessageRead(c *client.Client, folder, id string) (bool, error) {
	box, uid, err := selectMessage(c, folder, id, false)
	if err != nil {
		return false, err
	}
	m, err := fetchOne(c, uid, imap.FetchUid, imap.FetchFlags)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(m.Flags, func(flag string) bool { return strings.EqualFold(flag, imap.SeenFlag) }) {
		return true, nil
	}
	if box.ReadOnly {
		return false, nil
	}
	if err := storeSeen(c, uid); err != nil {
		return false, unavailable()
	}
	return true, nil
}
