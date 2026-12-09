package mailbox

import (
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

const settingsID = "mailbox-oauth"
const maxOAuthField = 2048

type clientPair struct {
	ID     string `json:"clientId"`
	Secret string `json:"clientSecret"`
}

type mailboxClients struct {
	Google    clientPair `json:"google"`
	Microsoft clientPair `json:"microsoft"`
	Callback  string     `json:"callbackUrl"`
	Revision  string     `json:"revision"`
}

type clientStatus struct {
	ID        string `json:"clientId"`
	HasSecret bool   `json:"hasSecret"`
}

type settingsStatus struct {
	Google    clientStatus `json:"google"`
	Microsoft clientStatus `json:"microsoft"`
	Callback  string       `json:"callbackUrl"`
	Revision  string       `json:"revision"`
}

func (v mailboxClients) status() settingsStatus {
	return settingsStatus{clientStatus{v.Google.ID, v.Google.Secret != ""},
		clientStatus{v.Microsoft.ID, v.Microsoft.Secret != ""}, v.Callback, v.Revision}
}

func clientsFromEnvironment(config platform.Config) mailboxClients {
	get := func(key string) string { return strings.TrimSpace(config.Get("MAILBOX_"+key, "")) }
	return mailboxClients{
		Google:    clientPair{get("GMAIL_CLIENT_ID"), get("GMAIL_CLIENT_SECRET")},
		Microsoft: clientPair{get("OUTLOOK_CLIENT_ID"), get("OUTLOOK_CLIENT_SECRET")},
		Callback:  get("OAUTH_REDIRECT_URI"), Revision: "environment",
	}
}

func validCallback(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.User != nil || u.EscapedPath() != callbackPath ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(value, "#") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return false
		}
	}
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil {
		return addr.Zone() == ""
	}
	_, err = canonicalMailHost(u.Hostname())
	return err == nil || u.Hostname() == "localhost"
}

type pairUpdate struct {
	ID     *string `json:"clientId"`
	Secret string  `json:"clientSecret"`
}

type settingsUpdate struct {
	Google    pairUpdate `json:"google"`
	Microsoft pairUpdate `json:"microsoft"`
	Callback  *string    `json:"callbackUrl"`
	Revision  string     `json:"revision"`
}

func inputError() error {
	return platform.NewError(http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
}

func validField(v string) bool {
	return len(v) <= maxOAuthField && strings.IndexFunc(v, unicode.IsControl) == -1
}

func (p pairUpdate) apply(previous clientPair) (clientPair, error) {
	if p.ID == nil || !validField(*p.ID) || !validField(p.Secret) {
		return clientPair{}, inputError()
	}
	id, secret := strings.TrimSpace(*p.ID), strings.TrimSpace(p.Secret)
	if id == "" && secret == "" {
		return clientPair{}, nil
	}
	if id == previous.ID && secret == "" {
		secret = previous.Secret
	}
	if id == "" || secret == "" {
		return clientPair{}, inputError()
	}
	return clientPair{id, secret}, nil
}

func (u settingsUpdate) apply(current mailboxClients) (mailboxClients, error) {
	if u.Revision != current.Revision {
		return mailboxClients{}, platform.NewError(http.StatusConflict, http.StatusText(http.StatusConflict))
	}
	google, err := u.Google.apply(current.Google)
	if err != nil {
		return mailboxClients{}, err
	}
	microsoft, err := u.Microsoft.apply(current.Microsoft)
	if err != nil {
		return mailboxClients{}, err
	}
	if u.Callback == nil || !validField(*u.Callback) {
		return mailboxClients{}, inputError()
	}
	callback := strings.TrimSpace(*u.Callback)
	if (callback != "" || google.ID != "" || microsoft.ID != "") && !validCallback(callback) {
		return mailboxClients{}, inputError()
	}
	return mailboxClients{google, microsoft, callback, randomOpaque()}, nil
}
