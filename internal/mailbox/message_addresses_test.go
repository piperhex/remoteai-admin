package mailbox

import (
	"encoding/json"
	"mime"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/gin-gonic/gin"
)

func TestMessageAddressContract(t *testing.T) {
	conn := testIMAP(t)
	raw := "From: Sam <sam@example.org>\r\nReply-To: help@example.org\r\n" +
		"To: " + mime.BEncoding.Encode("UTF-8", "王晓") + " <xiao@example.org>, \"Doe, Ana\" <ana@example.org>\r\n" +
		"Cc: desk@example.org\r\nBcc: private@example.org\r\nSubject: Plans\r\n\r\nHello"
	if err := conn.Append("INBOX", nil, time.Now(), strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	request := func(path string, operation imapOperation, uid string) []byte {
		t.Helper()
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest("GET", "/api/mailbox/accounts/a/messages"+path, nil)
		ctx.Params = gin.Params{{Key: "id", Value: "a"}, {Key: "uid", Value: uid}}
		value, err := operation(ctx, conn, mailboxSource{scope: "a"})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(value)
		if err != nil || strings.Contains(string(data), "private@example.org") || strings.Contains(string(data), "\"bcc\"") {
			t.Fatalf("invalid address payload %s (%v)", data, err)
		}
		return data
	}
	page := request("?folder=INBOX&before=", (&service{}).accountMessages, "")
	var rows struct{ Messages []json.RawMessage }
	if err := json.Unmarshal(page, &rows); err != nil || len(rows.Messages) < 1 {
		t.Fatal("missing summary", err)
	}
	id := checkMessageAddresses(t, rows.Messages[0], false)
	checkMessageAddresses(t, request("/"+id+"/preview?folder=INBOX", accountMessagePreview, id), true)
	checkMessageAddresses(t, request("/"+id+"?folder=INBOX", accountMessage, id), true)
}

func checkMessageAddresses(t *testing.T, data []byte, detail bool) string {
	t.Helper()
	// The same requests and fields must keep working in pre-recipient clients.
	var legacy struct {
		ID, Subject, From, ReplyTo, Body string
	}
	if err := json.Unmarshal(data, &legacy); err != nil || legacy.From != "Sam <sam@example.org>" ||
		legacy.Subject != "Plans" || legacy.ID == "" {
		t.Fatal(legacy, err)
	}
	if detail && (legacy.ReplyTo != "help@example.org" || legacy.Body != "Hello") {
		t.Fatal(legacy)
	}
	var addresses struct{ To, Cc []recipient }
	want := []recipient{{Email: "xiao@example.org", Name: "王晓"}, {Email: "ana@example.org", Name: "Doe, Ana"}}
	if err := json.Unmarshal(data, &addresses); err != nil || !slices.Equal(addresses.To, want) ||
		!slices.Equal(addresses.Cc, []recipient{{Email: "desk@example.org"}}) {
		t.Fatal(addresses, err)
	}
	return legacy.ID
}

func TestNoDisclosedRecipients(t *testing.T) {
	envelope := &imap.Envelope{
		To:  []*imap.Address{nil, {MailboxName: "undisclosed-recipients"}, {}},
		Bcc: []*imap.Address{{MailboxName: "private", HostName: "example.org"}},
	}
	for _, e := range []*imap.Envelope{envelope, nil} {
		data, err := json.Marshal(messageSummary(&imap.Message{Envelope: e}, 1))
		if err != nil || !strings.Contains(string(data), `"to":[]`) || strings.Contains(string(data), "private") {
			t.Fatalf("expected an empty To list, got %s (%v)", data, err)
		}
	}
}
