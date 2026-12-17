package mailbox

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"mime"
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
	To          string              `json:"to"`
	Subject     string              `json:"subject"`
	Body        string              `json:"body"`
	HTML        string              `json:"html,omitempty"`
	InReplyTo   string              `json:"inReplyTo,omitempty"`
	Attachments outgoingAttachments `json:"attachments,omitempty"`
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
		len(message.Body) > maxBodyBytes || len(message.HTML) > maxBodyBytes {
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
	writeBody := writeMailBody
	if len(message.Attachments) != 0 {
		writeBody = writeAttachedBody
	}
	if err := writeBody(&buf, message); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *service) openSMTP(ctx context.Context, a account, credential mailCredential) (*smtp.Client, func(), error) {
	_, endpoint, err := mailEndpoints(a, credential)
	if err != nil {
		return nil, nil, err
	}
	conn, closeConn, err := s.dialMail(ctx, endpoint)
	if err != nil {
		return nil, nil, err
	}
	c, err := smtp.NewClient(conn, endpoint.host)
	if err != nil {
		closeConn()
		return nil, nil, unavailable()
	}
	if !endpoint.implicitTLS() {
		if err = c.StartTLS(mailTLS(endpoint.host, s.mailRoots)); err != nil {
			closeConn()
			return nil, nil, unavailable()
		}
	}
	_, mechanisms := c.Extension("AUTH")
	if err = c.Auth(smtpAuth(endpoint.host, a.Email, credential, mechanisms)); err != nil {
		closeConn()
		if credential.method == oauth && a.ID != "" && ctx.Err() == nil {
			s.retireMailbox(a)
		}
		return nil, nil, authFailed()
	}
	return c, closeConn, nil
}

func smtpAuth(host, email string, credential mailCredential, mechanisms string) smtp.Auth {
	if credential.method == oauth {
		return smtpSASL{bearer{email, credential.secret}}
	}
	methods := strings.Fields(strings.ToUpper(mechanisms))
	if !slices.Contains(methods, "PLAIN") && slices.Contains(methods, "LOGIN") {
		return smtpSASL{sasl.NewLoginClient(email, credential.secret)}
	}
	return smtp.PlainAuth("", email, credential.secret, host)
}

func (s *service) sendMessage(ctx context.Context, a account, credential mailCredential, message outgoing) error {
	to, err := recipients(message.To)
	if err != nil {
		return err
	}
	data, err := composeMessage(a.Email, to, message)
	if err != nil {
		return err
	}
	c, closeConn, err := s.openSMTP(ctx, a, credential)
	if err != nil {
		return err
	}
	defer closeConn()
	if err := submit(c, a.Email, to, data); err != nil {
		return err
	}
	// SMTP already accepted the message. A disconnected client or history failure must not cause a resend.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.rememberRecipients(saveCtx, a.OwnerID, to); err != nil {
		slog.Warn("could not save sent mailbox recipients")
	}
	return nil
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
