package mailbox

import (
	"bufio"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

func appendTestDate(t *testing.T, c *client.Client, name, date string, arrival time.Time) {
	t.Helper()
	body := "Subject: " + name + "\r\n"
	if date != "" {
		body += "Date: " + date + "\r\n"
	}
	if err := c.Append("INBOX", nil, arrival, strings.NewReader(body+"\r\ncontent")); err != nil {
		t.Fatal(err)
	}
}

func TestDateOrderAcrossPagesWithoutSort(t *testing.T) {
	c := testIMAP(t)
	s := new(service)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < int(pageSize)+2; i++ {
		date := base.Add(-time.Duration(i) * time.Hour)
		appendTestDate(t, c, strconv.Itoa(i), date.Format(time.RFC1123Z), base)
	}
	// Missing or invalid sent dates use the arrival timestamp. Equal instants use descending UID.
	newest := base.Add(time.Hour)
	appendTestDate(t, c, "missing", "", newest)
	appendTestDate(t, c, "bad date", "not a valid date", newest)
	appendTestDate(t, c, "different zone", newest.In(time.FixedZone("test", 3600)).Format(time.RFC1123Z), base)
	page, err := s.listByDate(c, "account", "INBOX", "")
	if err != nil || len(page.Messages) != int(pageSize) || page.Next == "" {
		t.Fatal(page, err)
	}
	for i, want := range []string{"different zone", "bad date", "missing", "0", "1"} {
		row := page.Messages[i]
		if row.Subject != want || !row.Unread {
			t.Fatalf("row %d: %+v", i, row)
		}
	}
	if page.Messages[1].Date != newest.Format(time.RFC3339) {
		t.Fatal("unexpected fallback timestamp", page.Messages[1])
	}
	appendTestDate(t, c, "new arrival", "", newest.Add(time.Hour))
	tail, err := s.listByDate(c, "account", "INBOX", page.Next)
	if err != nil || len(tail.Messages) != 6 || tail.Next != "" {
		t.Fatal(tail, err)
	}
	all := append(page.Messages, tail.Messages...)
	for i := 0; i < int(pageSize)+2; i++ {
		if all[i+3].Subject != strconv.Itoa(i) {
			t.Fatalf("expected subject %d, got %+v", i, all[i+3])
		}
	}
	refreshed, err := s.listByDate(c, "account", "INBOX", "")
	if err != nil || refreshed.Messages[0].Subject != "new arrival" {
		t.Fatal(refreshed, err)
	}
	if _, err := s.listByDate(c, "account", "INBOX", "99.6"); err == nil {
		t.Fatal("accepted a cursor from a previous mailbox")
	}
}

func TestDateOrderHandlesEmptyFolderAndExpungedAnchor(t *testing.T) {
	c, s := testIMAP(t), new(service)
	if err := c.Create("Empty"); err != nil {
		t.Fatal(err)
	}
	page, err := s.listByDate(c, "account", "Empty", "")
	if err != nil || len(page.Messages) != 0 || page.Next != "" {
		t.Fatal(page, err)
	}
	box, err := c.Select("INBOX", false)
	if err != nil {
		t.Fatal(err)
	}
	set := new(imap.SeqSet)
	set.AddNum(6)
	err = c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.DeletedFlag}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Expunge(nil); err != nil {
		t.Fatal(err)
	}
	cursor := fmt.Sprintf("%d.6", box.UidValidity)
	if _, err := s.listByDate(c, "account", "INBOX", cursor); err == nil {
		t.Fatal("expunged anchor did not request a refresh")
	}
}

func TestDateOrderUsesUIDSortWhenAdvertised(t *testing.T) {
	local, peer := net.Pipe()
	defer local.Close()
	go func() {
		defer peer.Close()
		fmt.Fprint(peer, "* PREAUTH [CAPABILITY IMAP4rev1 SORT] ready\r\n")
		lines := bufio.NewScanner(peer)
		for lines.Scan() {
			tag, command, _ := strings.Cut(lines.Text(), " ")
			switch command {
			case "CAPABILITY":
				fmt.Fprint(peer, "* CAPABILITY IMAP4rev1 SORT\r\n")
			case "EXAMINE INBOX":
				fmt.Fprint(peer, "* 3 EXISTS\r\n")
			case `UID SORT (DATE) "UTF-8" ALL`:
				fmt.Fprint(peer, "* SORT 12 8 9\r\n")
			default:
				t.Errorf("unexpected IMAP command %q", command)
				fmt.Fprintf(peer, "%s BAD unexpected command\r\n", tag)
				continue
			}
			fmt.Fprintf(peer, "%s OK done\r\n", tag)
		}
	}()
	c, err := client.New(local)
	if err != nil {
		t.Fatal(err)
	}
	c.Timeout = time.Second * 3
	if _, err := c.Select("INBOX", true); err != nil {
		t.Fatal(err)
	}
	ids, supported, err := serverDateOrder(c, imap.NewSearchCriteria())
	if err != nil || !supported || !slices.Equal(ids, []uint32{9, 8, 12}) {
		t.Fatal(ids, err)
	}
}

func TestUIDOrderCacheIsolationAndInvalidation(t *testing.T) {
	var cache dateOrderCache
	key := orderKey{"a", "INBOX", 1, 7, 1}
	cache.remember(key, []uint32{6})
	for _, other := range []orderKey{
		{"b", "INBOX", 1, 7, 1}, {"a", "Other", 1, 7, 1}, {"a", "INBOX", 2, 7, 1},
		{"a", "INBOX", 1, 8, 1}, {"a", "INBOX", 1, 7, 0},
	} {
		if _, ok := cache.lookup(other); ok {
			t.Fatal("reused order from a different account, folder or mailbox state", other)
		}
	}
	if ids, ok := cache.lookup(key); !ok || !slices.Equal(ids, []uint32{6}) {
		t.Fatal("lost current order", ids)
	}
	cache.orders[key] = uidOrder{[]uint32{6}, time.Now().Add(-time.Second)}
	if _, ok := cache.lookup(key); ok {
		t.Fatal("reused an expired order")
	}
}
