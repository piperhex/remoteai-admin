package clientupdates

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	codexComponentsURL = "https://status.openai.com/api/v2/components.json"
	codexStatusPeriod  = time.Minute
	maxComponentsBytes = 1 << 20
)

type codexComponent struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type codexHealth struct {
	API string `json:"api"`
	CLI string `json:"cli"`
}

// Keep the same component IDs and legacy name fallback as the native status reader.
func healthOf(components []codexComponent, id, name string) string {
	var status string
	for _, component := range components {
		if component.ID == id {
			status = component.Status
			break
		}
		if status == "" && component.Name == name {
			status = component.Status
		}
	}
	switch status {
	case "operational":
		return "operational"
	case "degraded_performance", "partial_outage", "major_outage", "under_maintenance":
		return "disrupted"
	default:
		return "unknown"
	}
}

func fetchCodexStatus(ctx context.Context, client *http.Client) (codexHealth, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, codexComponentsURL, nil)
	if err != nil {
		return codexHealth{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return codexHealth{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return codexHealth{}, errors.New("status service unavailable")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxComponentsBytes+1))
	if err != nil || len(body) > maxComponentsBytes {
		return codexHealth{}, errors.New("invalid status response size")
	}
	var result struct {
		Components []codexComponent `json:"components"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Components == nil {
		return codexHealth{}, errors.New("invalid status response")
	}
	return codexHealth{
		API: healthOf(result.Components, "01KMP3KP5MGE23B80K1EK4S8PV", "Codex API"),
		CLI: healthOf(result.Components, "01KMKFAMWKNQ84Z1766MV08ZDE", "CLI"),
	}, nil
}

type statusCache struct {
	group  singleflight.Group
	mu     sync.Mutex
	next   time.Time
	health codexHealth
}

// A burst of new subscribers must not fan out to the public status service. Cache failures as
// unknown as well. Each waiter can disconnect independently of the single bounded upstream read.
func (cache *statusCache) read(ctx context.Context, client *http.Client) (any, time.Duration, error) {
	done := cache.group.DoChan("components", func() (any, error) {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if time.Now().Before(cache.next) {
			return cache.health, nil
		}
		value, err := fetchCodexStatus(context.WithoutCancel(ctx), client)
		if err != nil {
			value = codexHealth{API: "unknown", CLI: "unknown"}
		}
		cache.health, cache.next = value, time.Now().Add(codexStatusPeriod)
		return value, nil
	})
	select {
	case <-ctx.Done():
		return nil, codexStatusPeriod, ctx.Err()
	case result := <-done:
		return result.Val, codexStatusPeriod, result.Err
	}
}

var codexStatusCache statusCache
var statusClient = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func readCodexStatus(ctx context.Context) (any, time.Duration, error) {
	return codexStatusCache.read(ctx, statusClient)
}
