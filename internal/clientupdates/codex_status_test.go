package clientupdates

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type statusTransport func(*http.Request) (*http.Response, error)

func (f statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestStatusCacheSharesReadsAndHonorsComponentIDs(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: statusTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if req.URL.String() != codexComponentsURL || req.Header.Get("Authorization") != "" {
			t.Error("unexpected request")
		}
		body := `{"components":[{"name":"Codex API","status":"operational"},
		  {"id":"01KMP3KP5MGE23B80K1EK4S8PV","status":"major_outage"},
		  {"name":"CLI","status":"operational"}]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	var cache statusCache
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() {
			status, next, err := cache.read(t.Context(), client)
			if err != nil || next != time.Minute || status != (codexHealth{"disrupted", "operational"}) {
				t.Errorf("unexpected result %v %v %v", status, next, err)
			}
		})
	}
	group.Wait()
	if calls.Load() != 1 {
		t.Fatalf("made %d upstream requests", calls.Load())
	}
}

func TestCodexStatusRejectsInvalidResponses(t *testing.T) {
	for _, body := range []string{"{}", "invalid", strings.Repeat(" ", maxComponentsBytes) + `{"components":[]}`} {
		client := &http.Client{Transport: statusTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		if _, err := fetchCodexStatus(context.Background(), client); err == nil {
			t.Error("accepted invalid response")
		}
		var cache statusCache
		value, _, err := cache.read(t.Context(), client)
		if err != nil || value != (codexHealth{"unknown", "unknown"}) {
			t.Error("unavailable status must not imply healthy services")
		}
	}
}
