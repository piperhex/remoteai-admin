package mailbox

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

type testPushTransport func(*http.Request) (*http.Response, error)

func (f testPushTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testWebDestination(t *testing.T) pushDestination {
	t.Helper()
	receiver, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sub := &webpush.Subscription{Endpoint: "https://web.push.apple.com/example",
		Keys: webpush.Keys{Auth: base64.RawURLEncoding.EncodeToString(make([]byte, 16)), P256dh: base64.RawURLEncoding.EncodeToString(receiver.PublicKey().Bytes())}}
	return pushDestination{Web: sub}
}

func TestWebMailUsesEncryptedPushWithTopicAndExpiresGoneDevices(t *testing.T) {
	private, public, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	s := service{deps: &platform.Dependencies{Config: platform.Config{
		"MAILBOX_VAPID_PRIVATE_KEY": private, "MAILBOX_VAPID_CONTACT": "push@example.test",
	}}}
	settings, err := s.readWebPush(t.Context(), nil)
	if err != nil || public != settings.publicKey() {
		t.Fatal("incorrect VAPID public key")
	}
	destination := testWebDestination(t)
	if s.destinationID(t.Context(), destination) == "" {
		t.Fatal("valid subscription rejected")
	}
	previous := pushHTTP
	defer func() { pushHTTP = previous }()
	pushHTTP = &http.Client{Transport: testPushTransport(func(r *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(r.Body)
		if err != nil || len(data) < 100 || bytes.Contains(data, []byte("Private agenda")) || r.Header.Get("Content-Encoding") != "aes128gcm" ||
			len(r.Header.Get("Topic")) != 32 || !strings.HasPrefix(r.Header.Get("Authorization"), "vapid ") {
			t.Fatal("invalid encrypted request", err)
		}
		return &http.Response{StatusCode: http.StatusGone, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	n := makeNotice(account{ID: "mailbox"}, "account", arrival{ID: "1.2", Subject: "Private agenda"})
	if err := s.sendPush(t.Context(), nil, destination, n); err != errDeviceGone {
		t.Fatal(err)
	}
}
