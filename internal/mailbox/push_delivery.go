package mailbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"gorm.io/gorm"
)

var pushHTTP = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var errDeviceGone = errors.New("mail push device expired")

type pushTarget struct {
	Kind    string `json:"kind"`
	Account string `json:"account"`
	Mailbox string `json:"mailbox"`
	ID      string `json:"id"`
}
type pushNotice struct {
	Title string     `json:"title"`
	Body  string     `json:"body"`
	Data  pushTarget `json:"data"`
}

func (s *service) sendPush(ctx context.Context, db *gorm.DB, d pushDestination, n pushNotice) error {
	if d.Web == nil {
		return s.sendExpo(ctx, d.Token, n)
	}
	settings, err := s.readWebPush(ctx, db)
	publicKey := settings.publicKey()
	if err != nil || !validPushEndpoint(d.Web.Endpoint) || publicKey == "" {
		return unavailable()
	}
	payload, err := json.Marshal(n)
	if err != nil {
		return err
	}
	options := webpush.Options{HTTPClient: pushHTTP, TTL: 3600, Urgency: webpush.UrgencyHigh,
		Topic: pushID(n.Data.Mailbox + ":" + n.Data.ID)[:32], VAPIDPublicKey: publicKey,
		VAPIDPrivateKey: settings.PrivateKey, Subscriber: settings.Contact}
	res, err := webpush.SendNotificationWithContext(ctx, payload, d.Web, &options)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == 410 || res.StatusCode == 404 {
		return errDeviceGone
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return unavailable()
	}
	return nil
}

func (s *service) sendExpo(ctx context.Context, token string, n pushNotice) error {
	if !s.expoEnabled() || !expoToken.MatchString(token) {
		return unavailable()
	}
	payload, err := json.Marshal(struct {
		pushNotice
		To    string `json:"to"`
		Sound string `json:"sound"`
		TTL   int    `json:"ttl"`
	}{n, token, "default", 3600})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://exp.host/--/api/v2/push/send", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := s.deps.Config.Get("EXPO_PUSH_ACCESS_TOKEN", ""); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := pushHTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var ticket struct {
		Data struct {
			Status, ID string
			Details    struct{ Error string }
		}
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 16384)).Decode(&ticket) != nil {
		return unavailable()
	}
	if ticket.Data.Details.Error == "DeviceNotRegistered" {
		return errDeviceGone
	}
	if ticket.Data.Status != "ok" || ticket.Data.ID == "" {
		return unavailable()
	}
	return nil
}
func makeNotice(box account, binding string, m arrival) pushNotice {
	title := m.From
	if title == "" {
		title = box.Email
	}
	return pushNotice{title, strings.TrimSpace(m.Subject + "\n" + m.Preview), pushTarget{"mail-arrival", binding, box.ID, m.ID}}
}
