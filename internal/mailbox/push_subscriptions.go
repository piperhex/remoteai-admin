package mailbox

import (
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

type pushDestination struct {
	Token string                `json:"token,omitempty"`
	Web   *webpush.Subscription `json:"web,omitempty"`
}
type registerPush struct {
	Binding string `json:"binding"`
	pushDestination
}
type pushSubscription struct {
	ID                            string `gorm:"primaryKey"`
	OwnerID, Binding, Destination string
	ExpiresAt                     time.Time
}

func (pushSubscription) TableName() string { return "mailbox_push_subscriptions" }

var expoToken = regexp.MustCompile(`^(Expo|Exponent)PushToken\[[A-Za-z0-9_-]{10,200}\]$`)
var pushBinding = regexp.MustCompile(`^[a-f0-9]{64}$`)

func pushID(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func validPushEndpoint(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" || u.Path == "" || len(value) > 2048 {
		return false
	}
	host := u.Hostname()
	return host == "fcm.googleapis.com" || host == "updates.push.services.mozilla.com" ||
		strings.HasSuffix(host, ".push.services.mozilla.com") || host == "web.push.apple.com" ||
		strings.HasSuffix(host, ".push.apple.com") || strings.HasSuffix(host, ".notify.windows.com")
}
func (s *service) expoEnabled() bool {
	return s.deps.Config.Get("MAILBOX_EXPO_PUSH_ENABLED", s.deps.Config.Get("CHAT_PUSH_ENABLED", "false")) == "true"
}
func (s *service) webKey() string {
	raw, err := base64.RawURLEncoding.DecodeString(s.deps.Config.Get("MAILBOX_VAPID_PRIVATE_KEY", ""))
	if err != nil || s.deps.Config.Get("MAILBOX_VAPID_CONTACT", "") == "" {
		return ""
	}
	k, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())
}
func (s *service) destinationID(d pushDestination) string {
	if d.Web == nil && s.expoEnabled() && expoToken.MatchString(d.Token) {
		return pushID(d.Token)
	}
	if d.Token != "" || d.Web == nil || s.webKey() == "" || !validPushEndpoint(d.Web.Endpoint) {
		return ""
	}
	auth, e := base64.RawURLEncoding.DecodeString(d.Web.Keys.Auth)
	pub, err := base64.RawURLEncoding.DecodeString(d.Web.Keys.P256dh)
	if e != nil || err != nil || len(auth) != 16 {
		return ""
	}
	if _, err = ecdh.P256().NewPublicKey(pub); err != nil {
		return ""
	}
	return pushID(d.Web.Endpoint)
}
func (s *service) pushSettings(c *gin.Context) {
	platform.Respond(c, gin.H{"expo": s.expoEnabled(), "webKey": s.webKey()}, nil)
}
func (s *service) subscribePush(c *gin.Context) {
	var input registerPush
	if decodeSized(c, &input, 4096) != nil || !pushBinding.MatchString(input.Binding) {
		platform.Respond(c, nil, invalid())
		return
	}
	id := s.destinationID(input.pushDestination)
	if id == "" {
		platform.Respond(c, nil, invalid())
		return
	}
	owner := platform.User(c).ID
	data, _ := json.Marshal(input.pushDestination)
	encrypted, err := s.sealSecret(string(data), []byte(owner+":"+id))
	if err != nil {
		platform.Respond(c, nil, err)
		return
	}
	row := pushSubscription{id, owner, input.Binding, encrypted, time.Now().UTC().Add(30 * 24 * time.Hour)}
	err = s.deps.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(6251,hashtext(?))", id).Error; err != nil {
			return err
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(6252,hashtext(?))", owner).Error; err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&pushSubscription{}).Where("owner_id=? AND id<>? AND expires_at>now()", owner, id).Count(&count).Error; err != nil {
			return err
		}
		if count >= 16 {
			return platform.NewError(429, "client.mail.unavailable")
		}
		// A device changing accounts must also discard the old account's cursors.
		if err := tx.Where("id=? AND (owner_id<>? OR binding<>? OR expires_at<=now())", id, owner, input.Binding).Delete(&pushSubscription{}).Error; err != nil {
			return err
		}
		return tx.Save(&row).Error
	})
	platform.Respond(c, gin.H{"id": id}, err)
}
func (s *service) unsubscribePush(c *gin.Context) {
	var input struct {
		ID      string `json:"id"`
		Binding string `json:"binding"`
	}
	if decodeSized(c, &input, 512) != nil || !pushBinding.MatchString(input.ID) || !pushBinding.MatchString(input.Binding) {
		platform.Respond(c, nil, invalid())
		return
	}
	err := s.deps.DB.WithContext(c.Request.Context()).Where("id=? AND owner_id=? AND binding=?", input.ID, platform.User(c).ID, input.Binding).Delete(&pushSubscription{}).Error
	platform.Respond(c, gin.H{}, err)
}
