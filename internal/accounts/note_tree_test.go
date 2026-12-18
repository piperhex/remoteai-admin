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

const treePath = notesPath + "/tree"

func TestNoteTreeAuthenticationAndValidation(t *testing.T) {
	router := gin.New()
	if err := Register(router, &platform.Dependencies{}); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, treePath, nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatal(recorder.Code)
	}
	folder, child, note := newID(), newID(), newID()
	good := fmt.Sprintf(`{"revision":0,"folders":[{"id":"%s","title":"Trip","parentId":""},`+
		`{"id":"%s","title":"Photos","parentId":"%s"}],"placements":[{"id":"%s","parentId":"%s"}]}`,
		folder, child, folder, note, child)
	var decoded libraryTreeChange
	if err := json.Unmarshal([]byte(good), &decoded); err != nil || !decoded.valid(false) {
		t.Fatal("valid tree rejected", err)
	}
	for _, data := range []string{
		good + "{}",
		strings.Repeat(" ", maxTreeRequest) + good,
		strings.Replace(good, `"revision":0,`, "", 1),
		strings.Replace(good, `"revision":0`, `"revision":-1`, 1),
		strings.Replace(good, `"title"`, `"markdown":"private","title"`, 1),
		strings.Replace(good, `"folders"`, `"expanded":[],"folders"`, 1),
		strings.Replace(good, `"placements"`, `"owner":"private","placements"`, 1),
		strings.Replace(good, `"id"`, `"body":"private","id"`, 1),
		strings.Replace(good, `"parentId":""`, `"parentId":"`+child+`"`, 1),
		strings.Replace(good, `"parentId":""`, `"parentId":"`+folder+`"`, 1),
		strings.Replace(good, child, newID(), 1),
		strings.Replace(good, note, folder, 1),
		strings.Replace(good, note, "../notes", 1),
		strings.Replace(good, "Trip", strings.Repeat("词", 129), 1),
		strings.Replace(good, "Trip", " ", 1),
		strings.ReplaceAll(good, child, folder),
		`{"revision":0,"folders":[],"placements":null}`,
	} {
		ctx := mapRequest(newID(), "tree", data)
		if _, err := (treeStore{invalid: "client.notes.invalid"}).update(ctx); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("invalid tree accepted or error leaked the payload")
		}
	}
}

type noteTreeReply struct {
	Tree     libraryTree
	Entries  []directoryEntry
	Conflict bool
}

func TestNoteTreeRevisionsIsolationAndLegacyClients(t *testing.T) {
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
	call := func(path, body string) noteTreeReply {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPut
		}
		r := httptest.NewRecorder()
		engine.ServeHTTP(r, httptest.NewRequest(method, path, strings.NewReader(body)))
		raw := r.Body.String()
		if r.Code != http.StatusOK || r.Header().Get("Cache-Control") != "no-store" ||
			strings.Contains(raw, owner) || strings.Contains(raw, other) {
			t.Fatal(r.Code, raw)
		}
		var result noteTreeReply
		if err := json.Unmarshal(r.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	folder := newID()
	change := fmt.Sprintf(`{"revision":0,"folders":[{"id":"%s","title":"Travel","parentId":""}],`+
		`"placements":[{"id":"%s","parentId":"%s"}]}`, folder, id, folder)
	empty := call(notesPath, "").Tree
	if empty.Revision != 0 || empty.Folders == nil || empty.Placements == nil {
		t.Fatal(empty)
	}
	call(notesPath+"/"+id, fmt.Sprintf(`{"revision":0,"title":"Plan","versionKey":"%s"}`, strings.Repeat("a", 64)))
	for i := 0; i < 2; i++ {
		if result := call(treePath, change); result.Conflict || result.Tree.Revision != 1 {
			t.Fatal(result)
		}
	}
	current = other
	if tree := call(notesPath, "").Tree; tree.Revision != 0 || len(tree.Folders)+len(tree.Placements) != 0 {
		t.Fatal(tree)
	}
	call(treePath, `{"revision":0,"folders":[],"placements":[]}`)
	current = owner
	stale := call(treePath, strings.Replace(change, "Travel", "Later", 1))
	if !stale.Conflict || stale.Tree.Revision != 1 || stale.Tree.Folders[0].Title != "Travel" {
		t.Fatal(stale)
	}
	call(notesPath+"/"+id, fmt.Sprintf(`{"revision":1,"title":"Day 2","versionKey":"%s"}`, strings.Repeat("a", 64)))
	list := call(notesPath, "")
	if list.Entries[0].Revision != 2 || list.Tree.Revision != 1 || list.Tree.Placements[0].ID != id {
		t.Fatal(list)
	}
	result := call(treePath, `{"revision":1,"folders":[],"placements":[]}`)
	if result.Conflict || result.Tree.Revision != 2 || len(call(notesPath, "").Tree.Folders) != 0 {
		t.Fatal(result)
	}
	if tree := call(boardsPath, "").Tree; tree.Revision != 0 || len(tree.Folders) != 0 {
		t.Fatal("boards advertised a note tree")
	}
}
