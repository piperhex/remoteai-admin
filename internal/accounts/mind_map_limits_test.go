package accounts

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/content"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestMindMapConfiguredWriteLimitsAndExistingDocuments(t *testing.T) {
	tx := helpSettingsTestDB(t)
	s := &service{deps: &platform.Dependencies{DB: tx}}
	id := newID()
	insert := `INSERT INTO users(id,email,"passwordHash") VALUES(?,?,?)`
	if err := tx.Exec(insert, id, id+"@example.test", "fixture").Error; err != nil {
		t.Fatal(err)
	}
	change := func(want content.MindMapLimits) {
		t.Helper()
		policy, err := content.ReadChatPolicy(tx)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(want)
		if err := json.Unmarshal(raw, &policy); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(policy)
		query := `INSERT INTO chat_settings(id,policy) VALUES('current',?::jsonb)
			ON CONFLICT(id) DO UPDATE SET policy=EXCLUDED.policy`
		if err := tx.Exec(query, string(body)).Error; err != nil {
			t.Fatal(err)
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/sync/mind-map/limits", nil)
		got, err := s.mindMapLimits(c)
		if err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	exchange := func(input mapUpdate, ok bool) gin.H {
		t.Helper()
		input.Device = "test"
		body, _ := json.Marshal(input)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("PUT", "/sync/mind-map", bytes.NewReader(body))
		c.Set("principal", &platform.Principal{ID: id})
		result, err := s.mindMap(c)
		if ok != (err == nil) {
			t.Fatalf("expected success %v, got %v", ok, err)
		}
		if err != nil {
			return nil
		}
		return result.(gin.H)
	}
	verifyMapLimitChanges(t, change, exchange)
}

func verifyMapLimitChanges(t *testing.T, change func(content.MindMapLimits), exchange func(mapUpdate, bool) gin.H) {
	t.Helper()
	change(content.MindMapLimits{RequestMaxKiB: 1024, NodeLimit: 6000, AttachmentLimit: 512, AttachmentMaxMiB: 32})
	file := mapFile{Hash: strings.Repeat("a", 64), Name: "first", Size: 17 * 1024 * 1024}
	second := mapFile{Hash: strings.Repeat("b", 64), Name: "second"}
	root := &mapTopic{ID: "root", Topic: "saved", Files: []mapFile{file, second}, Children: []mapTopic{{ID: "other"}}}
	exchange(mapUpdate{Document: root, Have: []string{file.Hash, second.Hash}}, true)
	change(content.MindMapLimits{RequestMaxKiB: 1, NodeLimit: 1, AttachmentLimit: 1, AttachmentMaxMiB: 1})
	got := exchange(mapUpdate{}, true)
	if len(got["replicas"].(map[string][]string)) != 2 || len(got["document"].(*mapTopic).Files) != 2 {
		t.Fatal("lowering limits lost existing content or replicas", got)
	}
	exchange(mapUpdate{Have: []string{file.Hash, second.Hash}}, false)
	file.Size = 1024*1024 + 1
	for _, node := range []mapTopic{
		{ID: "root", Children: root.Children},
		{ID: "root", Topic: strings.Repeat("x", 1024)},
		{ID: "root", Files: []mapFile{file}},
		{ID: "root", Files: []mapFile{{Hash: file.Hash, Name: "first"}, second}},
	} {
		exchange(mapUpdate{Revision: 1, Document: &node}, false)
	}
	root = &mapTopic{ID: "root", Files: []mapFile{second, second}}
	if saved := exchange(mapUpdate{Revision: 1, Document: root}, true); saved["revision"] != int64(2) {
		t.Fatal(saved)
	}
}
