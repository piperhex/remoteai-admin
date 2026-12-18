package content

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/piperhex/remoteai-admin/internal/telemetryguard"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func discoveryRouter(t *testing.T, deps *platform.Dependencies) *gin.Engine {
	t.Helper()
	guard, err := telemetryguard.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.Use(guard.Ingress(), platform.RequestBodyParser(telemetryguard.DiscoveryClicks,
		telemetryguard.GuestDiscoveryClicks))
	contract, err := platform.LoadContract()
	if err != nil {
		t.Fatal(err)
	}
	router.Use(contract.Middleware(deps))
	(&service{deps: deps, telemetry: guard}).analyticsRoutes(router)
	return router
}

func discoveryRequest(router http.Handler, path, body, token string) *httptest.ResponseRecorder {
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	return response
}

func discoveryAuth(c *gin.Context) (*platform.Principal, error) {
	switch c.GetHeader("Authorization") {
	case "reader":
		return &platform.Principal{ID: "reader", Permissions: []string{"admin.dashboard.read"}}, nil
	case "user":
		return &platform.Principal{ID: "user", Permissions: []string{"admin.telemetry.read"}}, nil
	}
	return nil, nil
}

func TestDiscoveryAccessAndValidation(t *testing.T) {
	router := discoveryRouter(t, &platform.Dependencies{Authenticate: discoveryAuth})
	const endpoint = telemetryguard.DiscoveryClicks
	for _, test := range []struct {
		path, body, token string
		status            int
	}{
		{endpoint, `{"card":"notes","platform":"windows"}`, "", 401},
		{discoveryDashboardPath, "", "", 401},
		{discoveryDashboardPath, "", "user", 403},
		{"/admin/api/dashboard/overview", "", "user", 403},
		{discoveryDashboardPath + "?days=365", "", "reader", 400},
		{discoveryDashboardPath + "?days=30.5", "", "reader", 400},
		{endpoint, `{"card":"notes","platform":"other"}`, "user", 400},
		{endpoint, `{"card":"pin","platform":"windows"}`, "user", 400},
		{endpoint, `{"card":"notes","platform":"ios","userId":"reader"}`, "user", 400},
		{endpoint, `{"card":"notes","platform":"ios","deviceId":"123"}`, "user", 400},
		{endpoint, `{"card":"notes","platform":"ios"}{}`, "user", 400},
		{endpoint, strings.Repeat("x", 4097), "user", 413},
		{endpoint, `{"card":"notes","platform":"ios"}`, "user", 503},
	} {
		result := discoveryRequest(router, test.path, test.body, test.token)
		if result.Code != test.status {
			t.Errorf("%s %s: %d, want %d (%s)", test.path, test.token, result.Code, test.status, result.Body)
		}
	}
}

func TestDiscoveryReportZeroFillsAndKeepsDistinctCounts(t *testing.T) {
	dates := []string{"2026-12-31", "2027-01-01"}
	result := buildDiscoveryReport([]discoveryReportRow{
		{Card: "notes", Platform: "ios", Clicks: 2, Users: 1},
		{Card: "notes", Platform: "web-mobile", Clicks: 1, Users: 1},
		{Card: "notes", Clicks: 3, Users: 1},
		{Card: "notes", Date: dates[1], Clicks: 3, Users: 1},
		{Clicks: 4, Users: 1},
	}, dates)
	notes := findDiscoveryCard(t, result, "notes")
	if result.Summary.Total.Users != 1 || result.Summary.Total.Clicks != 4 ||
		notes.Total.Users != 1 || len(notes.Total.Platforms) != 2 || notes.Total.Clicks != 3 ||
		notes.Daily[0].Date != dates[0] || notes.Daily[0].Clicks != 0 || notes.Daily[0].Platforms == nil ||
		notes.Daily[1].Users != 1 || notes.Daily[1].Clicks != 3 {
		t.Fatal(notes)
	}
}

func findDiscoveryCard(t *testing.T, report discoveryReport, card string) discoverySeries {
	t.Helper()
	for _, item := range report.Cards {
		if item.Card == card {
			return item
		}
	}
	t.Fatalf("missing card %s", card)
	return discoverySeries{}
}

func discoverySchema(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../sql/20261218-discovery-clicks.sql")
	if err != nil {
		t.Fatal(err)
	}
	embedded, err := os.ReadFile("../migrations/051_discovery_clicks.sql")
	if err != nil || !bytes.Equal(embedded, data) {
		t.Fatal("discovery installation and upgrade schemas must match", err)
	}
	return string(data)
}

func TestDiscoverySchema(t *testing.T) {
	discoverySchema(t)
}

