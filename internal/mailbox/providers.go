package mailbox

import (
	"context"
	"crypto/tls"
	"net"
	"net/mail"
	"strings"
	"time"
	"unicode"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

type providerSettings struct {
	imapHost string
	smtpHost string
	startTLS bool
	oauth    bool
	sendID   bool
}

var providers = map[string]providerSettings{
	"gmail":      {imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com", oauth: true},
	"outlook":    {imapHost: "outlook.office365.com", smtpHost: "smtp-mail.outlook.com", startTLS: true, oauth: true},
	"icloud":     {imapHost: "imap.mail.me.com", smtpHost: "smtp.mail.me.com", startTLS: true},
	"qq":         {imapHost: "imap.qq.com", smtpHost: "smtp.qq.com", sendID: true},
	"netease163": {imapHost: "imap.163.com", smtpHost: "smtp.163.com", sendID: true},
	"netease126": {imapHost: "imap.126.com", smtpHost: "smtp.126.com", sendID: true},
}

const operationTimeout = 35 * time.Second

type service struct {
	dateOrders dateOrderCache
	dateFacts  dateFacts
	deps       *platform.Dependencies
	dialIMAP   func(context.Context, string, string, bool) (net.Conn, func(), error)
}

func smtpSettings(a account) providerSettings {
	p := providers[a.Provider]
	if a.Provider != "outlook" {
		return p
	}
	_, domain, _ := strings.Cut(strings.ToLower(a.Email), "@")
	brand, _, _ := strings.Cut(domain, ".")
	switch brand {
	case "live", "msn", "hotmail", "outlook":
	default:
		p.smtpHost = "smtp.office365.com"
	}
	return p
}

func invalid() error     { return platform.NewError(400, "client.mail.invalid") }
func authFailed() error  { return platform.NewError(422, "client.mail.authFailed") }
func unavailable() error { return platform.NewError(503, "client.mail.unavailable") }
func notFound() error    { return platform.NewError(404, "client.mail.notFound") }
func changed() error     { return platform.NewError(409, "client.mail.changed") }
func sendFailed() error  { return platform.NewError(502, "client.mail.sendFailed") }

func cleanEmail(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) > 254 || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.ContainsAny(raw, " <>") {
		return "", invalid()
	}
	address, err := mail.ParseAddress(raw)
	if err != nil || address.Address != raw || address.Name != "" {
		return "", invalid()
	}
	return strings.ToLower(address.Address), nil
}

// Each connection has a total deadline. Closing the socket also interrupts protocol reads on cancellation.
func connect(ctx context.Context, host, port string, implicitTLS bool) (net.Conn, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		cancel()
		return nil, nil, unavailable()
	}
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		cancel()
		conn.Close()
		return nil, nil, unavailable()
	}
	raw := conn
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	closeConn := func() { stop(); raw.Close(); cancel() }
	if implicitTLS {
		secure := tls.Client(raw, mailTLS(host))
		if err := secure.HandshakeContext(ctx); err != nil {
			closeConn()
			return nil, nil, unavailable()
		}
		conn = secure
	}
	return conn, closeConn, nil
}

func mailTLS(host string) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}
