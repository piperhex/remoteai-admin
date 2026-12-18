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

const mapsPath = "/api/v1/mind-maps"

func TestLibraryTreeAuthentication(t *testing.T) {
	router := gin.New()
	if err := Register(router, &platform.Dependencies{}); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{notesPath, boardsPath, workbooksPath, mapsPath} {
		r := httptest.NewRecorder()
		router.ServeHTTP(r, httptest.NewRequest(http.MethodPut, base+"/tree", nil))
		if r.Code != http.StatusUnauthorized {
			t.Fatal(base, r.Code)
		}
	}
}

func TestLibraryTreeScopeAndFileCompatibility(t *testing.T) {
	owner, other, id := newID(), newID(), newID()
	test := newMapTestService(t, owner, other)
	user := owner
	test.s.deps.Authenticate = func(*gin.Context) (*platform.Principal, error) {
		return &platform.Principal{ID: user}, nil
	}
	engine := gin.New()
	if err := Register(engine, test.s.deps); err != nil {
		t.Fatal(err)
	}
	type result struct {
		Tree     libraryTree
		Entries  []directoryEntry
		Files    []mapEntry
		Conflict bool
	}
	call := func(path, body string, status int) result {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPut
		}
		r := httptest.NewRecorder()
		engine.ServeHTTP(r, httptest.NewRequest(method, path, strings.NewReader(body)))
		raw := r.Body.String()
		if r.Code != status || r.Header().Get("Cache-Control") != "no-store" ||
			strings.Contains(raw, owner) || strings.Contains(raw, other) || strings.Contains(raw, "private") {
			t.Fatalf("%s: %d %s", path, r.Code, raw)
		}
		var reply result
		if err := json.Unmarshal(r.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}

	folder, sub := newID(), newID()
	for _, base := range []string{notesPath, boardsPath, workbooksPath, mapsPath} {
		checkEmpty := func() {
			t.Helper()
			tree := call(base, "", 200).Tree
			if tree.Revision != 0 || tree.Folders == nil || tree.Placements == nil ||
				len(tree.Folders)+len(tree.Placements) != 0 {
				t.Fatal(base, tree)
			}
		}
		checkEmpty()
		change := fmt.Sprintf(`{"revision":0,"folders":[{"id":"%s","title":"Trip","parentId":""},`+
			`{"id":"%s","title":"Day 1","parentId":"%s"}],"placements":[{"id":"%s","parentId":"%s"}]}`,
			folder, sub, folder, id, sub)
		path := base + "/tree"
		original := strings.Replace(change, id, legacyMapID, 1)
		if base != mapsPath {
			call(path, original, 400)
			legacy := fmt.Sprintf(`{"revision":0,"title":"Plan","versionKey":"%s"}`, strings.Repeat("b", 64))
			call(base+"/"+id, legacy, 200)
		} else {
			call("/sync/mind-map", `{"device":"pc","document":{"id":"root","topic":"Original"}}`, 200)
			change = original
		}
		call(path, strings.Replace(change, `"folders":`, `"scene":"private","folders":`, 1), 400)
		call(path, strings.Replace(change, `"parentId":""`, `"parentId":"`+sub+`"`, 1), 400)
		for i := 0; i < 2; i++ {
			reply := call(path, change, 200)
			if reply.Conflict || reply.Tree.Revision != 1 || len(reply.Tree.Placements) != 1 {
				t.Fatal(base, reply)
			}
		}
		if !call(path, strings.Replace(change, "Trip", "Stale", 1), 200).Conflict {
			t.Fatal(base, "expected revision conflict")
		}
		user = other
		checkEmpty()
		user = owner
		list := call(base, "", 200)
		if list.Tree.Revision != 1 || list.Tree.Placements[0].ParentID != sub {
			t.Fatal(base, list.Tree)
		}
		if base == mapsPath {
			if len(list.Files) != 1 || list.Files[0].Revision != 1 || list.Tree.Placements[0].ID != legacyMapID {
				t.Fatal(list)
			}
		} else if len(list.Entries) != 1 || list.Entries[0].Revision != 1 || list.Entries[0].ID != id {
			t.Fatal(list)
		}
		updated := call(path, `{"revision":1,"folders":[],"placements":[]}`, 200)
		if updated.Tree.Revision != 2 || updated.Conflict || len(call(base, "", 200).Tree.Folders) > 0 {
			t.Fatal(base, updated)
		}
	}
}
