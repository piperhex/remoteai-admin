//go:build integration

package mailbox

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/redis/go-redis/v9"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func localTokenExchange(t *testing.T, challenge string) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("grant_type") {
		case "authorization_code":
			hash := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(hash[:]) != challenge || r.FormValue("code") != "provider-code" {
				http.Error(w, "invalid fixture proof", 400)
				return
			}
			fmt.Fprint(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh"}`)
		case "refresh_token":
			if r.FormValue("refresh_token") != "fixture-refresh" {
				http.Error(w, "invalid fixture token", 400)
				return
			}
			fmt.Fprint(w, `{"access_token":"next-access","refresh_token":"next-refresh"}`)
		default:
			http.Error(w, "unexpected fixture operation", 400)
		}
	}))
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	old := tokenHTTP.Transport
	t.Cleanup(func() { tokenHTTP.Transport = old })
	tokenHTTP.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "oauth2.googleapis.com" {
			return nil, fmt.Errorf("unexpected test destination")
		}
		copy := r.Clone(r.Context())
		copy.URL.Host = target.Host
		copy.Host = target.Host
		return server.Client().Transport.RoundTrip(copy)
	})
}

func localGmailIMAP(t *testing.T, s *service, serve func(net.Conn)) {
	t.Helper()
	fixture := httptest.NewTLSServer(nil)
	t.Cleanup(fixture.Close)
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	s.dialMail = func(ctx context.Context, endpoint mailEndpoint) (net.Conn, func(), error) {
		if endpoint != (mailEndpoint{"imap.gmail.com", imapTLS, false}) {
			return nil, nil, fmt.Errorf("unexpected mail destination")
		}
		local, peer := net.Pipe()
		local.SetDeadline(time.Now().Add(time.Second * 5))
		tlsPeer := tls.Server(peer, fixture.TLS)
		go func() { defer peer.Close(); serve(tlsPeer) }()
		client := tls.Client(local, &tls.Config{RootCAs: roots, ServerName: "example.com", MinVersion: tls.VersionTLS12})
		if err := client.HandshakeContext(ctx); err != nil {
			local.Close()
			return nil, nil, err
		}
		return client, func() { local.Close() }, nil
	}
}

func serveXOAUTHFixture(conn net.Conn, email string) {
	const capabilities = "IMAP4rev1 SASL-IR AUTH=XOAUTH2"
	fmt.Fprintf(conn, "* OK [CAPABILITY %s] local fixture\r\n", capabilities)
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		args := strings.Fields(line)
		if len(args) < 2 {
			return
		}
		if args[1] == "CAPABILITY" {
			fmt.Fprintf(conn, "* CAPABILITY %s\r\n%s OK capability\r\n", capabilities, args[0])
			continue
		}
		if len(args) == 4 && args[1] == "AUTHENTICATE" && args[2] == "XOAUTH2" {
			payload, err := base64.StdEncoding.DecodeString(args[3])
			if err == nil && string(payload) == "user="+email+"\x01auth=Bearer fixture-access\x01\x01" {
				fmt.Fprintf(conn, "%s OK authenticated\r\n", args[0])
				continue
			}
		}
		fmt.Fprintf(conn, "%s NO rejected\r\n", args[0])
	}
}

func TestFullMailboxOAuth(t *testing.T) {
	s := databaseFixture(t)
	cacheAddr := os.Getenv("MAILBOX_TEST_REDIS")
	if !strings.HasPrefix(cacheAddr, "127.0.0.1:") {
		t.Skip("set MAILBOX_TEST_REDIS to a local fixture")
	}
	cache := redis.NewClient(&redis.Options{Addr: cacheAddr})
	t.Cleanup(func() { cache.Close() })
	s.deps.Redis = cache
	s.deps.Config = testOAuthConfig()
	const email = "mailbox@example.test"
	owner := uuid.NewString()
	if err := s.deps.DB.Exec("INSERT INTO users (id) VALUES (?)", owner).Error; err != nil {
		t.Fatal(err)
	}
	localGmailIMAP(t, s, func(c net.Conn) { serveXOAUTHFixture(c, email) })
	router := gin.New()
	s.deps.Authenticate = func(c *gin.Context) (*platform.Principal, error) {
		if c.GetHeader("Authorization") != "Bearer fixture-session" {
			return nil, nil
		}
		return &platform.Principal{ID: owner}, nil
	}
	s.registerOAuth(router, router.Group("/api/mailbox", s.deps.RequireAuth()))
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/mailbox/oauth/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer fixture-session")
		req.Header.Set("Content-Type", "application/json")
		r := httptest.NewRecorder()
		router.ServeHTTP(r, req)
		return r
	}
	response := post("start", `{"provider":"gmail","email":"mailbox@example.test"}`)
	var flow struct{ ID, URL string }
	if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &flow) != nil {
		t.Fatal(response.Code)
	}
	consent, err := url.Parse(flow.URL)
	if err != nil {
		t.Fatal(err)
	}
	localTokenExchange(t, consent.Query().Get("code_challenge"))
	code := redeemInBrowser(t, router, consent.Query().Get("state"))
	response = post("finish", fmt.Sprintf(`{"id":%q,"code":%q}`, flow.ID, code))
	var linked account
	if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &linked) != nil || linked.Email != email {
		t.Fatal("finish failed", response.Code, response.Body.String())
	}
	testRefresh(t, s, owner, linked.ID)
}

func redeemInBrowser(t *testing.T, router *gin.Engine, state string) string {
	t.Helper()
	r := httptest.NewRecorder()
	router.ServeHTTP(r, httptest.NewRequest("GET", callbackPath+"?state="+state+"&code=provider-code", nil))
	parts := regexp.MustCompile(`<code>([A-Z2-7]{13})</code>`).FindStringSubmatch(r.Body.String())
	if r.Code != 200 || len(parts) != 2 {
		t.Fatal("missing callback proof", r.Code)
	}
	return parts[1]
}

func testRefresh(t *testing.T, s *service, owner, id string) {
	t.Helper()
	saved, err := s.lookup(t.Context(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := s.accessCredential(t.Context(), saved)
	if err != nil || credential != (mailCredential{method: oauth, secret: "next-access"}) {
		t.Fatal("access token refresh failed", err)
	}
	saved, err = s.lookup(t.Context(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := s.openSecret(saved.EncryptedSecret, saved.secretContext())
	if err != nil || rotated != "next-refresh" {
		t.Fatal("refresh token was not rotated", err)
	}
}
