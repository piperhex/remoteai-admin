package mailbox

import (
	"bufio"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/client"
)

func TestLargeInboxDateWindowsAcrossPages(t *testing.T) {
	c, s := testIMAP(t), new(service)
	base := utcDay(time.Now()).Add(12 * time.Hour)
	old := base.AddDate(-18, 0, 0)
	for i := 0; i < smallDateIndex; i++ {
		appendTestDate(t, c, "archive", old.Format(time.RFC1123Z), old)
	}
	var expected []string
	for i := 0; i < 65; i++ {
		date := base.Add(-time.Duration(i) * time.Hour)
		name := strconv.Itoa(i)
		expected = append(expected, name)
		appendTestDate(t, c, name, date.In(time.FixedZone("east", 14*3600)).Format(time.RFC1123Z), old)
	}
	appendTestDate(t, c, "arrival fallback", "malformed date", base.Add(time.Hour))
	appendTestDate(t, c, "future", base.AddDate(40, 0, 0).Format(time.RFC1123Z), old)
	expected = append([]string{"future", "arrival fallback"}, expected...)
	page, err := s.listByDate(c, "a", "INBOX", "")
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 2; n++ {
		if n != 0 {
			page, err = s.listByDate(c, "a", "INBOX", page.Next)
		}
		if err != nil || page.Next == "" || len(page.Messages) != int(pageSize) {
			t.Fatal(n, page, err)
		}
		for i, row := range page.Messages {
			if row.Subject != expected[n*int(pageSize)+i] || !row.Unread {
				t.Fatal(n, i, row)
			}
		}
	}
	// Old UIDs were never needed to establish the first 60 positions.
	for _, block := range s.dateFacts.blocks {
		b := block.Value.(*dateBlock)
		if b.key.block == 0 && b.present[1] != 0 {
			t.Fatal("fetched old message headers for recent pages")
		}
	}
}

func TestDateWindowSparseDatesAndExpungedAnchor(t *testing.T) {
	c, s := testIMAP(t), new(service)
	base := time.Date(1988, 2, 29, 11, 0, 0, 0, time.UTC)
	appendTestDate(t, c, "east", base.In(time.FixedZone("east", 14*3600)).Format(time.RFC1123Z), base.AddDate(25, 0, 0))
	appendTestDate(t, c, "west", base.In(time.FixedZone("west", -11*3600)).Format(time.RFC1123Z), base.AddDate(28, 0, 0))
	appendTestDate(t, c, "missing", "", base.Add(-time.Hour))
	box, err := c.Select("INBOX", true)
	if err != nil {
		t.Fatal(err)
	}
	key := orderKey{"a", "INBOX", box.UidValidity, box.UidNext, box.Messages}
	page, err := s.windowDatePage(c, key, 0)
	if err != nil || len(page.Messages) != 4 || page.Next != "" {
		t.Fatal(page, err)
	}
	got := []string{page.Messages[1].Subject, page.Messages[2].Subject, page.Messages[3].Subject}
	if !reflect.DeepEqual(got, []string{"west", "east", "missing"}) {
		t.Fatal(got)
	}
	uid, err := parseUID(page.Messages[1].ID, box.UidValidity)
	if err != nil {
		t.Fatal(err)
	}
	rest, err := s.windowDatePage(c, key, uid)
	if err != nil || len(rest.Messages) != 2 || rest.Messages[0].Subject != "east" || rest.Next != "" {
		t.Fatal(rest, err)
	}
	if _, err = s.windowDatePage(c, key, box.UidNext+1); err == nil || err.Error() != "client.mail.changed" {
		t.Fatal(err)
	}
}

func TestAdvertisedSortRejectionStillReturnsInbox(t *testing.T) {
	local, peer := net.Pipe()
	defer local.Close()
	go func() {
		defer peer.Close()
		fmt.Fprint(peer, "* PREAUTH [CAPABILITY IMAP4rev1 SORT] ready\r\n")
		lines := bufio.NewScanner(peer)
		for lines.Scan() {
			tag, command, _ := strings.Cut(lines.Text(), " ")
			switch {
			case command == "CAPABILITY":
				fmt.Fprint(peer, "* CAPABILITY IMAP4rev1 SORT\r\n")
			case command == "EXAMINE INBOX":
				fmt.Fprint(peer, "* 1 EXISTS\r\n* OK [UIDVALIDITY 10] stable\r\n* OK [UIDNEXT 8] next\r\n")
			case strings.HasPrefix(command, "UID SORT "):
				fmt.Fprintf(peer, "%s NO [BADCHARSET] unsupported\r\n", tag)
				continue
			case strings.HasPrefix(command, "UID FETCH "):
				fields := `UID 7 INTERNALDATE "01-Feb-2020 10:00:00 +0000"`
				if strings.Contains(command, "ENVELOPE") {
					fields += ` FLAGS () ENVELOPE (NIL "After rejection" NIL NIL NIL NIL NIL NIL NIL NIL)`
				}
				header := "Date: Sat, 1 Feb 2020 10:00:00 +0000\r\n\r\n"
				fmt.Fprintf(peer, "* 1 FETCH (%s BODY[HEADER.FIELDS (DATE)] {%d}\r\n%s)\r\n", fields, len(header), header)
			default:
				t.Errorf("unexpected command %q", command)
				return
			}
			fmt.Fprintf(peer, "%s OK done\r\n", tag)
		}
	}()
	c, err := client.New(local)
	if err != nil {
		t.Fatal(err)
	}
	c.Timeout = 3 * time.Second
	page, err := new(service).listByDate(c, "a", "INBOX", "")
	if err != nil || len(page.Messages) != 1 || page.Messages[0].Subject != "After rejection" {
		t.Fatal(page, err)
	}
}

