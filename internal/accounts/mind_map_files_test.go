package accounts

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestMapChangeValidation(t *testing.T) {
	change := mapChange{mapUpdate: mapUpdate{Device: "phone"}}
	if !change.valid("main") || !change.valid(newID()) {
		t.Fatal("expected supported identifiers")
	}
	for _, key := range []string{"MAIN", "nil", "a/b", "00000000-0000-0000-0000-000000000000"} {
		if change.valid(key) {
			t.Fatalf("accepted invalid key %q", key)
		}
	}
	for _, name := range []string{"", "   ", "two\nlines", strings.Repeat("词", 129)} {
		change.Name = &name
		if change.valid(newID()) {
			t.Fatalf("accepted invalid name %q", name)
		}
	}
}

type mapTestService struct {
	t *testing.T
	s *service
}

func newMapTestService(t *testing.T, owners ...string) mapTestService {
	t.Helper()
	db := helpSettingsTestDB(t)
	for _, id := range owners {
		query := `INSERT INTO users(id,email,"passwordHash") VALUES(?,?,?)`
		if err := db.Exec(query, id, id+"@example.test", "fixture").Error; err != nil {
			t.Fatal(err)
		}
	}
	return mapTestService{t, &service{deps: &platform.Dependencies{DB: db}}}
}

func mapRequest(owner, key, body string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	path := "/sync/mind-map"
	if key != "" {
		path = "/api/v1/mind-maps/" + key
		c.Params = gin.Params{{Key: "id", Value: key}}
	}
	c.Request = httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	c.Set("principal", &platform.Principal{ID: owner})
	return c
}

func (test mapTestService) put(owner, key, body string) gin.H {
	test.t.Helper()
	value, err := test.s.mindMap(mapRequest(owner, key, body))
	if err != nil {
		test.t.Fatal(err)
	}
	return value.(gin.H)
}

func (test mapTestService) list(owner string) []mapEntry {
	test.t.Helper()
	c := mapRequest(owner, "", "")
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/mind-maps", nil)
	result, err := test.s.listMaps(c)
	if err != nil {
		test.t.Fatal(err)
	}
	return result.(gin.H)["files"].([]mapEntry)
}

func TestMindMapFilesLegacyAndIndependentRevisions(t *testing.T) {
	owner, other := newID(), newID()
	test := newMapTestService(t, owner, other)
	const legacy = `{"device":"old","document":{"id":"root","topic":"Old"}}`
	const create = `{"name":"路线图","device":"new","document":{"id":"root","topic":"New"}}`
	const read = `{"device":"pc"}`
	if len(test.list(owner)) != 0 {
		t.Fatal("empty account should not invent a file")
	}
	if old := test.put(owner, "", legacy); len(old) != 4 || old["revision"] != int64(1) {
		t.Fatal("legacy response changed", old)
	}
	if _, err := test.s.mindMap(mapRequest(owner, "", create)); err == nil {
		t.Fatal("legacy endpoint should still reject unknown fields")
	}
	key, second := newID(), newID()
	test.put(owner, key, create)
	test.put(owner, second, create)
	test.put(owner, "main", `{"device":"mobile","name":"旧导图","revision":1}`)
	if got := test.put(owner, "main", read); got["revision"] != int64(2) || got["name"] != "旧导图" {
		t.Fatal(got)
	}
	if got := test.put(owner, "", read); got["document"].(*mapTopic).Topic != "Old" {
		t.Fatal(got)
	}
	if len(test.list(owner)) != 3 || len(test.list(other)) != 0 {
		t.Fatal(test.list(owner), test.list(other))
	}
	if got := test.put(other, key, read); got["document"].(*mapTopic) != nil {
		t.Fatal("another user's file was visible")
	}
	test.put(other, key, create)
	test.put(owner, key, `{"revision":1,"device":"tablet","name":"改名"}`)
	if got := test.put(owner, second, read); got["revision"] != int64(1) || got["name"] != "路线图" {
		t.Fatal(got)
	}
	if got := test.put(owner, key, `{"revision":1,"device":"pc","deleted":true}`); got["conflict"] != true {
		t.Fatal("stale delete", got)
	}
	test.checkDelete(owner, key, create)
	if len(test.list(owner)) != 2 || len(test.list(other)) != 1 {
		t.Fatal(test.list(owner), test.list(other))
	}
}

func (test mapTestService) checkDelete(owner, key, create string) {
	test.t.Helper()
	const remove = `{"revision":2,"device":"pc","deleted":true}`
	if deleted := test.put(owner, key, remove); deleted["deleted"] != true || deleted["revision"] != int64(3) {
		test.t.Fatal(deleted)
	}
	if stale := test.put(owner, key, create); stale["conflict"] != true || stale["deleted"] != true {
		test.t.Fatal("stale update recreated a deleted file", stale)
	}
	if retry := test.put(owner, key, remove); retry["conflict"] != false || retry["revision"] != int64(3) {
		test.t.Fatal("delete retry should be idempotent", retry)
	}
}
