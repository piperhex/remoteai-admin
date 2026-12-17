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

func unselectableAttribute(attr string) bool {
	// Extended LIST can report \NonExistent without also reporting \Noselect (RFC 5258).
	return strings.EqualFold(attr, imap.NoSelectAttr) || strings.EqualFold(attr, `\NonExistent`)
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
		if len(l.folders) < folderLimit && validFolder(item.Name) &&
			!slices.ContainsFunc(item.Attributes, unselectableAttribute) {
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

type folderListOptions struct {
	specialUse bool
	bulkStatus bool
}

func (options folderListOptions) command() *imap.Command {
	cmd := (&commands.List{Mailbox: "*"}).Command()
	var returns []string
	if options.specialUse {
		returns = append(returns, "SPECIAL-USE")
	}
	if options.bulkStatus {
		returns = append(returns, "STATUS (MESSAGES)")
	}
	if len(returns) > 0 {
		cmd.Arguments = append(cmd.Arguments, imap.RawString("RETURN ("+strings.Join(returns, " ")+")"))
	}
	return cmd
}

func fetchFolders(c *client.Client, options folderListOptions) ([]folder, error) {
	listing := folderListing{folders: []folder{}, totals: make(map[string]*uint32)}
	status, err := c.Execute(options.command(), &listing)
	if err != nil || status.Err() != nil {
		return nil, unavailable()
	}
	if options.bulkStatus {
		for i, f := range listing.folders {
			listing.folders[i].Total = listing.totals[f.ID]
		}
	}
	return listing.folders, nil
}

func listFolders(c *client.Client) ([]folder, error) {
	folders, pending, err := availableFolders(c)
	if err != nil || !pending {
		return folders, err
	}
	for i, f := range folders {
		box, err := c.Status(f.ID, []imap.StatusItem{imap.StatusMessages})
		if err != nil {
			continue
		}
		if _, ok := box.Items[imap.StatusMessages]; ok {
			folders[i].Total = &box.Messages
		}
	}
	return folders, nil
}

// Return selectable folders in a single LIST when possible. A client that opts in
// can render the directory before the slower per-folder STATUS fallback.
func availableFolders(c *client.Client) ([]folder, bool, error) {
	var options folderListOptions
	options.bulkStatus, _ = c.Support("LIST-STATUS")
	options.specialUse, _ = c.Support("SPECIAL-USE")
	folders, err := fetchFolders(c, options)
	if err != nil && options.bulkStatus {
		options.bulkStatus = false
		folders, err = fetchFolders(c, options)
	}
	if err != nil && options.specialUse {
		options = folderListOptions{}
		folders, err = fetchFolders(c, options)
	}
	if err != nil {
		return nil, false, err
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
	return folders, !options.bulkStatus && len(folders) > 0, nil
}
