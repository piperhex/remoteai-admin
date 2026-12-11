//go:build integration

package mailbox

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const customEmail = "Member@example.org"
const customPassword = "mail-fixture-code"

type customMailFixture struct {
	tls        *tls.Config
	rejectSMTP atomic.Bool
	messages   chan string
}

func customServers(t *testing.T, s *service) *customMailFixture {
	t.Helper()
	cert := httptest.NewTLSServer(nil)
	t.Cleanup(cert.Close)
	s.mailRoots = x509.NewCertPool()
	s.mailRoots.AddCert(cert.Certificate())
	f := &customMailFixture{tls: cert.TLS, messages: make(chan string, 1)}
	s.dialMail = func(ctx context.Context, ep mailEndpoint) (net.Conn, func(), error) {
		if !ep.publicOnly {
			return nil, nil, fmt.Errorf("custom endpoint did not request public-only dialing")
		}
		local, peer := net.Pipe()
		local.SetDeadline(time.Now().Add(4 * time.Second))
		go func() { defer peer.Close(); f.serve(peer, ep) }()
		if ep.implicitTLS() {
			secure := tls.Client(local, mailTLS(ep.host, s.mailRoots))
			if err := secure.HandshakeContext(ctx); err != nil {
				local.Close()
				return nil, nil, unavailable()
			}
			return secure, func() { local.Close() }, nil
		}
		return local, func() { local.Close() }, nil
	}
	return f
}

func (f *customMailFixture) serve(peer net.Conn, ep mailEndpoint) {
	secure := tls.Server(peer, f.tls)
	if ep.port == imapUpgrade {
		fmt.Fprint(peer, "* OK [CAPABILITY IMAP4rev1 STARTTLS] ready\r\n")
		line, _ := bufio.NewReader(peer).ReadString('\n')
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != "STARTTLS" {
			return
		}
		fmt.Fprintf(peer, "%s OK upgrade\r\n", fields[0])
		servePasswordIMAPCommands(secure, customEmail, customPassword)
		return
	}
	if ep.port == imapTLS {
		servePasswordIMAP(secure, customEmail, customPassword)
		return
	}
	if ep.port == smtpUpgrade {
		fmt.Fprint(peer, "220 mail ready\r\n")
		r := textproto.NewReader(bufio.NewReader(peer))
		if cmd, _ := r.ReadLine(); !strings.HasPrefix(cmd, "EHLO ") {
			return
		}
		fmt.Fprint(peer, "250-mail\r\n250 STARTTLS\r\n")
		if cmd, _ := r.ReadLine(); cmd != "STARTTLS" {
			return
		}
		fmt.Fprint(peer, "220 upgrade\r\n")
	} else {
		fmt.Fprint(secure, "220 mail ready\r\n")
	}
	f.serveSMTP(secure)
}

func (f *customMailFixture) serveSMTP(conn net.Conn) {
	r := textproto.NewReader(bufio.NewReader(conn))
	response := base64.StdEncoding.EncodeToString([]byte("\x00" + customEmail + "\x00" + customPassword))
	loggedIn := false
	for {
		line, err := r.ReadLine()
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(line, "EHLO "):
			fmt.Fprint(conn, "250-mail\r\n250 AUTH PLAIN LOGIN\r\n")
		case line == "AUTH PLAIN "+response && !f.rejectSMTP.Load():
			loggedIn = true
			fmt.Fprint(conn, "235 authenticated\r\n")
		case loggedIn && (strings.HasPrefix(line, "MAIL FROM:") || strings.HasPrefix(line, "RCPT TO:")):
			fmt.Fprint(conn, "250 ok\r\n")
		case loggedIn && line == "DATA":
			fmt.Fprint(conn, "354 send message\r\n")
			message, err := r.ReadDotBytes()
			if err != nil {
				return
			}
			f.messages <- string(message)
			fmt.Fprint(conn, "250 accepted\r\n")
		default:
			fmt.Fprint(conn, "535 rejected\r\n")
			return
		}
	}
}

