//go:build integration

package mailbox

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestPostgresRecipientHistory(t *testing.T) {
	s := databaseFixture(t)
	owner, other := uuid.NewString(), uuid.NewString()
	if err := s.deps.DB.Exec("INSERT INTO users(id) VALUES (?),(?)", owner, other).Error; err != nil {
		t.Fatal(err)
	}
	s.deps.Authenticate = func(c *gin.Context) (*platform.Principal, error) {
		if id := c.GetHeader("Test-Owner"); id == owner || id == other {
			return &platform.Principal{ID: id}, nil
		}
		return nil, nil
	}
	r := gin.New()
	if err := Register(r, s.deps); err != nil {
		t.Fatal(err)
	}
	for _, list := range []string{"Old <old@example.org>", "Lin <one@example.org>, ONE@example.org, two@example.org", "one@example.org"} {
		addresses, err := recipients(list)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.rememberRecipients(t.Context(), owner, addresses); err != nil {
			t.Fatal(err)
		}
	}
	search := func(user, query string, status int) []recipient {
		t.Helper()
		body, _ := json.Marshal(gin.H{"query": query})
		req := httptest.NewRequest("POST", "/api/mailbox/recipients/search", strings.NewReader(string(body)))
		req.Header.Set("Test-Owner", user)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
		}
		var result struct{ Recipients []recipient }
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Recipients
	}
	if rows := search(owner, "", 201); len(rows) != 3 || rows[0] != (recipient{"one@example.org", "Lin"}) ||
		rows[2].Email != "old@example.org" {
		t.Fatal("history order or deduplication", rows)
	}
	if len(search(owner, "LiN", 201)) != 1 || len(search(owner, "TWO@", 201)) != 1 ||
		len(search(owner, "%", 201)) != 0 || len(search(other, "", 201)) != 0 {
		t.Fatal("recipient search or owner scope")
	}
	search("", "", 401)
}
