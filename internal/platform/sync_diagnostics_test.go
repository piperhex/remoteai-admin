package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func captureSyncLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func checkSyncLog(t *testing.T, logs *bytes.Buffer, expected JSON) {
	t.Helper()
	var event JSON
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatalf("want exactly one log event: %v: %s", err, logs)
	}
	if strings.Contains(logs.String(), "private-marker") {
		t.Fatal("sync diagnostic leaked private request or error data")
	}
	for key, value := range expected {
		if event[key] != value {
			t.Errorf("%s=%v, want %v: %s", key, event[key], value, logs)
		}
	}
	elapsed, ok := event["elapsed_ms"].(float64)
	stage, valid := event["stage_ms"].(float64)
	if !ok || !valid || stage < 0 || elapsed < stage {
		t.Fatalf("invalid timing: %s", logs)
	}
}

func TestSyncCancellationDuringContractAuthentication(t *testing.T) {
	logs := captureSyncLogs(t)
	contract, err := LoadContract()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deps := &Dependencies{Authenticate: func(c *gin.Context) (*Principal, error) {
		cancel()
		return nil, fmt.Errorf("private-marker: %w", c.Request.Context().Err())
	}}
	router := gin.New()
	router.Use(TrackSyncRequest, RequestBodyParser(), contract.Middleware(deps))
	router.PUT("/sync/accounts/:id", func(*gin.Context) { t.Fatal("canceled auth reached handler") })
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/sync/accounts/private-marker?q=private-marker",
		strings.NewReader(`{"auth":{"token":"private-marker"}}`))
	req.Header.Set("Authorization", "Bearer private-marker")
	req.Header.Set("X-Device-Id", "private-marker")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != 500 || !strings.Contains(response.Body.String(), "Internal server error") ||
		strings.Contains(response.Body.String(), "private-marker") {
		t.Fatalf("unexpected error response: %d %s", response.Code, response.Body)
	}
	checkSyncLog(t, logs, JSON{"msg": "sync request canceled", "level": "INFO", "error": "context canceled",
		"method": "PUT", "path": "/sync/accounts/:id", "stage": "authentication",
		"scope": "request", "status": float64(500)})
}

func TestSyncRequestDeadlineDuringBodyParsing(t *testing.T) {
	logs := captureSyncLogs(t)
	router := gin.New()
	router.Use(TrackSyncRequest, RequestBodyParser())
	router.PUT("/sync/accounts", func(*gin.Context) { t.Fatal("malformed upload reached handler") })
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	request := httptest.NewRequestWithContext(ctx, http.MethodPut, "/sync/accounts", strings.NewReader("{"))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), request)
	checkSyncLog(t, logs, JSON{"msg": "sync request deadline exceeded", "level": "WARN",
		"stage": "request_body", "scope": "request", "status": float64(404)})
}

func TestSyncOperationInterruptionWithLiveRequest(t *testing.T) {
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(failure.Error(), func(t *testing.T) {
			logs := captureSyncLogs(t)
			router := gin.New()
			router.Use(TrackSyncRequest)
			router.GET("/sync/providers", func(c *gin.Context) {
				SyncRequest(c.Request.Context()).Stage("auth_permissions")
				Respond(c, nil, fmt.Errorf("private-marker: %w", failure))
			})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/sync/providers", nil))
			message := "sync request canceled"
			if failure == context.DeadlineExceeded {
				message = "sync request deadline exceeded"
			}
			checkSyncLog(t, logs, JSON{"msg": message, "level": "ERROR", "scope": "operation",
				"stage": "auth_permissions", "status": float64(500)})
		})
	}
}

func TestSyncDiagnosticsPreserveOrdinaryRequestLogs(t *testing.T) {
	logs := captureSyncLogs(t)
	router := gin.New()
	router.Use(TrackSyncRequest)
	router.GET("/sync/accounts", func(c *gin.Context) { Respond(c, JSON{"ok": true}, nil) })
	router.GET("/sync/failure", func(c *gin.Context) { Respond(c, nil, errors.New("ordinary failure")) })
	router.GET("/other", func(c *gin.Context) { Respond(c, nil, context.Canceled) })
	router.GET("/lounge/socket", func(c *gin.Context) { Respond(c, nil, context.Canceled) })
	for _, route := range []string{"/sync/accounts", "/lounge/socket", "/sync/failure", "/other"} {
		logs.Reset()
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, route, nil))
		if route == "/sync/accounts" || route == "/lounge/socket" {
			if logs.Len() != 0 {
				t.Fatalf("unexpected log for %s", route)
			}
			continue
		}
		var event JSON
		if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event["msg"] != "request failed" {
			t.Fatalf("missing ordinary failure for %s: %v %s", route, err, logs)
		}
	}
}
