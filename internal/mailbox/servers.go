package mailbox

import (
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

const (
	imapTLS     = 993
	imapUpgrade = 143
	smtpTLS     = 465
	smtpUpgrade = 587
)

type mailServers struct {
	IMAPHost string `json:"imapHost"`
	IMAPPort int    `json:"imapPort"`
	SMTPHost string `json:"smtpHost"`
	SMTPPort int    `json:"smtpPort"`
}

type mailEndpoint struct {
	host       string
	port       int
	publicOnly bool
}

func (e mailEndpoint) implicitTLS() bool { return e.port == imapTLS || e.port == smtpTLS }

func (c mailCredential) orderScope(accountID string) string {
	if c.servers == nil {
		return accountID
	}
	// Reconnecting to a different server can reuse the previous folder's IMAP UIDVALIDITY.
	return accountID + "/" + c.servers.IMAPHost + ":" + strconv.Itoa(c.servers.IMAPPort)
}

var hostLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func canonicalMailHost(raw string) (string, error) {
	host, err := idna.Lookup.ToASCII(strings.TrimSpace(raw))
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if err != nil || len(host) > 253 || !strings.Contains(host, ".") {
		return "", invalid()
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !hostLabel.MatchString(label) {
			return "", invalid()
		}
	}
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return "", invalid()
	}
	return host, nil
}

func (settings *mailServers) validateFor(provider string) error {
	if provider != "other" {
		if settings != nil {
			return invalid()
		}
		return nil
	}
	if settings == nil || (settings.IMAPPort != imapTLS && settings.IMAPPort != imapUpgrade) ||
		(settings.SMTPPort != smtpTLS && settings.SMTPPort != smtpUpgrade) {
		return invalid()
	}
	imapHost, err := canonicalMailHost(settings.IMAPHost)
	if err != nil {
		return err
	}
	smtpHost, err := canonicalMailHost(settings.SMTPHost)
	if err != nil {
		return err
	}
	settings.IMAPHost, settings.SMTPHost = imapHost, smtpHost
	return nil
}

func mailEndpoints(a account, credential mailCredential) (mailEndpoint, mailEndpoint, error) {
	if a.Provider == "other" && credential.servers != nil {
		s := credential.servers
		if err := s.validateFor(a.Provider); err != nil {
			return mailEndpoint{}, mailEndpoint{}, err
		}
		return mailEndpoint{s.IMAPHost, s.IMAPPort, true}, mailEndpoint{s.SMTPHost, s.SMTPPort, true}, nil
	}
	p := smtpSettings(a)
	if p.imapHost == "" || p.smtpHost == "" || credential.servers != nil {
		return mailEndpoint{}, mailEndpoint{}, invalid()
	}
	port := smtpTLS
	if p.startTLS {
		port = smtpUpgrade
	}
	return mailEndpoint{p.imapHost, imapTLS, false}, mailEndpoint{p.smtpHost, port, false}, nil
}
