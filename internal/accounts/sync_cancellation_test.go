package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

func TestAccountSyncCanceledDuringWriteReportsActualCommit(t *testing.T) {
	for _, test := range []struct {
		outcome string
		status  int
		rows    int64
	}{
		{"committed", http.StatusOK, 1},
		{"unconfirmed", http.StatusInternalServerError, 0},
	} {
		t.Run(test.outcome, func(t *testing.T) {
			s, store, owner := batchFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// Disconnect between INSERT and COMMIT, then allow the transaction to finish or fail.
			disconnect := func(tx *gorm.DB) {
				cancel()
				if test.rows == 0 {
					tx.AddError(context.Canceled)
				}
			}
			if err := store.DB.Callback().Create().After("gorm:create").Register("test:disconnect", disconnect); err != nil {
				t.Fatal(err)
			}
			response, event := interruptedUpload(t, ctx, s, owner)
			if response.Code != test.status || ctx.Err() != context.Canceled {
				t.Fatalf("status=%d cancellation=%v", response.Code, ctx.Err())
			}
			var rows int64
			query := store.DB.Model(&account{}).Where(`"ownerId"=? AND "accountId"=?`, owner, "fixture-account")
			if err := query.Count(&rows).Error; err != nil || rows != test.rows {
				t.Fatalf("saved accounts=%d, want %d: %v", rows, test.rows, err)
			}
			if event["stage"] != "account_write" || event["account_transaction"] != test.outcome ||
				event["scope"] != "request" {
				t.Fatalf("incorrect sync cancellation: %v", event)
			}
		})
	}
}

func interruptedUpload(t *testing.T, ctx context.Context, s *service, owner string) (
	*httptest.ResponseRecorder, platform.JSON,
) {
	t.Helper()
	contract, err := platform.LoadContract()
	if err != nil {
		t.Fatal(err)
	}
	s.deps.Authenticate = func(*gin.Context) (*platform.Principal, error) {
		return &platform.Principal{ID: owner, Permissions: []string{"self.accounts.write"}}, nil
	}
	router := gin.New()
	router.Use(platform.TrackSyncRequest, platform.RequestBodyParser(), contract.Middleware(s.deps))
	s.registerSync(router.Group("/sync", s.deps.RequireAuth()))
	payload, err := json.Marshal(accountFixture())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/sync/accounts/fixture-account", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	var event platform.JSON
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatalf("expected one cancellation log for HTTP %d: %v", response.Code, err)
	}
	for _, secret := range []string{owner, "fixture-account", "fixture@example.test", "opaque"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("account details entered cancellation log")
		}
	}
	return response, event
}
