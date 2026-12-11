package mailbox

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const maxKnownRows = 120

type knownRows struct {
	validity uint32
	ids      map[uint32]bool
	oldest   uint32
}

func parseKnown(value string) knownRows {
	prefix, values, ok := strings.Cut(value, ".")
	validity, err := strconv.ParseUint(prefix, 10, 32)
	if !ok || err != nil || validity == 0 || len(values) > maxKnownRows*11 {
		return knownRows{}
	}
	result := knownRows{validity: uint32(validity), ids: make(map[uint32]bool)}
	for _, raw := range strings.Split(values, ",") {
		n, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || n == 0 || len(result.ids) >= maxKnownRows {
			return knownRows{}
		}
		id := uint32(n)
		result.ids[id] = true
		if result.oldest == 0 || id < result.oldest {
			result.oldest = id
		}
	}
	return result
}

type reference struct {
	ID     string `json:"id"`
	Unread bool   `json:"unread"`
}
type deltaPage struct {
	Source   string        `json:"source,omitempty"`
	Messages []interface{} `json:"messages"`
	Next     string        `json:"next"`
	Total    uint32        `json:"total"`
}

// A custom account can point to a different IMAP server after a rebind, even
// when both servers assign the same UIDVALIDITY and UIDs to the folder.
func sourceTag(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:16])
}

func taggedPage(result interface{}, tag string) interface{} {
	switch page := result.(type) {
	case messagePage:
		page.Source = tag
		return page
	case deltaPage:
		page.Source = tag
		return page
	default:
		return result
	}
}

func compactPage(page messagePage, known knownRows) deltaPage {
	result := deltaPage{Messages: make([]interface{}, 0, len(page.Messages)), Next: page.Next, Total: page.Total}
	for _, row := range page.Messages {
		id, err := parseUID(row.ID, known.validity)
		if err == nil && known.ids[id] {
			result.Messages = append(result.Messages, reference{row.ID, row.Unread})
		} else {
			result.Messages = append(result.Messages, row)
		}
	}
	return result
}

func incrementalFolder(c *client.Client, request listRequest, known knownRows) (interface{}, error) {
	if !validFolder(request.folder) {
		return nil, invalid()
	}
	box, err := c.Select(request.folder, true)
	if err != nil {
		return nil, notFound()
	}
	if box.UidValidity != known.validity {
		return listMessages(c, request.folder, request.before)
	}
	end := box.Messages
	if request.before != "" {
		id, err := parseUID(request.before, box.UidValidity)
		if err != nil {
			return nil, err
		}
		anchor, err := fetchOne(c, id, imap.FetchUid)
		if err != nil || anchor.SeqNum == 0 {
			return nil, changed()
		}
		end = anchor.SeqNum - 1
	}
	page := messagePage{Total: box.Messages}
	if end == 0 {
		return compactPage(page, known), nil
	}
	// Leave room for new arrivals ahead of the retained window. Each response fetches
	// at most one page of new envelopes, even when most of the cached rows disappeared.
	size := min(end, uint32(len(known.ids))+pageSize)
	rows, err := fetchWindowFlags(c, end-size+1, end)
	if err != nil {
		return nil, err
	}
	return deltaForWindow(c, rows, known, page.Total)
}

type mailFlag struct {
	uid, seq uint32
	unread   bool
}

func fetchWindowFlags(c *client.Client, start, end uint32) ([]mailFlag, error) {
	set := new(imap.SeqSet)
	set.AddRange(start, end)
	ch, done := make(chan *imap.Message), make(chan error, 1)
	go func() { done <- c.Fetch(set, []imap.FetchItem{imap.FetchUid, imap.FetchFlags}, ch) }()
	parts := make(map[uint32]*imap.Message)
	for m := range ch {
		if m.SeqNum >= start && m.SeqNum <= end {
			parts[m.SeqNum] = mergeFetchedMessage(parts[m.SeqNum], m)
		}
	}
	if err := <-done; err != nil {
		return nil, unavailable()
	}
	rows := make([]mailFlag, 0, len(parts))
	for seq := end; seq >= start; seq-- {
		m := parts[seq]
		if m == nil || m.Uid == 0 || m.Flags == nil {
			return nil, changed()
		}
		seen := slices.ContainsFunc(m.Flags, func(flag string) bool { return strings.EqualFold(flag, imap.SeenFlag) })
		rows = append(rows, mailFlag{m.Uid, seq, !seen})
	}
	return rows, nil
}

func deltaForWindow(c *client.Client, rows []mailFlag, known knownRows, total uint32) (deltaPage, error) {
	missing := new(imap.SeqSet)
	newCount := uint32(0)
	for i, row := range rows {
		if !known.ids[row.uid] {
			if newCount == pageSize {
				rows = rows[:i]
				break
			}
			missing.AddNum(row.uid)
			newCount++
		}
		if row.uid <= known.oldest && i+1 >= int(pageSize) {
			rows = rows[:i+1]
			break
		}
	}
	var additions map[uint32]summary
	if newCount > 0 {
		var err error
		additions, err = fetchSummaries(c.UidFetch, missing, known.validity, true)
		if err != nil {
			return deltaPage{}, err
		}
	}
	page := deltaPage{Messages: make([]interface{}, 0, len(rows)), Total: total}
	for _, row := range rows {
		id := fmt.Sprintf("%d.%d", known.validity, row.uid)
		if known.ids[row.uid] {
			page.Messages = append(page.Messages, reference{id, row.unread})
		} else if fresh, ok := additions[row.uid]; ok {
			page.Messages = append(page.Messages, fresh)
		} else {
			return deltaPage{}, changed()
		}
		if row.seq > 1 {
			page.Next = id
		} else {
			page.Next = ""
		}
	}
	return page, nil
}
