package mailbox

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
)

func TestMarkInboxReadPreservesConcurrentMailAndExcludesReopenedMail(t *testing.T) {
	c := testIMAP(t)
	at := time.Now().UTC().Truncate(time.Second)
	appendMessage := func(subject string, received time.Time) {
		t.Helper()
		if err := c.Append("INBOX", nil, received, strings.NewReader("Subject: "+subject+"\r\n\r\nBody")); err != nil {
			t.Fatal(err)
		}
	}
	appendMessage("old", at.Add(-time.Minute))
	snapshot, err := inboxStatus(c)
	if err != nil {
		t.Fatal(err)
	}
	appendMessage("new", at.Add(time.Minute))
	delayed, err := inboxStatus(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, observed := range []string{"", fmt.Sprintf("%d.%d", snapshot.UidValidity, snapshot.UidNext)} {
		first, err := firstAfterClick(c, delayed, at, observed)
		if err != nil || first != snapshot.UidNext {
			t.Fatalf("slow connection: first=%d, err=%v", first, err)
		}
	}
	cut := readCutoff{at, fmt.Sprintf("%d.%d", snapshot.UidValidity, snapshot.UidNext)}
	if err := markThroughSnapshot(c, snapshot); err != nil {
		t.Fatal(err)
	}
	page, err := listMessages(c, "INBOX", "")
	if err != nil || !page.Messages[0].Unread || page.Messages[1].Unread {
		t.Fatal(page, err)
	}
	if _, err := c.Select("INBOX", false); err != nil {
		t.Fatal(err)
	}
	old := new(imap.SeqSet)
	old.AddNum(snapshot.UidNext - 1)
	if err := c.UidStore(old, imap.FormatFlagsOp(imap.RemoveFlags, true), []interface{}{imap.SeenFlag}, nil); err != nil {
		t.Fatal(err)
	}
	status, err := inboxStatus(c)
	if err != nil {
		t.Fatal(status, err)
	}
	// The in-memory IMAP backend implements flag search but hardcodes STATUS UNSEEN to zero.
	ids, err := c.UidSearch(&imap.SearchCriteria{WithoutFlags: []string{imap.SeenFlag}})
	if err != nil || len(ids) != 2 {
		t.Fatal(ids, err)
	}
	status.Unseen = uint32(len(ids))
	// When a provider renumbers the inbox, the time fallback must produce the same badge.
	for _, marker := range []readCutoff{cut, {before: at, cursor: "0.1"}} {
		count := marker.unreadCount(c, status)
		if count == nil || *count != 1 {
			t.Fatal("expected just the new message", count)
		}
	}
	update, err := arrivals(c, status, fmt.Sprintf("%d.1", status.UidValidity), cut)
	if err != nil || len(update.Messages) != 1 || update.Messages[0].Subject != "new" {
		t.Fatal(update, err)
	}
}
