package mailbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

type providerSettings struct {
	imapHost      string
	smtpHost      string
	startTLS      bool
	defaultMethod authMethod
	sendID        bool
}

var providers = map[string]providerSettings{
	"gmail":      {imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com", defaultMethod: oauth},
	"outlook":    {imapHost: "outlook.office365.com", smtpHost: "smtp-mail.outlook.com", startTLS: true, defaultMethod: oauth},
	"icloud":     {imapHost: "imap.mail.me.com", smtpHost: "smtp.mail.me.com", startTLS: true, defaultMethod: appPassword},
	"qq":         {imapHost: "imap.qq.com", smtpHost: "smtp.qq.com", sendID: true, defaultMethod: appPassword},
	"netease163": {imapHost: "imap.163.com", smtpHost: "smtp.163.com", sendID: true, defaultMethod: appPassword},
	"netease126": {imapHost: "imap.126.com", smtpHost: "smtp.126.com", sendID: true, defaultMethod: appPassword},
}

const operationTimeout = 35 * time.Second
const transferTimeout = 2 * time.Minute

type service struct {
	tokens     accessTokens
	sessions   imapPool
	dateOrders dateOrderCache
	dateFacts  dateFacts
	deps       *platform.Dependencies
	dialMail   func(context.Context, mailEndpoint) (net.Conn, func(), error)
	mailRoots  *x509.CertPool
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

func accountEmail(provider, raw string) (string, error) {
	normalized, err := cleanEmail(raw)
	if err != nil || provider != "other" {
		return normalized, err
	}
	// A custom IMAP server may treat the local part of the login name as case-sensitive.
	address := strings.TrimSpace(raw)
	domain := strings.LastIndexByte(address, '@')
	return address[:domain] + strings.ToLower(address[domain:]), nil
}

// Each connection has a total deadline. Closing the socket also interrupts protocol reads on cancellation.
func connect(ctx context.Context, endpoint mailEndpoint) (net.Conn, func(), error) {
	timeout := operationTimeout
	if _, ok := ctx.Deadline(); ok {
		timeout = transferTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	var dialer net.Dialer
	var conn net.Conn
	var err error
	if endpoint.publicOnly {
		conn, err = dialPublicMail(ctx, endpoint, net.DefaultResolver.LookupNetIP, dialer.DialContext)
	} else {
		addr := net.JoinHostPort(endpoint.host, strconv.Itoa(endpoint.port))
		conn, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			err = unavailable()
		}
	}
	if err != nil {
		cancel()
		return nil, nil, err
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
	if endpoint.implicitTLS() {
		secure := tls.Client(raw, mailTLS(endpoint.host, nil))
		if err := secure.HandshakeContext(ctx); err != nil {
			closeConn()
			return nil, nil, unavailable()
		}
		conn = secure
	}
	return conn, closeConn, nil
}

func mailTLS(host string, roots *x509.CertPool) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: roots}
}
