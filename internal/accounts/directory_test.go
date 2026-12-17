package accounts

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const notesPath = "/api/v1/notes"
const boardsPath = "/api/v1/boards"
const workbooksPath = "/api/v1/workbooks"

func TestWorkbookAuthenticationAndStrictDirectoryContract(t *testing.T) {
	checkStrictDirectory(t, workbooksPath)
}

func TestWorkbookDirectoryIsolationRevisionsAndTombstones(t *testing.T) {
	checkRevisions(t, workbooksPath, "workbook_directory")
}

func TestBoardAuthenticationAndStrictDirectoryContract(t *testing.T) {
	checkStrictDirectory(t, boardsPath)
}

func TestNoteAuthenticationAndStrictDirectoryContract(t *testing.T) {
	checkStrictDirectory(t, notesPath)
}

func checkStrictDirectory(t *testing.T, base string) {
	t.Helper()
	engine := gin.New()
	if err := Register(engine, &platform.Dependencies{}); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "PUT"} {
		path := base
		if method == "PUT" {
			path += "/" + newID()
		}
		r := httptest.NewRecorder()
		engine.ServeHTTP(r, httptest.NewRequest(method, path, nil))
		if r.Code != http.StatusUnauthorized {
			t.Fatal(method, r.Code)
		}
	}
	version := strings.Repeat("a", 64)
	good := fmt.Sprintf(`{"revision":0,"title":"Work","versionKey":"%s"`, version)
	for _, body := range []string{good + `,"body":"private"}`, good + `,"content":"private"}`,
		good + `,"bytes":"private"}`, good + `,"sheet":1}`, good + `,"workbook":"private"}`,
		good + `,"elements":[{"text":"private"}]}`, good + `,"files":{"id":"private"}}`,
		good + `,"salt":"private"}`, good + `,"appState":{}}`, good + `,"scene":"private"}`, good + `,"document":{}}`, good + `,"owner":"bob"}`, good + `,"deleted":true}`, good + "}{}",
		`{"deleted":true}`, `{"revision":-1,"deleted":true}`, `{"revision":1,"versionKey":"invalid","title":"s"}`,
		strings.Replace(good, "Work", "a\\nb", 1) + "}", strings.Replace(good, "Work", strings.Repeat("a", 129), 1) + "}",
		strings.Repeat(" ", maxDirectoryRequest) + good + "}"} {
		c := mapRequest(newID(), newID(), body)
		if _, err := (documentDirectory{}).update(c); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("invalid directory request was accepted or echoed")
		}
	}
}

func TestNoteDirectoryIsolationRevisionsAndTombstones(t *testing.T) {
	checkRevisions(t, notesPath, "note_directory")
}

func TestBoardDirectoryIsolationRevisionsAndTombstones(t *testing.T) {
	checkRevisions(t, boardsPath, "board_directory")
}

func checkRevisions(t *testing.T, base, table string) {
	t.Helper()
	owner, other, id := newID(), newID(), newID()
	test := newMapTestService(t, owner, other)
	current := owner
	test.s.deps.Authenticate = func(*gin.Context) (*platform.Principal, error) {
		return &platform.Principal{ID: current}, nil
	}
	engine := gin.New()
	if err := Register(engine, test.s.deps); err != nil {
		t.Fatal(err)
	}
	type result struct {
		Entry    directoryEntry
		Entries  []directoryEntry
		Conflict bool
	}
	call := func(body string, code int) result {
		t.Helper()
		path, method := base, "GET"
		if body != "" {
			path, method = path+"/"+id, "PUT"
		}
		r := httptest.NewRecorder()
		engine.ServeHTTP(r, httptest.NewRequest(method, path, strings.NewReader(body)))
		data := r.Body.String()
		if r.Code != code || r.Header().Get("Cache-Control") != "no-store" || strings.Contains(data, owner) ||
			strings.Contains(data, other) || strings.Contains(data, "private") {
			t.Fatal(r.Code, data)
		}
		var out result
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	change := func(revision int, key string) string {
		return fmt.Sprintf(`{"revision":%d,"title":"工作","versionKey":"%s"}`, revision, strings.Repeat(key, 64))
	}
	call(`{"body":"private"}`, 400)
	first := call(change(0, "a"), 200)
	// Older clients may use the same UUID on the other directory paths.
	original := base
	for _, legacy := range []string{notesPath, boardsPath} {
		if legacy == original {
			continue
		}
		base = legacy
		if len(call("", 200).Entries) != 0 || call(change(0, "d"), 200).Entry.Revision != 1 {
			t.Fatal("cross-directory mutation", original, legacy)
		}
	}
	base = original
	if first.Entry.ID != id || first.Entry.Revision != 1 || first.Entry.Modified == 0 || first.Conflict {
		t.Fatal(first)
	}
	if retry := call(change(0, "a"), 200); retry.Entry != first.Entry || retry.Conflict {
		t.Fatal(retry)
	}
	if stale := call(change(0, "b"), 200); !stale.Conflict || stale.Entry != first.Entry {
		t.Fatal(stale)
	}
	current = other
	if entries := call("", 200).Entries; len(entries) != 0 {
		t.Fatal(entries)
	}
	call(change(1, "a"), 404)
	call(change(0, "c"), 200)
	current = owner
	second := call(change(1, "b"), 200)
	if second.Conflict || second.Entry.Revision != 2 || second.Entry.VersionKey != strings.Repeat("b", 64) {
		t.Fatal(second)
	}
	if !call(`{"revision":1,"deleted":true}`, 200).Conflict {
		t.Fatal("stale delete")
	}
	call(`{"revision":2,"deleted":true}`, 200)
	deleted := call("", 200).Entries
	if len(deleted) != 1 || deleted[0].Revision != 3 || !deleted[0].Deleted ||
		deleted[0].Title != "" || deleted[0].VersionKey != "" {
		t.Fatal(deleted)
	}
	if !call(change(3, "a"), 200).Conflict {
		t.Fatal("resurrected document")
	}
	current = other
	if call("", 200).Entries[0].VersionKey != strings.Repeat("c", 64) {
		t.Fatal("cross-account mutation")
	}
	var columns []string
	err := test.s.deps.DB.Raw("SELECT column_name FROM information_schema.columns "+
		"WHERE table_schema='public' AND table_name=? ORDER BY column_name", table).Scan(&columns).Error
	if err != nil || strings.Join(columns, ",") != "deleted,id,modified,owner_id,revision,title,version_key" {
		t.Fatal(err, columns)
	}
}
