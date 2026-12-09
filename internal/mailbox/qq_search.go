package mailbox

import (
	"strings"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/responses"
)

var escapeQuotedIMAP = strings.NewReplacer("\\", "\\\\", "\"", "\\\"")

// QQ ignores TEXT, and rejects synchronized literals even with CHARSET UTF-8.
// Quote the validated keyword as a single UTF-8 argument as accepted by this endpoint.
func qqSearch(c *client.Client, query string) ([]uint32, error) {
	if !validMailQuery(query) || query == "" {
		return nil, invalid()
	}
	value := imap.RawString("\"" + escapeQuotedIMAP.Replace(query) + "\"")
	var ids []uint32
	for _, field := range []imap.RawString{"SUBJECT", "FROM", "BODY"} {
		cmd := &imap.Command{Name: "UID", Arguments: []interface{}{
			imap.RawString("SEARCH"), imap.RawString("CHARSET"), imap.RawString("UTF-8"), field, value,
		}}
		result := new(responses.Search)
		status, err := c.Execute(cmd, result)
		if err != nil || status == nil || status.Err() != nil {
			return nil, unavailable()
		}
		ids = append(ids, result.Ids...)
	}
	return ids, nil
}
