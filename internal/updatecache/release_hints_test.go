package updatecache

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

const validWindowsManifest = `{"schemaVersion":1,"packageIdentity":"OpenAI.Codex","packageVersion":"1.2.3.4","packages":[{"architecture":"x64","downloadUrl":"https://persistent.oaistatic.com/codex-app-prod/releases/1.2.3.4/ChatGPT-x64.msix"}]}`

func TestReleaseHintsShareMetadataWithoutFetchingPackages(t *testing.T) {
	var requests, changes atomic.Int32
	var fail atomic.Bool
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := releaseHints{changed: func() { changes.Add(1) }, client: &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		var body string
		switch r.URL.String() {
		case releaseAPI:
			body = `[{"tag_name":"v1.0.0"},{"tag_name":"v2.0.0","prerelease":true}]`
		case nativeReleaseAPI:
			body = `[{"tag_name":"v1.1.0"}]`
		case codexReleaseAPI:
			body = `{"tag_name":"rust-v0.161.0"}`
		case chatGPTManifest:
			body = validWindowsManifest
		default:
			t.Error("unexpected package request")
		}
		if fail.Load() {
			body = `{"tag_name":"rust-v0.162.0","draft":true}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	desktop, native := &cache{}, &cache{}
	var readers sync.WaitGroup
	for range 30 {
		readers.Go(func() { h.snapshot(ctx, desktop, native) })
	}
	readers.Wait()
	h.wait()
	view := h.snapshot(ctx, desktop, native)
	if requests.Load() != 4 || changes.Load() != 4 || view["desktop"] != "v1.0.0" || view["native"] != "v1.1.0" ||
		view["codexCli"] != "rust-v0.161.0" || view["chatGptWindows"].(windowsRelease).Version != "1.2.3.4" {
		t.Fatalf("unexpected release view %v (%d requests, %d changes)", view, requests.Load(), changes.Load())
	}
	fail.Store(true)
	h.next["codexCli"] = time.Time{}
	h.snapshot(ctx, desktop, native)
	h.wait()
	if requests.Load() != 5 || changes.Load() != 4 || h.snapshot(ctx, desktop, native)["codexCli"] != "rust-v0.161.0" {
		t.Fatal("failure did not retain last valid release")
	}
	cancel()
	clear(h.next)
	h.snapshot(ctx, desktop, native)
	h.wait()
	if requests.Load() != 5 {
		t.Fatal("shutdown started an extra read")
	}
}

func TestReleaseHintsKeepLocalTagsWhileExternalReadBlocked(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := releaseHints{client: &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		if endpoint := r.URL.String(); endpoint != codexReleaseAPI && endpoint != chatGPTManifest {
			t.Errorf("unexpected request %q", endpoint)
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}}
	view := h.snapshot(ctx, &cache{root: "cache", latest: "v2.3.0"}, &cache{root: "cache", latest: "v2.4.0"})
	if view["desktop"] != "v2.3.0" || view["native"] != "v2.4.0" {
		t.Fatal("scheduled release tags missing")
	}
	cancel()
	h.wait()
}

func TestReleaseHintsRejectUntrustedManifest(t *testing.T) {
	for _, bad := range []string{
		strings.ReplaceAll(validWindowsManifest, "oaistatic.com", "example.net"),
		strings.ReplaceAll(validWindowsManifest, "OpenAI.Codex", "Other"),
		strings.ReplaceAll(validWindowsManifest, "1.2.3.4", "1.2.3.65536"),
		strings.ReplaceAll(validWindowsManifest, "x64", "x86"),
		strings.ReplaceAll(validWindowsManifest, "ChatGPT-x64", "ChatGPT-arm64"),
		strings.ReplaceAll(validWindowsManifest, ".msix", ".msix?ref=1"),
	} {
		if windowsManifest([]byte(bad)) != nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
