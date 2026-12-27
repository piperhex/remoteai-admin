package platform

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type syncTraceKey struct{}

// SyncTrace belongs to the request handler. Only synchronous stage boundaries
// update it, so cancellation needs no watcher goroutine or logging of payloads.
type SyncTrace struct {
	request                    context.Context
	started, entered, observed time.Time
	stage, accountTransaction  string
	interruption               error
	requestEnded               bool
}

// TrackSyncRequest runs outside the parser and response writer so an interrupted
// upload or a disconnect after commit is visible even if the handler succeeds.
func TrackSyncRequest(c *gin.Context) {
	if !strings.HasPrefix(c.FullPath(), "/sync/") {
		c.Next()
		return
	}
	now := time.Now()
	trace := &SyncTrace{request: c.Request.Context(), started: now, entered: now, stage: "request_body"}
	c.Request = c.Request.WithContext(context.WithValue(trace.request, syncTraceKey{}, trace))
	c.Next()
	trace.capture(trace.request.Err())
	if trace.interruption != nil {
		trace.log(c)
	}
}

// SyncRequest returns a nil-safe trace for the current sync handler.
func SyncRequest(ctx context.Context) *SyncTrace {
	trace, _ := ctx.Value(syncTraceKey{}).(*SyncTrace)
	return trace
}

// Stage uses fixed operation names. Keep the first observed interruption stage
// even when an in-flight database write finishes after a disconnect.
func (trace *SyncTrace) Stage(stage string) {
	if trace == nil || trace.interruption != nil || trace.capture(trace.request.Err()) {
		return
	}
	trace.stage, trace.entered = stage, time.Now()
}

// AccountTransaction records the outcome independently of the HTTP connection.
func (trace *SyncTrace) AccountTransaction(committed bool) {
	if trace == nil {
		return
	}
	trace.accountTransaction = "unconfirmed"
	if committed {
		trace.accountTransaction = "committed"
	}
}

func (trace *SyncTrace) capture(err error) bool {
	if trace == nil || err == nil {
		return false
	}
	var interruption error
	switch {
	case errors.Is(err, context.Canceled):
		interruption = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		interruption = context.DeadlineExceeded
	default:
		return false
	}
	if trace.interruption == nil {
		trace.interruption, trace.observed = interruption, time.Now()
		trace.requestEnded = trace.request.Err() != nil
	}
	return true
}

func (trace *SyncTrace) log(c *gin.Context) {
	level, source := slog.LevelError, "operation"
	if trace.requestEnded {
		level, source = slog.LevelInfo, "request"
	}
	message := "sync request canceled"
	if trace.interruption == context.DeadlineExceeded {
		message = "sync request deadline exceeded"
		if trace.requestEnded {
			level = slog.LevelWarn
		}
	}
	logger := slog.Default()
	if trace.accountTransaction != "" {
		logger = logger.With("account_transaction", trace.accountTransaction)
	}
	logger.Log(trace.request, level, message, "method", c.Request.Method, "path", c.FullPath(),
		"stage", trace.stage, "scope", source, "status", c.Writer.Status(), "error", trace.interruption,
		"elapsed_ms", float64(trace.observed.Sub(trace.started).Microseconds())/1000,
		"stage_ms", float64(trace.observed.Sub(trace.entered).Microseconds())/1000)
}
