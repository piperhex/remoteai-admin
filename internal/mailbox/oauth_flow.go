package mailbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
)

const consentLifetime = 10 * time.Minute

type oauthFlow struct {
	ID, Owner, Provider, Email, Verifier, Authorization string
}

func randomOpaque() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// The browser-only proof prevents a forwarded authorization URL from linking a victim's mailbox.
func confirmationCode() string {
	var b [8]byte
	rand.Read(b[:])
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])
}

func invalidProof() error { return platform.NewError(422, "client.mail.expiredCode") }

func consentKey(stage string, parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "mailbox:oauth:" + stage + ":" + hex.EncodeToString(digest[:])
}

func (s *service) saveFlow(ctx context.Context, key string, value oauthFlow) error {
	plain, err := json.Marshal(value)
	if err != nil {
		return unavailable()
	}
	encoded, err := s.sealSecret(string(plain), []byte(key))
	clear(plain)
	if err != nil {
		return err
	}
	ok, err := s.deps.Redis.SetNX(ctx, key, encoded, consentLifetime).Result()
	if err != nil || !ok {
		return unavailable()
	}
	return nil
}

var consumeConsent = redis.NewScript(`local v = redis.call('GET', KEYS[1])
if v then redis.call('DEL', KEYS[1]) end
return v`)

func (s *service) takeFlow(ctx context.Context, key string) (oauthFlow, error) {
	var flow oauthFlow
	value, err := consumeConsent.Run(ctx, s.deps.Redis, []string{key}).Text()
	if errors.Is(err, redis.Nil) {
		return flow, invalidProof()
	}
	if err != nil {
		return flow, unavailable()
	}
	plain, err := s.openSecret(value, []byte(key))
	if err != nil {
		return flow, err
	}
	if err := json.Unmarshal([]byte(plain), &flow); err != nil {
		return oauthFlow{}, invalidProof()
	}
	return flow, nil
}

func (s *service) completeFlow(ctx context.Context, flow oauthFlow) (account, error) {
	opts, ok := s.activeOAuth(ctx, flow.Provider)
	if !ok {
		return account{}, unavailable()
	}
	tokens, err := opts.exchange(ctx, url.Values{
		"grant_type": {"authorization_code"}, "code": {flow.Authorization},
		"code_verifier": {flow.Verifier}, "redirect_uri": {opts.redirect},
	})
	if err != nil {
		return account{}, err
	}
	if tokens.Refresh == "" {
		return account{}, platform.NewError(422, "client.mail.oauthFailed")
	}
	a := account{OwnerID: flow.Owner, Provider: flow.Provider, Email: flow.Email}
	if err := s.verifyIMAP(ctx, a, mailCredential{method: oauth, secret: tokens.Access}); err != nil {
		return account{}, err
	}
	return s.saveAccount(ctx, a, mailCredential{method: oauth, secret: tokens.Refresh})
}
