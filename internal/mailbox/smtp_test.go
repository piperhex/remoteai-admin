package mailbox

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestSendSMTPEnvelopeAndMIME(t *testing.T) {
	const sender = "sender@example.test"
	m := outgoing{To: "First <one@example.test>, two@example.test", Subject: "你好", Body: "你好\n.\nend"}
	to, err := recipients(m.To)
	m.InReplyTo = "<parent-thread@example.test>"
	if err != nil {
		t.Fatal(err)
	}
	data, err := composeMessage(sender, to, m)
	if err != nil {
		t.Fatal(err)
	}
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	captured := make(chan []byte, 1)
	go func() { captured <- acceptSubmission(peer) }()
	c, err := smtp.NewClient(conn, "example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := submit(c, sender, to, data); err != nil {
		t.Fatal(err)
	}
	parsed, err := mail.ReadMessage(strings.NewReader(string(<-captured)))
	if err != nil {
		t.Fatal(err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject"))
	if parsed.Header.Get("In-Reply-To") != m.InReplyTo || parsed.Header.Get("References") != m.InReplyTo {
		t.Fatal("reply headers missing from delivered message")
	}
	body, readErr := io.ReadAll(quotedprintable.NewReader(parsed.Body))
	if err != nil || readErr != nil || subject != m.Subject || strings.TrimSpace(string(body)) != m.Body ||
		parsed.Header.Get("From") != "<sender@example.test>" {
		t.Fatal(subject, string(body), err, readErr)
	}
}

func acceptSubmission(conn net.Conn) []byte {
	// Test-only SMTP recipient, isolated from the network.
	reader := textproto.NewReader(bufio.NewReader(conn))
	fmt.Fprint(conn, "220 local.test ready\r\n")
	for _, command := range []string{"EHLO ", "MAIL FROM:<sender@example.test>", "RCPT TO:<one@example.test>",
		"RCPT TO:<two@example.test>", "DATA"} {
		line, err := reader.ReadLine()
		if err != nil || !strings.HasPrefix(line, command) {
			conn.Close()
			return nil
		}
		if command == "DATA" {
			fmt.Fprint(conn, "354 send content\r\n")
		} else {
			fmt.Fprint(conn, "250 ok\r\n")
		}
	}
	data, err := reader.ReadDotBytes()
	if err != nil {
		return nil
	}
	fmt.Fprint(conn, "250 accepted\r\n")
	return data
}

func TestOutgoingRejectsInvalidHeaders(t *testing.T) {
	to := []*mail.Address{{Address: "to@example.test"}}
	for _, id := range []string{"<parent@example.test>\r\nBcc: a@example.test", "<a@b> <c@d>", "invalid"} {
		if _, err := composeMessage("a@example.test", to, outgoing{InReplyTo: id}); err == nil {
			t.Fatal("invalid reply header accepted")
		}
	}
	if _, err := composeMessage("a@example.test", to, outgoing{Subject: "hello\r\nBcc: other@example.test"}); err == nil {
		t.Fatal("subject accepted")
	}
	if _, err := recipients("to@example.test\r\nBcc: other@example.test"); err == nil {
		t.Fatal("recipient accepted")
	}
	if _, _, err := (smtpSASL{bearer{"a@example.test", "token"}}).Start(&smtp.ServerInfo{}); err == nil {
		t.Fatal("plaintext OAuth accepted")
	}
	got := smtpSettings(account{Provider: "outlook", Email: "a@company.test"})
	if got.smtpHost != "smtp.office365.com" || !got.startTLS {
		t.Fatal(got)
	}
}

func TestAccountCredentialContextAndResponse(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	s := &service{deps: &platform.Dependencies{Config: platform.Config{"MAILBOX_ENCRYPTION_KEY": key}}}
	a := account{ID: "1", OwnerID: "user", Provider: "qq", Email: "example@qq.com"}
	const secret = "private app password"
	sealed, err := s.sealSecret(secret, a.secretContext())
	if err != nil {
		t.Fatal(err)
	}
	a.EncryptedSecret = sealed
	again, err := s.sealSecret(secret, a.secretContext())
	if err != nil || sealed == again {
		t.Fatal("nonce reused")
	}
	opened, err := s.openSecret(sealed, a.secretContext())
	if err != nil || opened != secret {
		t.Fatal("cannot read credential")
	}
	a.OwnerID = "another-user"
	if _, err := s.openSecret(sealed, a.secretContext()); err == nil {
		t.Fatal("credential moved between owners")
	}
	encoded, err := json.Marshal(a)
	if err != nil || strings.Contains(string(encoded), sealed) || strings.Contains(string(encoded), a.OwnerID) {
		t.Fatal("private fields exposed")
	}
	delete(s.deps.Config, "MAILBOX_ENCRYPTION_KEY")
	if _, err := s.sealSecret(secret, a.secretContext()); err == nil {
		t.Fatal("empty encryption key accepted")
	}
}
