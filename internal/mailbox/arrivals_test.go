package mailbox

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
)

func TestMailArrivalsUseUIDEvenWhenUnreadCountDoesNotChange(t *testing.T) {
	c := testIMAP(t)
	status := func() *imap.MailboxStatus {
		s, e := c.Status("INBOX", []imap.StatusItem{imap.StatusUidValidity, imap.StatusUidNext, imap.StatusUnseen})
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	if err := c.Append("INBOX", nil, time.Now(), strings.NewReader("Subject: Old\r\n\r\nBefore subscription")); err != nil {
		t.Fatal(err)
	}
	initial := status()
	seen, e := arrivals(c, initial, "", readCutoff{})
	if e != nil || len(seen.Messages) != 0 || seen.Cursor == "" {
		t.Fatal(seen, e)
	}
	if _, err := c.Select("INBOX", false); err != nil {
		t.Fatal(err)
	}
	all := new(imap.SeqSet)
	all.AddRange(1, 0)
	if err := c.Store(all, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.SeenFlag}, nil); err != nil {
		t.Fatal(err)
	}
	raw := "From: Sender <sender@example.test>\r\nSubject: Agenda\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Meet at three</p><script>private</script>"
	if err := c.Append("INBOX", nil, time.Now(), strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	before := status()
	if initial.Unseen != before.Unseen {
		t.Fatalf("fixture unread changed from %d to %d", initial.Unseen, before.Unseen)
	}
	update, err := arrivals(c, before, seen.Cursor, readCutoff{})
	if err != nil || len(update.Messages) != 1 || update.Messages[0].Preview != "Meet at three" ||
		update.Messages[0].Subject != "Agenda" {
		t.Fatal(update, err)
	}
	if before.Unseen != status().Unseen {
		t.Fatal("preview marked message read")
	}
	for _, cursor := range []string{update.Cursor, "999.1"} {
		next, e := arrivals(c, status(), cursor, readCutoff{})
		if e != nil || len(next.Messages) != 0 {
			t.Fatal(cursor, next, e)
		}
	}
}
