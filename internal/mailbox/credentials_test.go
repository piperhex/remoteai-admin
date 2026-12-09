package mailbox

import (
	"encoding/json"
	"net/http/httptest"
	"net/smtp"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestProviderMethodsAndLegacyVisibility(t *testing.T) {
	config := testOAuthConfig()
	s := &service{deps: &platform.Dependencies{Config: config}}
	read := func() (map[string][]authMethod, []string) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/api/mailbox/providers", nil)
		s.listProviders(c)
		var result struct {
			Methods   map[string][]authMethod
			Providers []string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Methods, result.Providers
	}
	methods, legacy := read()
	if !slices.Equal(methods["other"], []authMethod{appPassword}) || slices.Contains(legacy, "other") {
		t.Fatal("custom servers must only be advertised to method-aware clients")
	}
	if !slices.Equal(methods["gmail"], []authMethod{oauth, appPassword}) || !slices.Contains(legacy, "gmail") {
		t.Fatal("configured Google sign-in must be the first method")
	}
	delete(config, "MAILBOX_GMAIL_CLIENT_ID")
	config["MAILBOX_OUTLOOK_CLIENT_ID"], config["MAILBOX_OUTLOOK_CLIENT_SECRET"] = "test", "test"
	methods, legacy = read()
	if !slices.Equal(methods["gmail"], []authMethod{appPassword}) || slices.Contains(legacy, "gmail") ||
		!slices.Equal(methods["qq"], []authMethod{appPassword}) || !slices.Equal(methods["outlook"], []authMethod{oauth}) {
		t.Fatal("incorrect sign-in methods", methods, legacy)
	}
	delete(config, "MAILBOX_ENCRYPTION_KEY")
	methods, legacy = read()
	if len(methods) != 0 || len(legacy) != 0 {
		t.Fatal("sign-in was advertised without an encryption key")
	}
}

func TestAppPasswordValidation(t *testing.T) {
	const grouped = "abcd efgh ijkl mnop"
	for _, tc := range []struct {
		provider, code string
		method         authMethod
		want           string
	}{
		{"gmail", grouped, appPassword, "abcdefghijklmnop"},
		{"gmail", "abcd\u00a0efgh\u202fijkl mnop", appPassword, "abcdefghijklmnop"},
		{"gmail", grouped, "", ""}, {"gmail", grouped, oauth, ""}, {"outlook", grouped, appPassword, ""},
		{"gmail", "short", appPassword, ""}, {"gmail", "abcd\tefghijklmnop", appPassword, ""},
		{"gmail", "abcdefghijklmn<>", appPassword, ""}, {"custom", grouped, appPassword, ""},
		{"icloud", " abcd-efgh-ijkl-mnop ", "", "abcd-efgh-ijkl-mnop"}, {"qq", "q9S5", "", "q9S5"},
	} {
		input := credentials{Provider: tc.provider, AuthMethod: tc.method, AuthorizationCode: tc.code}
		got, err := input.password()
		if tc.want == "" && err == nil || tc.want != "" && (err != nil || got != (mailCredential{method: appPassword, secret: tc.want})) {
			t.Errorf("unexpected credential validation result for provider %q, method %q", tc.provider, tc.method)
		}
	}
}

func TestGmailCredentialMethodBinding(t *testing.T) {
	s := &service{deps: &platform.Dependencies{Config: testOAuthConfig()}}
	a := account{OwnerID: "test-owner", ID: "account-id", Provider: "gmail", Email: "user@example.com"}
	for _, method := range []authMethod{oauth, appPassword} {
		want := mailCredential{method: method, secret: "test-secret"}
		sealed, err := s.sealCredential(a, want)
		if err != nil {
			t.Fatal(err)
		}
		a.EncryptedSecret = sealed
		if got, err := s.openCredential(a); err != nil || got != want {
			t.Fatal("incorrect method after reopening")
		}
		if method == appPassword {
			a.EncryptedSecret = strings.TrimPrefix(sealed, loginEnvelopeTag)
		} else {
			a.EncryptedSecret = loginEnvelopeTag + sealed
		}
		if _, err := s.openCredential(a); err == nil {
			t.Fatal("credential accepted after changing its method")
		}
	}
}

func TestGmailSMTPAuthentication(t *testing.T) {
	a := account{Provider: "gmail", Email: "sender@example.test"}
	endpoint := &smtp.ServerInfo{Name: "smtp.gmail.com", TLS: true}
	for _, pair := range []struct {
		method        authMethod
		want, payload string
	}{
		{appPassword, "PLAIN", "\x00" + a.Email + "\x00abcdefghijklmnop"},
		{oauth, "XOAUTH2", "user=" + a.Email + "\x01auth=Bearer abcdefghijklmnop\x01\x01"},
	} {
		c := mailCredential{method: pair.method, secret: "abcdefghijklmnop"}
		auth := smtpAuth(endpoint.Name, a.Email, c, "LOGIN PLAIN XOAUTH2")
		method, payload, err := auth.Start(endpoint)
		if err != nil || method != pair.want || string(payload) != pair.payload {
			t.Fatal("wrong SMTP authentication mechanism or payload", method)
		}
		if _, _, err := auth.Start(&smtp.ServerInfo{Name: endpoint.Name}); err == nil {
			t.Fatal("SMTP credential allowed on a non-TLS connection")
		}
	}
}
