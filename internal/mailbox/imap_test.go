package mailbox

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"mime"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/server"
)

func testIMAP(t *testing.T) *client.Client {
	t.Helper()
	keys := httptest.NewTLSServer(nil)
	defer keys.Close()
	pool := x509.NewCertPool()
	pool.AddCert(keys.Certificate())
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: keys.TLS.Certificates})
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(memory.New())
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	tlsConn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second * 5}, "tcp", listener.Addr().String(),
		&tls.Config{RootCAs: pool, ServerName: "example.com", MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tlsConn.Close() })
	c, err := client.New(tlsConn)
	if err != nil {
		t.Fatal(err)
	}
	c.Timeout = time.Second * 5
	if err = authenticateIMAP(c, providers["qq"], "username", mailCredential{method: appPassword, secret: "incorrect"}); err == nil {
		t.Fatal("bad credentials accepted")
	}
	if err = authenticateIMAP(c, providers["qq"], "username", mailCredential{method: appPassword, secret: "password"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFolderRole(t *testing.T) {
	for _, tc := range []struct {
		name, attribute, want string
	}{
		{"Inbox", `\HasNoChildren`, "inbox"},
		{"Gesendet", `\sEnT`, "sent"},
		{"[Gmail]/Tous les messages", `\All`, "all"},
		{"Projects/Drafts", `\HasNoChildren`, ""},
	} {
		info := &imap.MailboxInfo{Name: tc.name, Attributes: []string{`\Subscribed`, tc.attribute}}
		if got := folderRole(info); got != tc.want {
			t.Errorf("folderRole(%q, %q) = %q, want %q", tc.name, tc.attribute, got, tc.want)
		}
	}
}

func TestIMAPFoldersPaginationAndRead(t *testing.T) {
	c := testIMAP(t)
	for i := 0; i < int(pageSize)+1; i++ {
		message := "From: " + mime.BEncoding.Encode("UTF-8", "项目组") + " <sender@example.com>\r\n" +
			"Reply-To: team@example.com\r\nMessage-ID: <thread" + strconv.Itoa(i) + "@example.test>\r\n" +
			"Subject: message " + strconv.Itoa(i) + "\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n你好"
		if err := c.Append("INBOX", nil, time.Now(), strings.NewReader(message)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Create("Drafts"); err != nil {
		t.Fatal(err)
	}
	folders, err := listFolders(c)
	if err != nil || len(folders) != 2 || folders[0].ID != "INBOX" || folders[0].Total == nil ||
		*folders[0].Total != pageSize+2 || folders[1].Total == nil || *folders[1].Total != 0 {
		t.Fatal(folders, err)
	}
	first, err := listMessages(c, "INBOX", "")
	if err != nil || len(first.Messages) != int(pageSize) || first.Next == "" {
		t.Fatal(first, err)
	}
	latest := first.Messages[0]
	if latest.Subject != "message 30" || !latest.Unread || latest.From != "项目组 <sender@example.com>" {
		t.Fatal(latest)
	}
	next, err := listMessages(c, "INBOX", first.Next)
	if err != nil || len(next.Messages) != 2 || next.Next != "" || next.Messages[0].Subject != "message 0" {
		t.Fatal(next, err)
	}
	d, err := readMessage(c, "INBOX", latest.ID)
	if d.InternetMessageID != "<thread30@example.test>" {
		t.Fatal("original message id unavailable", d.InternetMessageID)
	}
	if err != nil || d.Body != "你好" || d.Truncated || d.Unread || d.ReplyTo != "team@example.com" {
		t.Fatal(d, err)
	}
	first, err = listMessages(c, "INBOX", "")
	if err != nil || first.Messages[0].Unread {
		t.Fatal("message remained unread", err)
	}
	if _, err = readMessage(c, "INBOX", "99.6"); err == nil {
		t.Fatal("stale UIDVALIDITY was accepted")
	}
}

func TestPreviewPreservesUnreadUntilOpened(t *testing.T) {
	c := testIMAP(t)
	for _, subject := range []string{"first", "second"} {
		msg := "Subject: " + subject + "\r\nContent-Type: text/plain\r\n\r\nbody"
		if err := c.Append("INBOX", nil, time.Now(), strings.NewReader(msg)); err != nil {
			t.Fatal(err)
		}
	}
	page, err := listMessages(c, "INBOX", "")
	if err != nil || len(page.Messages) < 2 {
		t.Fatal(page, err)
	}
	for _, row := range page.Messages[:2] {
		d, err := loadMessage(c, "INBOX", row.ID, true)
		if err != nil || d.Body != "body" || !d.Unread {
			t.Fatal(d, err)
		}
	}
	page, err = listMessages(c, "INBOX", "")
	if err != nil || !page.Messages[0].Unread || !page.Messages[1].Unread {
		t.Fatal("preview changed IMAP flags", page, err)
	}
	for i := 0; i < 2; i++ {
		if read, err := markMessageRead(c, "INBOX", page.Messages[1].ID); err != nil || !read {
			t.Fatal(read, err)
		}
	}
	page, err = listMessages(c, "INBOX", "")
	if err != nil || !page.Messages[0].Unread || page.Messages[1].Unread {
		t.Fatal("unexpected read flags after opening one preview", page, err)
	}
}

func TestTextPartUsesDisplayContent(t *testing.T) {
	text := &imap.BodyStructure{
		MIMEType: "text", MIMESubType: "plain", Encoding: "base64", Params: map[string]string{"charset": "GB18030"},
	}
	root := &imap.BodyStructure{MIMEType: "multipart", MIMESubType: "alternative", Parts: []*imap.BodyStructure{
		{MIMEType: "text", MIMESubType: "html"}, {MIMEType: "text", MIMESubType: "plain", Disposition: "attachment"}, text,
	}}
	selected := bodyParts(root, nil).plain
	if selected.part != text || len(selected.path) != 1 || selected.path[0] != 3 {
		t.Fatal(selected)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte{0xc4, 0xe3, 0xba, 0xc3})
	body, truncated, err := decodePart(strings.NewReader(encoded), text)
	if err != nil || body != "你好" || truncated {
		t.Fatal(body, truncated, err)
	}
	source := "<head><style>hidden</style></head><p>Hello &amp; welcome</p><script>hidden</script><img src='/remote'>"
	body, truncated, err = decodePart(strings.NewReader(source), root.Parts[0])
	_, body = renderMailHTML(body)
	if err != nil || truncated || strings.TrimSpace(body) != "Hello & welcome" {
		t.Fatal(body, truncated, err)
	}
	body, truncated, err = decodePart(bytes.NewReader(bytes.Repeat([]byte("x"), maxBodyBytes+10)),
		&imap.BodyStructure{MIMEType: "text", MIMESubType: "plain"})
	if err != nil || len(body) != maxBodyBytes || !truncated {
		t.Fatal(len(body), truncated, err)
	}
}

func TestSplitFetchPreservesSummaryAndDisplayStructure(t *testing.T) {
	const validity, uid = 3, 97
	sent := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	for _, byUID := range []bool{false, true} {
		fetch := func(_ *imap.SeqSet, _ []imap.FetchItem, ch chan *imap.Message) error {
			defer close(ch)
			envelope := &imap.Message{SeqNum: 6, Envelope: &imap.Envelope{Subject: "Split response"}}
			flags := &imap.Message{SeqNum: 6, Uid: uid, Flags: []string{imap.SeenFlag}, InternalDate: sent.Add(time.Hour)}
			if byUID {
				envelope.Uid, flags.SeqNum = uid, 5
			}
			header := "Date: " + sent.Format(time.RFC1123Z) + "\r\n\r\n"
			section := dateHeaderSection()
			section.Peek = false
			flags.Body = map[*imap.BodySectionName]imap.Literal{section: strings.NewReader(header)}
			ch <- envelope
			ch <- flags
			return nil
		}
		rows, err := fetchSummaries(fetch, nil, validity, byUID)
		row := rows[uid]
		if err != nil || row.ID != "3.97" || row.Subject != "Split response" || row.Unread || row.Date != sent.Format(time.RFC3339) {
			t.Fatal(byUID, row, err)
		}
	}
	meta := mergeFetchedMessage(&imap.Message{Uid: uid}, &imap.Message{BodyStructure: &imap.BodyStructure{MIMEType: "text"}})
	if meta.Uid != uid || meta.BodyStructure == nil {
		t.Fatal("lost display structure")
	}
}