func TestCustomMailboxConnectionAndSubmission(t *testing.T) {
	s := databaseFixture(t)
	owner := uuid.NewString()
	if err := s.deps.DB.Exec("INSERT INTO users (id) VALUES (?)", owner).Error; err != nil {
		t.Fatal(err)
	}
	fixture := customServers(t, s)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("principal", &platform.Principal{ID: owner}) })
	router.POST("/accounts", s.connectAccount)
	router.GET("/accounts", s.accounts)
	router.POST("/accounts/:id/send", s.send)
	post := func(path string, input interface{}) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(string(data))))
		return w
	}
	var stableID string
	for _, ports := range [][2]int{{imapTLS, smtpTLS}, {imapUpgrade, smtpUpgrade}} {
		servers := &mailServers{"imap.example.com", ports[0], "smtp.example.com", ports[1]}
		request := credentials{"other", customEmail, appPassword, customPassword, servers}
		w := post("/accounts", request)
		var linked account
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &linked) != nil || linked.ID == "" ||
			(stableID != "" && stableID != linked.ID) {
			t.Fatal("connection or reconnect failed", ports, w.Code, w.Body.String())
		}
		stableID = linked.ID
		checkSavedCustomMailbox(t, s, linked.ID, owner, *servers)
		w = post("/accounts/"+linked.ID+"/send", outgoing{To: "recipient@example.org", Body: "fixture body",
			HTML: "<b>fixture body</b>", Attachments: outgoingAttachments{fixtureAttachment("fixture.txt", []byte("file data"))}})
		if w.Code != 201 {
			t.Fatal("submission from saved account failed", w.Code)
		}
		message := <-fixture.messages
		for _, wanted := range []string{"fixture body", "multipart/alternative", "multipart/mixed", "fixture.txt", "ZmlsZSBkYXRh"} {
			if !strings.Contains(message, wanted) {
				t.Fatal("SMTP submission missing", wanted)
			}
		}
	}
	bad := &mailServers{"imap.example.com", imapTLS, "smtp.example.com", smtpTLS}
	fixture.rejectSMTP.Store(true)
	if w := post("/accounts/"+stableID+"/send", outgoing{To: "failed@example.org"}); w.Code == 201 {
		t.Fatal("failed SMTP send was accepted")
	}
	var history []recipient
	if err := s.deps.DB.Table("mailbox_recipients").Where("owner_id = ?", owner).Find(&history).Error; err != nil ||
		len(history) != 1 || history[0].Email != "recipient@example.org" {
		t.Fatal("expected only the successfully delivered recipient", history, err)
	}
	if w := post("/accounts", credentials{"other", customEmail, appPassword, customPassword, bad}); w.Code != 422 {
		t.Fatal("failed SMTP authentication was accepted", w.Code)
	}
	checkSavedCustomMailbox(t, s, stableID, owner, mailServers{"imap.example.com", imapUpgrade, "smtp.example.com", smtpUpgrade})
	for _, query := range []string{"", "?include=other"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/accounts"+query, nil))
		if w.Code != 200 || strings.Contains(w.Body.String(), stableID) != (query != "") {
			t.Fatal("unexpected custom account visibility", query, w.Code)
		}
	}
	bad.IMAPHost, bad.IMAPPort = "wrong.example.org", imapUpgrade
	if w := post("/accounts", credentials{"other", customEmail, appPassword, customPassword, bad}); w.Code != 503 {
		t.Fatal("invalid IMAP certificate accepted", w.Code)
	}
}

func checkSavedCustomMailbox(t *testing.T, s *service, id, owner string, expected mailServers) {
	t.Helper()
	row, err := s.lookup(t.Context(), owner, id)
	if err != nil || strings.Contains(row.EncryptedSecret, expected.IMAPHost) ||
		strings.Contains(row.EncryptedSecret, customPassword) {
		t.Fatal("unsealed login", err)
	}
	login, err := s.accessCredential(t.Context(), row)
	if err != nil || login.secret != customPassword || login.servers == nil || *login.servers != expected {
		t.Fatal("incorrect persisted login", err)
	}
	conn, closeConn, err := s.openIMAP(t.Context(), row, login)
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn()
	folders, err := listFolders(conn)
	if err != nil || len(folders) != 1 || folders[0].ID != "INBOX" {
		t.Fatal("could not read saved mailbox", err)
	}
}
