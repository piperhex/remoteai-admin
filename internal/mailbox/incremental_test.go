package mailbox

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
)

func TestIncrementalFolderPreservesKnownRowsAndReportsEdits(t *testing.T) {
	c := testIMAP(t)
	appendMail := func(subject string) {
		t.Helper()
		if err := c.Append("INBOX", nil, time.Now(), strings.NewReader("Subject: "+subject+"\r\n\r\nBody")); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 39; i++ {
		appendMail(strconv.Itoa(i))
	}
	first, err := listMessages(c, "INBOX", "")
	if err != nil {
		t.Fatal(err)
	}
	prefix, _, _ := strings.Cut(first.Messages[0].ID, ".")
	var ids []string
	for _, row := range first.Messages {
		_, uid, _ := strings.Cut(row.ID, ".")
		ids = append(ids, uid)
	}
	known := parseKnown(prefix + "." + strings.Join(ids, ","))
	if _, err := c.Select("INBOX", false); err != nil {
		t.Fatal(err)
	}
	changeFlag := func(id, flag string) {
		t.Helper()
		n, err := parseUID(id, known.validity)
		if err != nil {
			t.Fatal(err)
		}
		set := new(imap.SeqSet)
		set.AddNum(n)
		if err := c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{flag}, nil); err != nil {
			t.Fatal(err)
		}
	}
	changeFlag(first.Messages[0].ID, imap.SeenFlag)
	changeFlag(first.Messages[1].ID, imap.DeletedFlag)
	if err := c.Expunge(nil); err != nil {
		t.Fatal(err)
	}
	appendMail("new arrival")
	result, err := incrementalFolder(c, listRequest{folder: "INBOX"}, known)
	if err != nil {
		t.Fatal(err)
	}
	page := result.(deltaPage)
	if page.Total != first.Total || page.Next != first.Next || len(page.Messages) != len(first.Messages) {
		t.Fatal(page)
	}
	if page.Messages[0].(summary).Subject != "new arrival" {
		t.Fatal(page.Messages[0])
	}
	for i, item := range page.Messages[1:] {
		ref := item.(reference)
		if ref.ID == first.Messages[1].ID || (i == 0 && (ref.ID != first.Messages[0].ID || ref.Unread)) {
			t.Fatal(ref)
		}
	}
	known.validity++
	result, err = incrementalFolder(c, listRequest{folder: "INBOX"}, known)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.(messagePage).Messages) != int(pageSize) {
		t.Fatal("expected full replacement")
	}
}

func TestIncrementalReferencesAreScopedAndBounded(t *testing.T) {
	for _, bad := range []string{"", "0.1", "1.0", "7.1,x", "2.4294967296", strings.Repeat("9", 2000)} {
		if len(parseKnown(bad).ids) != 0 {
			t.Fatal("accepted invalid hint", bad)
		}
	}
	known := parseKnown("2.7,5")
	input := messagePage{Messages: []summary{{ID: "2.7", Unread: true}, {ID: "3.5"}, {ID: "2.4"}}, Total: 3}
	page := compactPage(input, known)
	if page.Messages[0] != (reference{"2.7", true}) || !reflect.DeepEqual(page.Messages[1], input.Messages[1]) ||
		!reflect.DeepEqual(page.Messages[2], input.Messages[2]) {
		t.Fatal(page)
	}
}
