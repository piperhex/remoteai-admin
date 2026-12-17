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
)

const callbackPath = "/api/mailbox/oauth/callback"

type oauthSettings struct {
	authorize, token, scopes   string
	clientID, secret, redirect string
}

func (v mailboxClients) provider(provider string) (oauthSettings, bool) {
	var options oauthSettings
	var pair clientPair
	switch provider {
	case "gmail":
		pair = v.Google
		options.authorize = "https://accounts.google.com/o/oauth2/v2/auth"
		options.token = "https://oauth2.googleapis.com/token"
		options.scopes = "https://mail.google.com/"
	case "outlook":
		pair = v.Microsoft
		options.authorize = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
		options.token = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
		options.scopes = "offline_access https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send"
	default:
		return options, false
	}
	options.clientID, options.secret, options.redirect = pair.ID, pair.Secret, v.Callback
	return options, pair.ID != "" && pair.Secret != "" && validCallback(v.Callback)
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
	Access    string       `json:"access_token"`
	Refresh   string       `json:"refresh_token"`
	ExpiresIn grantSeconds `json:"expires_in"`
}

type grantSeconds int64

// Expiry is only a cache hint. An absent or malformed hint must not reject a usable login.
func (s *grantSeconds) UnmarshalJSON(raw []byte) error {
	var number json.Number
	*s = 0
	if json.Unmarshal(raw, &number) == nil {
		if value, err := number.Int64(); err == nil {
			*s = grantSeconds(value)
		}
	}
	return nil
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
	opts, ok := s.activeOAuth(ctx, a.Provider)
	if !ok {
		return "", unavailable()
	}
	return s.tokens.access(ctx, opts.tokenKey(a, refresh), func(ctx context.Context) (oauthTokens, error) {
		tokens, err := opts.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
		if err == nil && tokens.Refresh != "" && tokens.Refresh != refresh {
			err = s.replaceSecret(ctx, a, refresh, tokens.Refresh)
		}
		return tokens, err
	})
}