func TestDiscoveryBeijingDaysAndLifetime(t *testing.T) {
	db := dashboardDatabase(t)
	schema := discoverySchema(t)
	if err := db.Exec(schema).Error; err != nil {
		t.Fatal(err)
	}
	now := parseStatisticsTime(t, "2027-01-01T02:00:00+08:00")
	midnight := statisticsDayStart(now)
	visitor := sha256.Sum256([]byte("one"))
	for _, row := range []struct {
		card, platform string
		at             time.Time
	}{
		{"notes", "ios", midnight.AddDate(0, 0, -95)},
		{"notes", "web-mobile", midnight.Add(-time.Microsecond)},
		{"notes", "windows", midnight},
		{"notes", "windows", now},
		{"notes", "web-desktop", now},
		{"boards", "android", now},
		{"boards", "android", midnight.AddDate(0, 0, 1)},
	} {
		if err := saveDiscoveryClick(db, discoveryClick{Card: row.card, Platform: row.platform}, visitor, row.at); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec(schema).Error; err != nil {
		t.Fatal(err)
	}
	for _, days := range []int{7, 30, 90} {
		checkDiscoveryDays(t, db, now, days)
	}
}

func checkDiscoveryDays(t *testing.T, db *gorm.DB, now time.Time, days int) {
	t.Helper()
	report, err := readDiscoveryReport(db, days, now)
	if err != nil {
		t.Fatal(err)
	}
	series := report.Summary
	today := series.Daily[days-1]
	yesterday := series.Daily[days-2]
	if len(series.Daily) != days || series.Total.Clicks != 6 || series.Total.Users != 1 ||
		today.Date != "2027-01-01" || today.Clicks != 4 || today.Users != 1 || len(today.Platforms) != 3 ||
		yesterday.Date != "2026-12-31" || yesterday.Clicks != 1 || yesterday.Users != 1 {
		t.Fatalf("%d: %+v, %+v, %+v", days, series.Total, today, yesterday)
	}
	notes := findDiscoveryCard(t, report, "notes")
	if notes.Total.Clicks != 5 || notes.Total.Users != 1 || len(notes.Total.Platforms) != 4 ||
		notes.Daily[days-1].Clicks != 3 || notes.Daily[days-1].Users != 1 {
		t.Fatal(notes.Total, notes.Daily[days-1])
	}
}

func TestDiscoveryAndLegacyHTTPContracts(t *testing.T) {
	db := dashboardDatabase(t)
	if err := db.Exec(`ALTER TABLE device_installations ADD COLUMN "appVersion" text`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(discoverySchema(t)).Error; err != nil {
		t.Fatal(err)
	}
	if os.Getenv("TELEMETRY_TEST_REDIS") != "127.0.0.1:16389" {
		t.Skip("requires dedicated local telemetry Redis")
	}
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:16389", DB: 14})
	t.Cleanup(func() { client.Close() })
	router := discoveryRouter(t, &platform.Dependencies{DB: db, Redis: client, Authenticate: discoveryAuth})
	device := strings.ToUpper(uuid.NewString())
	guest := `{"deviceId":"` + device + `","platform":"windows","card":"notes"}`
	first := `{"deviceId":"` + device + `","platform":"windows","eventType":"installation"}`
	for _, test := range []struct {
		path, body, token string
		status            int
	}{
		{telemetryguard.GuestDiscoveryClicks, "{}", "", 400},
		{telemetryguard.GuestDiscoveryClicks, strings.Replace(guest, device, uuid.Nil.String(), 1), "", 400},
		{telemetryguard.GuestDiscoveryClicks, strings.Replace(guest, device, "unregistered", 1), "", 400},
		{telemetryguard.GuestDiscoveryClicks, strings.Replace(guest, "windows", "unknown", 1), "", 400},
		{telemetryguard.GuestDiscoveryClicks, strings.Replace(guest, "notes", "pin", 1), "", 400},
		{telemetryguard.GuestDiscoveryClicks, guest, "", 204}, // Not registered yet.
		{"/telemetry/installations", first, "", 200},
		{"/telemetry/installations", strings.Replace(first, "installation", "activity", 1), "", 200},
		{telemetryguard.GuestDiscoveryClicks, guest, "", 204},
		{telemetryguard.GuestDiscoveryClicks, strings.Replace(guest, device, strings.ToLower(device), 1), "", 204},
		{telemetryguard.GuestDiscoveryClicks, strings.Replace(guest, "windows", "linux", 1), "", 204},
		{telemetryguard.DiscoveryClicks, `{"platform":"ios","card":"notes"}`, "user", 204},
		{telemetryguard.DiscoveryClicks, `{"platform":"web-mobile","card":"notes"}`, "user", 204},
		{telemetryguard.DiscoveryClicks, `{"platform":"android","card":"notes"}`, "reader", 204},
	} {
		response := discoveryRequest(router, test.path, test.body, test.token)
		if response.Code != test.status {
			t.Fatalf("POST %s %s: %d %s", test.path, test.body, response.Code, response.Body)
		}
	}
	checkDiscoveryHTTP(t, router, device)
}

func checkDiscoveryHTTP(t *testing.T, router http.Handler, device string) {
	t.Helper()
	response := discoveryRequest(router, discoveryDashboardPath, "", "reader")
	var data discoveryReport
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &data) != nil ||
		response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), "visitor") ||
		strings.Contains(response.Body.String(), strings.ToLower(device)) {
		t.Fatalf("invalid dashboard response: %d %s", response.Code, response.Body)
	}
	if len(data.Summary.Daily) != 30 || data.Summary.Total.Clicks != 5 || data.Summary.Total.Users != 3 ||
		len(data.Summary.Total.Platforms) != 4 || data.Summary.Daily[29].Users != 3 {
		t.Fatalf("incorrect totals: %+v", data.Summary.Total)
	}
	legacy := discoveryRequest(router, "/admin/api/dashboard/overview?days=7", "", "reader")
	if legacy.Code != 200 || !strings.Contains(legacy.Body.String(), `"dailyActiveUsers":1`) ||
		!strings.Contains(legacy.Body.String(), `"totalInstallations":1`) {
		t.Fatalf("legacy dashboard changed: %d %s", legacy.Code, legacy.Body)
	}
}
