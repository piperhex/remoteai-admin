package mailbox

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMailboxSearchAndPageTotals(t *testing.T) {
	c, s := testIMAP(t), new(service)
	now := time.Now().Truncate(time.Second)
	const matches = 65
	for i := 0; i < matches; i++ {
		date := now.Add(-time.Duration(i) * time.Hour)
		source := fmt.Sprintf("Date: %s\r\nSubject: Item %d\r\nFrom: team@example.org\r\n\r\n跨页关键词", date.Format(time.RFC1123Z), i)
		if err := c.Append("INBOX", nil, now, strings.NewReader(source)); err != nil {
			t.Fatal(err)
		}
	}
	for _, byDate := range []bool{false, true} {
		for _, q := range []string{"", "跨页关键词", "Item", "team@example.org", "absent"} {
			req := listRequest{folder: "INBOX", query: q, byDate: byDate}
			want := matches
			if q == "" {
				want++
			}
			if q == "absent" {
				want = 0
			}
			var received []string
			for i := 0; ; i++ {
				page, err := s.mailPage(c, "account", req)
				if i > 3 || err != nil || int(page.Total) != want {
					t.Fatalf("date=%t q=%q page=%d total=%d err=%v", byDate, q, i, page.Total, err)
				}
				for _, msg := range page.Messages {
					if slices.Contains(received, msg.ID) {
						t.Fatal("duplicate UID", msg.ID)
					}
					if q != "" && q != "absent" {
						n := len(received)
						if !byDate {
							n = matches - n - 1
						}
						if msg.Subject != "Item "+strconv.Itoa(n) {
							t.Fatal("wrong ordering", msg.Subject, n)
						}
					}
					received = append(received, msg.ID)
				}
				if page.Next == "" {
					break
				}
				req.before = page.Next
			}
			if len(received) != want {
				t.Fatal("pagination lost messages", q, len(received), want)
			}
		}
	}
}

func TestMailboxRejectsInvalidSearchAndMissingAnchor(t *testing.T) {
	s := new(service)
	for _, q := range []string{"a\r\nb", strings.Repeat("中", maxQueryRunes+1)} {
		if _, err := s.mailPage(nil, "a", listRequest{folder: "INBOX", query: q}); err == nil {
			t.Fatal("invalid search accepted")
		}
	}
	c := testIMAP(t)
	p, err := s.mailPage(c, "a", listRequest{folder: "INBOX"})
	if err != nil || len(p.Messages) != 1 {
		t.Fatal(p, err)
	}
	for _, byDate := range []bool{true, false} {
		_, err = s.mailPage(c, "a", listRequest{folder: "INBOX", query: "no such item", before: p.Messages[0].ID, byDate: byDate})
		if err == nil || err.Error() != "client.mail.changed" {
			t.Fatal(err)
		}
	}
}

func TestQQSearchSupportsChineseAndEscapedTermsAcrossPages(t *testing.T) {
	c, s := testIMAP(t), new(service)
	const keyword = "通知 \"June\" \\ 计划"
	now := time.Now().Truncate(time.Second)
	for i := 0; i < int(pageSize)+5; i++ {
		date := now.Add(-time.Duration(i) * time.Hour)
		source := fmt.Sprintf("Date: %s\r\nSubject: Batch %02d\r\n\r\n%s", date.Format(time.RFC1123Z), i, keyword)
		if err := c.Append("INBOX", nil, date, strings.NewReader(source)); err != nil {
			t.Fatal(err)
		}
	}
	hosts := []string{
		sourceFor(account{ID: "preset", Provider: "qq"}, mailCredential{}).host,
		sourceFor(account{ID: "custom", Provider: "other"}, mailCredential{servers: &mailServers{IMAPHost: "imap.qq.com"}}).host,
	}
	for _, host := range hosts {
		if host != "imap.qq.com" {
			t.Fatal("QQ endpoint not recognized")
		}
		for _, byDate := range []bool{false, true} {
			req := listRequest{folder: "INBOX", query: keyword, imapHost: host, byDate: byDate}
			p, err := s.mailPage(c, host, req)
			if err != nil || p.Total != pageSize+5 || len(p.Messages) != int(pageSize) || p.Next == "" {
				t.Fatalf("date=%t total=%d rows=%d continuation=%q err=%v", byDate, p.Total, len(p.Messages), p.Next, err)
			}
			req.before = p.Next
			next, err := s.mailPage(c, host, req)
			if err != nil || len(next.Messages) != 5 || next.Next != "" || next.Total != p.Total {
				t.Fatal("lost second page", err)
			}
			for i, m := range append(p.Messages, next.Messages...) {
				n := i
				if !byDate {
					n = int(p.Total) - 1 - i
				}
				if m.Subject != fmt.Sprintf("Batch %02d", n) || !m.Unread {
					t.Fatal("wrong order or changed flags", m)
				}
			}
			req.before, req.query = "", "不存在的关键词"
			empty, err := s.mailPage(c, host, req)
			if err != nil || len(empty.Messages) != 0 || empty.Total != 0 || empty.Next != "" {
				t.Fatal("no-match query included messages", err)
			}
		}
	}
	for _, q := range []string{"", "quote\r\nbad", string([]byte{255}), strings.Repeat("字", maxQueryRunes+1)} {
		if _, err := qqSearch(nil, q); err == nil {
			t.Fatal("invalid quoted search keyword")
		}
	}
}

func TestLargeMailboxSearchPreservesMatchesThroughDateWindows(t *testing.T) {
	c, s := testIMAP(t), new(service)
	base := utcDay(time.Now())
	for i := 0; i < smallDateIndex+5; i++ {
		date := base.Add(-time.Duration(i) * time.Hour)
		appendTestDate(t, c, fmt.Sprintf("keep %03d", i), date.Format(time.RFC1123Z), date)
		if i%4 == 0 {
			appendTestDate(t, c, "skip", date.Format(time.RFC1123Z), date)
		}
	}
	req := listRequest{folder: "INBOX", query: "keep", byDate: true}
	n := 0
	for {
		page, err := s.mailPage(c, "a", req)
		if err != nil || page.Total != smallDateIndex+5 {
			t.Fatal(err, page.Total)
		}
		for _, row := range page.Messages {
			if row.Subject != fmt.Sprintf("keep %03d", n) {
				t.Fatal(n, row.Subject)
			}
			n++
		}
		if page.Next == "" {
			break
		}
		req.before = page.Next
	}
	if n != smallDateIndex+5 {
		t.Fatal("incomplete search", n)
	}
}
