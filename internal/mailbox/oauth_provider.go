package mailbox

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

const callbackPath = "/api/mailbox/oauth/callback"

type oauthSettings struct {
	authorize, token, scopes   string
	clientID, secret, redirect string
}

func oauthConfig(config platform.Config, provider string) (oauthSettings, bool) {
	var options oauthSettings
	switch provider {
	case "gmail":
		options.authorize = "https://accounts.google.com/o/oauth2/v2/auth"
		options.token = "https://oauth2.googleapis.com/token"
		options.scopes = "https://mail.google.com/"
	case "outlook":
		options.authorize = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
		options.token = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
		options.scopes = "offline_access https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send"
	default:
		return options, false
	}
	prefix := "MAILBOX_" + strings.ToUpper(provider)
	options.clientID = strings.TrimSpace(config.Get(prefix+"_CLIENT_ID", ""))
	options.secret = strings.TrimSpace(config.Get(prefix+"_CLIENT_SECRET", ""))
	options.redirect = strings.TrimSpace(config.Get("MAILBOX_OAUTH_REDIRECT_URI", ""))
	redirect, err := url.Parse(options.redirect)
	valid := err == nil && redirect.Scheme == "https" && redirect.Hostname() != "" && redirect.User == nil &&
		redirect.Path == callbackPath && redirect.RawQuery == "" && redirect.Fragment == ""
	return options, valid && options.clientID != "" && options.secret != ""
}

func (opts oauthSettings) consentURL(flow oauthFlow, state string) string {
	digest := sha256.Sum256([]byte(flow.Verifier))
	query := url.Values{
		"client_id": {opts.clientID}, "redirect_uri": {opts.redirect}, "response_type": {"code"},
		"scope": {opts.scopes}, "state": {state}, "login_hint": {flow.Email},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])},
	}
	if flow.Provider == "gmail" {
		query.Set("access_type", "offline")
		query.Set("prompt", "consent")
	}
	return opts.authorize + "?" + query.Encode()
}

type oauthTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

var tokenHTTP = http.Client{
	Timeout: 12 * time.Second,
	// A redirect must never replay an authorization code or secret to another host.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (opts oauthSettings) exchange(ctx context.Context, form url.Values) (oauthTokens, error) {
	form.Set("client_id", opts.clientID)
	form.Set("client_secret", opts.secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, opts.token, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthTokens{}, unavailable()
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := tokenHTTP.Do(req)
	if err != nil {
		return oauthTokens{}, unavailable()
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
		return oauthTokens{}, unavailable()
	}
	if response.StatusCode != http.StatusOK {
		return oauthTokens{}, authFailed()
	}
	var tokens oauthTokens
	if err := json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&tokens); err != nil || tokens.Access == "" {
		return oauthTokens{}, authFailed()
	}
	return tokens, nil
}

func (s *service) oauthAccessToken(ctx context.Context, a account, refresh string) (string, error) {
	opts, ok := oauthConfig(s.deps.Config, a.Provider)
	if !ok {
		return "", unavailable()
	}
	tokens, err := opts.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if err != nil {
		return "", err
	}
	if tokens.Refresh != "" && tokens.Refresh != refresh {
		if err := s.replaceSecret(ctx, a, refresh, tokens.Refresh); err != nil {
			return "", err
		}
	}
	return tokens.Access, nil
}
