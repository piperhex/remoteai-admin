package mailbox

import (
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"net/mail"
	"net/url"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

const webPushSettingsID = "mailbox-web-push"

type webPushSettings struct {
	PrivateKey string `json:"privateKey"`
	Contact    string `json:"contact"`
}

func (v webPushSettings) publicKey() string {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(v.PrivateKey)
	if err != nil || v.Contact == "" {
		return ""
	}
	key, err := ecdh.P256().NewPrivateKey(raw)
	clear(raw)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
}

func validPushContact(contact string) bool {
	if !validField(contact) || strings.IndexFunc(contact, unicode.IsSpace) >= 0 {
		return false
	}
	if strings.HasPrefix(contact, "https://") {
		u, err := url.ParseRequestURI(contact)
		return err == nil && u.Hostname() != "" && u.User == nil
	}
	address, err := mail.ParseAddress(contact)
	return err == nil && address.Address == contact && address.Name == ""
}

func (s *service) readWebPush(ctx context.Context, db *gorm.DB) (webPushSettings, error) {
	var settings webPushSettings
	found, err := s.loadSettings(ctx, db, webPushSettingsID, &settings)
	if err != nil {
		return webPushSettings{}, err
	}
	if !found {
		settings.PrivateKey = s.deps.Config.Get("MAILBOX_VAPID_PRIVATE_KEY", "")
		settings.Contact = s.deps.Config.Get("MAILBOX_VAPID_CONTACT", "")
	}
	settings.Contact = strings.TrimPrefix(settings.Contact, "mailto:")
	return settings, nil
}

func (s *service) updateWebPushSettings(c *gin.Context) {
	var input webPushSettings
	if decodeSized(c, &input, 4096) != nil {
		platform.Respond(c, nil, inputError())
		return
	}
	input.PrivateKey = strings.TrimSpace(input.PrivateKey)
	input.Contact = strings.TrimPrefix(strings.TrimSpace(input.Contact), "mailto:")
	if len(input.PrivateKey) != base64.RawURLEncoding.EncodedLen(32) || input.publicKey() == "" || !validPushContact(input.Contact) {
		platform.Respond(c, nil, inputError())
		return
	}
	err := s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		return s.persistSettings(tx, webPushSettingsID, input, platform.User(c))
	})
	platform.Respond(c, gin.H{}, err)
}
