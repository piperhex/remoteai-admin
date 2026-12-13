package accounts

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestMindMapAuthentication(t *testing.T) {
	engine := gin.New()
	if err := Register(engine, &platform.Dependencies{}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/mind-maps", "/api/v1/mind-maps/main",
		"/api/v1/mind-maps/" + newID(), "/sync/mind-map", "/sync/mind-map/limits"} {
		method := http.MethodPut
		if path == "/api/v1/mind-maps" || path == "/sync/mind-map/limits" {
			method = http.MethodGet
		}
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s returned %d", path, recorder.Code)
		}
	}
}

func TestMindMapHTTPVersions(t *testing.T) {
	owner := newID()
	test := newMapTestService(t, owner)
	test.s.deps.Authenticate = func(*gin.Context) (*platform.Principal, error) {
		return &platform.Principal{ID: owner}, nil
	}
	engine := gin.New()
	if err := Register(engine, test.s.deps); err != nil {
		t.Fatal(err)
	}
	call := func(path, body string, code int) string {
		t.Helper()
		method := http.MethodPut
		if body == "" {
			method = http.MethodGet
		}
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
		if recorder.Code != code || recorder.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(path, recorder.Code, recorder.Body.String())
		}
		return recorder.Body.String()
	}
	const path = "/api/v1/mind-maps"
	const legacy = `{"device":"pc","document":{"id":"root","topic":"Legacy"}}`
	const request = `{"device":"pc","name":"Plan","document":{"id":"root","topic":"Versioned"}}`
	call("/sync/mind-map", legacy, 200)
	call("/sync/mind-map", request, 400)
	call(path+"/bad", request, 400)
	call(path+"/"+newID(), request, 200)
	list := call(path, "", 200)
	if !strings.Contains(list, "Plan") || !strings.Contains(list, `"id":"main"`) || strings.Contains(list, "document") {
		t.Fatal(list)
	}
	if result := call(path+"/main", `{"device":"pc"}`, 200); !strings.Contains(result, "Legacy") {
		t.Fatal(result)
	}
}
