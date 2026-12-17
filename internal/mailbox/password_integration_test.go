//go:build integration

package mailbox

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func servePasswordIMAP(conn net.Conn, email, password string) {
	const capabilities = "IMAP4rev1 AUTH=XOAUTH2"
	fmt.Fprintf(conn, "* OK [CAPABILITY %s] local fixture\r\n", capabilities)
	servePasswordIMAPCommands(conn, email, password)
}

func servePasswordIMAPCommands(conn net.Conn, email, password string) {
	reader := bufio.NewScanner(conn)
	loggedIn := false
	for reader.Scan() {
		args := strings.Fields(reader.Text())
		if len(args) < 2 {
			return
		}
		switch args[1] {
		case "CAPABILITY":
			fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 AUTH=XOAUTH2\r\n%s OK capability\r\n", args[0])
			continue
		case "LOGIN":
			if len(args) == 4 && strings.Trim(args[2], `"`) == email && strings.Trim(args[3], `"`) == password {
				loggedIn = true
				fmt.Fprintf(conn, "%s OK authenticated\r\n", args[0])
				continue
			}
		case "LIST":
			if loggedIn {
				fmt.Fprintf(conn, "* LIST () \"/\" \"INBOX\"\r\n%s OK listed\r\n", args[0])
				continue
			}
		}
		fmt.Fprintf(conn, "%s NO rejected\r\n", args[0])
	}
}

func TestGmailAppPasswordReconnect(t *testing.T) {
	s := databaseFixture(t)
	owner := uuid.NewString()
	if err := s.deps.DB.Exec("INSERT INTO users (id) VALUES (?)", owner).Error; err != nil {
		t.Fatal(err)
	}
	const email, password = "mailbox@example.test", "abcdefghijklmnop"
	localGmailIMAP(t, s, func(c net.Conn) { servePasswordIMAP(c, email, password) })
	original := account{OwnerID: owner, Provider: "gmail", Email: email, ID: uuid.NewString()}
	var err error
	// Simulate an existing OAuth row written by the previous server version.
	original.EncryptedSecret, err = s.sealSecret("original-refresh", original.secretContext())
	if err != nil || s.deps.DB.Create(&original).Error != nil {
		t.Fatal("could not seed original account", err)
	}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("principal", &platform.Principal{ID: owner}) })
	router.POST("/accounts", s.connectAccount)
	router.GET("/accounts/:id/folders", s.imapRequest(accountFolders, metadataIMAP))
	link := func(code string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		body := fmt.Sprintf(`{"provider":"gmail","authMethod":"appPassword","email":%q,"authorizationCode":%q}`, email, code)
		router.ServeHTTP(w, httptest.NewRequest("POST", "/accounts", strings.NewReader(body)))
		return w
	}
	if w := link("bad1 bad2 bad3 bad4"); w.Code != 422 {
		t.Fatal("rejected password returned", w.Code)
	}
	first, err := s.lookup(t.Context(), owner, original.ID)
	if err != nil || first.EncryptedSecret != original.EncryptedSecret {
		t.Fatal("failed login changed original account")
	}
	w := link("abcd efgh ijkl mnop")
	var linked account
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &linked) != nil || linked.ID != original.ID ||
		strings.Contains(w.Body.String(), password) {
		t.Fatal("password reconnect failed", w.Code)
	}
	verifyGmailReconnect(t, s, original)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/accounts/"+original.ID+"/folders", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "INBOX") || strings.Contains(w.Body.String(), "countsPending") {
		t.Fatal("could not use linked mailbox after reconnect", w.Code)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/accounts/"+original.ID+"/folders?counts=quick", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "INBOX") || !strings.Contains(w.Body.String(), `"countsPending":true`) {
		t.Fatal("quick listing should defer individual folder counts", w.Code)
	}
	reconnected, err := s.saveAccount(t.Context(), original, mailCredential{method: oauth, secret: "fresh-refresh-token"})
	if err != nil || reconnected.ID != original.ID {
		t.Fatal("switching back to OAuth failed", err)
	}
	got, err := s.openCredential(reconnected)
	if err != nil || got != (mailCredential{method: oauth, secret: "fresh-refresh-token"}) {
		t.Fatal("switching back to OAuth lost the credential")
	}
}

func verifyGmailReconnect(t *testing.T, s *service, previous account) {
	t.Helper()
	ctx := t.Context()
	if err := s.replaceSecret(ctx, previous, "original-refresh", "stale-refresh"); err == nil {
		t.Fatal("a stale OAuth refresh replaced the new password")
	}
	persisted, err := s.lookup(ctx, previous.OwnerID, previous.ID)
	if err != nil {
		t.Fatal(err)
	}
	login, err := s.accessCredential(ctx, persisted)
	if err != nil || login != (mailCredential{method: appPassword, secret: "abcdefghijklmnop"}) ||
		strings.Contains(persisted.EncryptedSecret, login.secret) {
		t.Fatal("saved password or method was incorrect")
	}
}