func TestCanonicalDateParserHandlesObsoleteZoneAndAttachedComment(t *testing.T) {
	for _, raw := range []string{"Wed, 9 Dec 2026 10:00:00 +0800(CST)", "Tue, 8 Dec 2026 18:00:00 PST"} {
		got := headerDate(strings.NewReader("Date: "+raw+"\r\n\r\n"), time.Time{})
		if got.UTC().Format(time.RFC3339) != "2026-12-09T02:00:00Z" {
			t.Fatal(raw, got)
		}
	}
	china := time.Date(2026, 12, 9, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if !normalizeMailZone(china, "Wed, 9 Dec 2026 10:00:00 +0800").Equal(china) {
		t.Fatal("lost numeric zone")
	}
	if normalizeMailZone(china, "Wed, 9 Dec 2026 10:00:00 CST").UTC().Hour() != 16 {
		t.Fatal("wrong RFC zone")
	}
}

func TestDateFactsReuseAcrossNewArrivalsButIsolateOtherMailboxes(t *testing.T) {
	var f dateFacts
	key := orderKey{"a", "INBOX", 1, 9, 2}
	f.remember(key, []datedUID{{7, 123}})
	key.next++
	key.count++
	known, missing := f.lookup(key, []uint32{7, 8})
	if !reflect.DeepEqual(known, []datedUID{{7, 123}}) || !reflect.DeepEqual(missing, []uint32{8}) {
		t.Fatal(known, missing)
	}
	for _, other := range []orderKey{
		{"b", "INBOX", 1, 10, 3}, {"a", "Other", 1, 10, 3}, {"a", "INBOX", 2, 10, 3}, {"a", "INBOX", 0, 10, 3},
	} {
		known, _ = f.lookup(other, []uint32{7})
		if len(known) != 0 {
			t.Fatal(other, known)
		}
	}
}

func TestWindowResumesFromHeadersAlreadyReceivedWhenFetchFails(t *testing.T) {
	local, peer := net.Pipe()
	defer local.Close()
	var commands []string
	finished := make(chan struct{})
	go func() {
		defer peer.Close()
		defer close(finished)
		fmt.Fprint(peer, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		lines := bufio.NewScanner(peer)
		for lines.Scan() {
			tag, cmd, _ := strings.Cut(lines.Text(), " ")
			if cmd == "EXAMINE INBOX" {
				fmt.Fprintf(peer, "* 2 EXISTS\r\n%s OK done\r\n", tag)
				continue
			}
			if !strings.HasPrefix(cmd, "UID FETCH ") {
				t.Errorf("unexpected command %s", cmd)
				return
			}
			commands = append(commands, cmd)
			uid := 7 + len(commands) - 1
			const response = "* %d FETCH (UID %d INTERNALDATE \"01-Feb-2020 10:00:00 +0000\" BODY[HEADER.FIELDS (DATE)] NIL)\r\n"
			fmt.Fprintf(peer, response, len(commands), uid)
			if len(commands) == 1 {
				fmt.Fprintf(peer, "%s NO temporary failure\r\n", tag)
				continue
			}
			fmt.Fprintf(peer, "%s OK done\r\n", tag)
			return
		}
	}()
	c, err := client.New(local)
	if err != nil {
		t.Fatal(err)
	}
	c.Timeout = 3 * time.Second
	if _, err = c.Select("INBOX", true); err != nil {
		t.Fatal(err)
	}
	facts := new(dateFacts)
	makeWindow := func() *dateWindow { return newDateWindow(orderKey{"a", "INBOX", 1, 9, 2}, datedUID{}) }
	if err = makeWindow().collect(c, facts, []uint32{7, 8}); err == nil {
		t.Fatal("expected interrupted fetch")
	}
	w := makeWindow()
	if err = w.collect(c, facts, []uint32{7, 8}); err != nil || len(w.rows) != 2 {
		t.Fatal(w.rows, err)
	}
	<-finished
	if len(commands) != 2 || !strings.HasPrefix(commands[1], "UID FETCH 8 ") {
		t.Fatal(commands)
	}
}
