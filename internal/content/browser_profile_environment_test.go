package content

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"testing"
)

func TestBrowserProfileAccess(t *testing.T) {
	router := gin.New()
	service := &service{deps: &platform.Dependencies{}}
	service.browserAgentRoutes(router)
	for path, status := range map[string]int{"/browser-agents": 200, "/browser-profiles": 401, "/admin/api/browser-agents": 401} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status || (path == "/browser-agents" && w.Body.String() != `{"revision":0,"profiles":[]}`) {
			t.Fatal(path, w.Code, w.Body.String())
		}
		if path != "/admin/api/browser-agents" && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable profile response", path)
		}
	}
}

func TestBrowserProfileProxy(t *testing.T) {
	for _, endpoint := range []string{"", "http://proxy.example:80", "socks5://[::1]:1080"} {
		if !validProfileProxy(endpoint) {
			t.Fatal(endpoint)
		}
	}
	for _, endpoint := range []string{"http://user:pass@example.org:80", "file:///etc", "http://proxy:65536",
		"http://proxy", "socks5://proxy:1080/path", "http://proxy:80?", "http://proxy:80#frag"} {
		if validProfileProxy(endpoint) {
			t.Fatal(endpoint)
		}
	}
}

func TestBrowserProfileEnvironmentValidation(t *testing.T) {
	n := 8
	valid := browserProfileEnvironment{
		Desktop:  browserDeviceEnvironment{Platform: "Win32", Viewport: &browserViewport{1920, 1080, 1}},
		Mobile:   browserDeviceEnvironment{Viewport: &browserViewport{390, 844, 3}, HardwareConcurrency: &n},
		Language: "zh-Hans-CN", Timezone: "Asia/Shanghai", Storage: "isolated",
	}
	if !valid.valid() || !(browserProfileEnvironment{}).valid() {
		t.Fatal("valid environment or WebView defaults rejected")
	}
	for _, change := range []func(*browserProfileEnvironment){
		func(e *browserProfileEnvironment) { e.Language = "zh-CN\r\nX-Test: 1" },
		func(e *browserProfileEnvironment) { e.Timezone = "../zoneinfo" },
		func(e *browserProfileEnvironment) { e.Mobile.Platform = "bad\nvalue" },
		func(e *browserProfileEnvironment) { e.Mobile.Viewport = &browserViewport{390, -1, 3} },
		func(e *browserProfileEnvironment) { e.Desktop.Viewport = &browserViewport{1920, 1080, 15} },
		func(e *browserProfileEnvironment) { zero := 0; e.Desktop.HardwareConcurrency = &zero },
		func(e *browserProfileEnvironment) { e.Storage = "../other-profile" },
	} {
		input := valid
		change(&input)
		if input.valid() {
			t.Fatal("invalid profile option accepted")
		}
	}
}

func TestProfileCatalogPreservesLegacyEditsAndKeepsPublicResponseUAOnly(t *testing.T) {
	const id = "00112233-4455-6677-8899-aabbccddeeff"
	var profiles []browserProfile
	input := `[{"id":"` + id + `","name":"QA","desktop":"PC/1","mobile":"Phone/1","environment":{"language":"en-GB"}}]`
	if err := json.Unmarshal([]byte(input), &profiles); err != nil || !validBrowserProfiles(profiles) {
		t.Fatalf("invalid full profile: %v", err)
	}
	var settings browserAgentSettings
	settings.replaceProfiles(profiles)
	profiles[0].Environment = nil
	profiles[0].Desktop = "PC/2"
	settings.replaceProfiles(profiles)
	got := settings.catalog()
	if got.Revision != 2 || got.Profiles[0].Environment.Language != "en-GB" || got.Profiles[0].Desktop != "PC/2" {
		t.Fatal("legacy edit did not preserve environment")
	}
	public, err := json.Marshal(settings)
	if err != nil || bytes.Contains(public, []byte("en-GB")) || bytes.Contains(public, []byte("environment")) {
		t.Fatal("public catalog exposed administrator settings")
	}
	settings.replaceProfiles(nil)
	if len(settings.Environments) != 0 {
		t.Fatal("deleted profile left settings behind")
	}
}
