package mailbox

import (
	"slices"
	"strings"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/commands"
	"github.com/emersion/go-imap/responses"
)

type folder struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Role  string  `json:"role,omitempty"`
	Total *uint32 `json:"total,omitempty"`
}

func folderRole(item *imap.MailboxInfo) string {
	if strings.EqualFold(item.Name, "INBOX") {
		return "inbox"
	}
	for _, attribute := range item.Attributes {
		switch role := strings.ToLower(attribute); role {
		case `\all`, `\archive`, `\drafts`, `\flagged`, `\important`, `\junk`, `\sent`, `\trash`:
			return role[1:]
		}
	}
	return ""
}

const folderLimit = 1024

type folderListing struct {
	folders []folder
	totals  map[string]*uint32
}

func (l *folderListing) Handle(resp imap.Resp) error {
	name, fields, ok := imap.ParseNamedResp(resp)
	if !ok {
		return responses.ErrUnhandled
	}
	switch name {
	case "LIST":
		var item imap.MailboxInfo
		if err := item.Parse(fields); err != nil {
			return err
		}
		if len(l.folders) < folderLimit && validFolder(item.Name) && !slices.ContainsFunc(item.Attributes,
			func(attr string) bool { return strings.EqualFold(attr, imap.NoSelectAttr) }) {
			l.folders = append(l.folders, folder{ID: item.Name, Name: item.Name, Role: folderRole(&item)})
		}
	case "STATUS":
		var status responses.Status
		if err := status.Handle(resp); err != nil {
			return err
		}
		if _, ok := status.Mailbox.Items[imap.StatusMessages]; ok && len(l.totals) < folderLimit {
			l.totals[status.Mailbox.Name] = &status.Mailbox.Messages
		}
	default:
		return responses.ErrUnhandled
	}
	return nil
}

func fetchFolders(c *client.Client, bulk bool) ([]folder, error) {
	cmd := (&commands.List{Mailbox: "*"}).Command()
	if bulk {
		cmd.Arguments = append(cmd.Arguments, imap.RawString("RETURN (STATUS (MESSAGES))"))
	}
	listing := folderListing{folders: []folder{}, totals: make(map[string]*uint32)}
	status, err := c.Execute(cmd, &listing)
	if err != nil || status.Err() != nil {
		return nil, unavailable()
	}
	for i, f := range listing.folders {
		if bulk {
			listing.folders[i].Total = listing.totals[f.ID]
			continue
		}
		box, err := c.Status(f.ID, []imap.StatusItem{imap.StatusMessages})
		if err != nil {
			continue
		}
		if _, ok := box.Items[imap.StatusMessages]; ok {
			listing.folders[i].Total = &box.Messages
		}
	}
	return listing.folders, nil
}

func listFolders(c *client.Client) ([]folder, error) {
	bulk, _ := c.Support("LIST-STATUS")
	folders, err := fetchFolders(c, bulk)
	if bulk && err != nil {
		folders, err = fetchFolders(c, false)
	}
	if err != nil {
		return nil, err
	}
	slices.SortFunc(folders, func(a, b folder) int {
		if strings.EqualFold(a.ID, "INBOX") && !strings.EqualFold(b.ID, "INBOX") {
			return -1
		}
		if strings.EqualFold(b.ID, "INBOX") && !strings.EqualFold(a.ID, "INBOX") {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return folders, nil
}
