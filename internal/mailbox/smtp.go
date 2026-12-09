package mailbox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"net/smtp"
	"slices"
	"strings"
	"time"
	"unicode"

	messageMail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-sasl"
	"github.com/google/uuid"
)

type outgoing struct {
	To        string `json:"to"`
	Subject   string `json:"subject"`
	Body      string `json:"body"`
	InReplyTo string `json:"inReplyTo,omitempty"`
}

func validMessageID(value string) bool {
	// Leave room for the field name under the RFC 5322 line-length limit.
	if value == "" || len(value) > 980 || strings.IndexFunc(value, func(r rune) bool { return r <= 32 || r >= 127 }) >= 0 {
		return false
	}
	var header messageMail.Header
	header.Set("Message-ID", value)
	id, err := header.MessageID()
	return err == nil && value == "<"+id+">"
}

type smtpSASL struct {
	sasl.Client
}

func (s smtpSASL) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, authFailed()
	}
	return s.Client.Start()
}
func (s smtpSASL) Next(challenge []byte, more bool) ([]byte, error) {
	if more {
		return s.Client.Next(challenge)
	}
	return nil, nil
}

func recipients(raw string) ([]*mail.Address, error) {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 || len(raw) > 4096 {
		return nil, invalid()
	}
	list, err := mail.ParseAddressList(raw)
	if err != nil || len(list) == 0 || len(list) > 50 {
		return nil, invalid()
	}
	for _, a := range list {
		if _, err := cleanEmail(a.Address); err != nil {
			return nil, err
		}
	}
	return list, nil
}

func composeMessage(from string, recipients []*mail.Address, message outgoing) ([]byte, error) {
	if strings.IndexFunc(message.Subject, unicode.IsControl) >= 0 || len(message.Subject) > 512 ||
		len(message.Body) > maxBodyBytes {
		return nil, invalid()
	}
	addresses := make([]string, len(recipients))
	for i, v := range recipients {
		addresses[i] = v.String()
	}
	_, domain, _ := strings.Cut(from, "@")
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: <%s>\r\nTo: %s\r\nSubject: %s\r\n", from, strings.Join(addresses, ",\r\n "),
		mime.QEncoding.Encode("UTF-8", message.Subject))
	fmt.Fprintf(&buf, "Date: %s\r\nMessage-ID: <%s@%s>\r\n", time.Now().Format(time.RFC1123Z), uuid.NewString(), domain)
	if message.InReplyTo != "" {
		if !validMessageID(message.InReplyTo) {
			return nil, invalid()
		}
		fmt.Fprintf(&buf, "In-Reply-To: %s\r\nReferences: %s\r\n", message.InReplyTo, message.InReplyTo)
	}
	buf.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
	w := quotedprintable.NewWriter(&buf)
	if _, err := io.WriteString(w, message.Body); err != nil {
		return nil, invalid()
	}
	if err := w.Close(); err != nil {
		return nil, invalid()
	}
	return buf.Bytes(), nil
}

func openSMTP(ctx context.Context, a account, secret string) (*smtp.Client, func(), error) {
	p := smtpSettings(a)
	if p.smtpHost == "" {
		return nil, nil, invalid()
	}
	port := "465"
	if p.startTLS {
		port = "587"
	}
	conn, closeConn, err := connect(ctx, p.smtpHost, port, !p.startTLS)
	if err != nil {
		return nil, nil, err
	}
	c, err := smtp.NewClient(conn, p.smtpHost)
	if err != nil {
		closeConn()
		return nil, nil, unavailable()
	}
	if p.startTLS {
		if err = c.StartTLS(mailTLS(p.smtpHost)); err != nil {
			closeConn()
			return nil, nil, unavailable()
		}
	}
	_, mechanisms := c.Extension("AUTH")
	methods := strings.Fields(strings.ToUpper(mechanisms))
	var auth smtp.Auth = smtp.PlainAuth("", a.Email, secret, p.smtpHost)
	if p.oauth {
		auth = smtpSASL{bearer{a.Email, secret}}
	} else if !slices.Contains(methods, "PLAIN") && slices.Contains(methods, "LOGIN") {
		auth = smtpSASL{sasl.NewLoginClient(a.Email, secret)}
	}
	if err = c.Auth(auth); err != nil {
		closeConn()
		return nil, nil, authFailed()
	}
	return c, closeConn, nil
}

func sendMessage(ctx context.Context, a account, secret string, message outgoing) error {
	to, err := recipients(message.To)
	if err != nil {
		return err
	}
	data, err := composeMessage(a.Email, to, message)
	if err != nil {
		return err
	}
	c, closeConn, err := openSMTP(ctx, a, secret)
	if err != nil {
		return err
	}
	defer closeConn()
	return submit(c, a.Email, to, data)
}

func submit(c *smtp.Client, from string, to []*mail.Address, data []byte) error {
	if c.Mail(from) != nil {
		return sendFailed()
	}
	for _, a := range to {
		if c.Rcpt(a.Address) != nil {
			return sendFailed()
		}
	}
	w, err := c.Data()
	if err != nil {
		return sendFailed()
	}
	// Only closing DATA obtains the delivery response. Do not retry if it is lost.
	if _, err = w.Write(data); err != nil {
		return sendFailed()
	}
	if err = w.Close(); err != nil {
		return sendFailed()
	}
	return nil
}
