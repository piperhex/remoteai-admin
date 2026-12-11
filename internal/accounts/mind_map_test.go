package accounts

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestMindMapRevisionInventoryAndOwnerIsolation(t *testing.T) {
	tx := helpSettingsTestDB(t)
	owner, other := newID(), newID()
	for _, id := range []string{owner, other} {
		if err := tx.Exec(`INSERT INTO users(id,email,"passwordHash") VALUES(?,?,?)`,
			id, id+"@example.test", "fixture-only").Error; err != nil {
			t.Fatal(err)
		}
	}
	s := &service{deps: &platform.Dependencies{DB: tx}}
	exchange := func(id string, input mapUpdate) gin.H {
		t.Helper()
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPut, "/sync/mind-map", bytes.NewReader(data))
		c.Set("principal", &platform.Principal{ID: id})
		result, err := s.mindMap(c)
		if err != nil {
			t.Fatal(err)
		}
		return result.(gin.H)
	}
	hash := strings.Repeat("c", 64)
	root := &mapTopic{ID: "root", Topic: "saved", Files: []mapFile{{Hash: hash, Name: "diagram.png", Mime: "image/png", Size: 44}}}
	first := exchange(owner, mapUpdate{Device: "source", Document: root, Have: []string{hash}})
	if first["revision"] != int64(1) || first["conflict"] != false {
		t.Fatal(first)
	}
	stale := exchange(owner, mapUpdate{Device: "second", Document: &mapTopic{ID: "root", Topic: "stale"}})
	if stale["conflict"] != true || stale["document"].(*mapTopic).Topic != "saved" {
		t.Fatal(stale)
	}
	replica := exchange(owner, mapUpdate{Device: "second", Revision: 1, Have: []string{hash}})
	if len(replica["replicas"].(map[string][]string)[hash]) != 2 {
		t.Fatal(replica)
	}
	isolated := exchange(other, mapUpdate{Device: "source", Have: []string{hash}})
	if isolated["document"].(*mapTopic) != nil || len(isolated["replicas"].(map[string][]string)) != 0 {
		t.Fatal(isolated)
	}
	removed := exchange(owner, mapUpdate{Device: "source", Revision: 1, Document: &mapTopic{ID: "root", Topic: "updated"}})
	if len(removed["replicas"].(map[string][]string)) != 0 || removed["revision"] != int64(2) {
		t.Fatal(removed)
	}
}
