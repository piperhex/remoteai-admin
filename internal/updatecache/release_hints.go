package updatecache

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

const (
	codexReleaseAPI = "https://api.github.com/repos/openai/codex/releases/latest"
	chatGPTCDN      = "https://persistent.oaistatic.com/codex-app-prod/"
	chatGPTManifest = chatGPTCDN + "windows-release.json"
)

// These feeds contain metadata only. Each fixed upstream has an independent
// deadline and cache. A failed read cannot stall or clear the other sources.
type releaseHints struct {
	client  *http.Client
	changed func()
	mu      sync.Mutex
	workers sync.WaitGroup
	values  platform.JSON
	next    map[string]time.Time
}

func (h *releaseHints) snapshot(ctx context.Context, desktop, native *cache) platform.JSON {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.values == nil {
		h.values = platform.JSON{}
		h.next = map[string]time.Time{}
	}
	result := platform.JSON{"desktop": desktop.latestVersion(), "native": native.latestVersion()}
	for key, value := range h.values {
		result[key] = value
	}
	if ctx.Err() != nil {
		return result
	}
	if desktop.root == "" {
		h.schedule(ctx, "desktop", releaseAPI, refreshInterval)
		h.schedule(ctx, "native", nativeReleaseAPI, refreshInterval)
	}
	h.schedule(ctx, "codexCli", codexReleaseAPI, 30*time.Minute)
	h.schedule(ctx, "chatGptWindows", chatGPTManifest, 5*time.Minute)
	return result
}

func (h *releaseHints) schedule(ctx context.Context, key, endpoint string, period time.Duration) {
	if time.Now().Before(h.next[key]) {
		return
	}
	h.next[key] = time.Now().Add(period)
	h.workers.Go(func() {
		readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		value := h.read(readCtx, endpoint)
		h.mu.Lock()
		changed := value != nil && !reflect.DeepEqual(h.values[key], value)
		if changed {
			h.values[key] = value
		} else if value == nil {
			h.next[key] = time.Now().Add(5 * time.Minute)
		}
		h.mu.Unlock()
		if changed {
			h.changed()
		}
	})
}

// Called after context cancellation. Synchronize with a snapshot admitted
// just before cancellation so no new workers can be started during Wait.
func (h *releaseHints) wait() {
	h.mu.Lock()
	h.mu.Unlock()
	h.workers.Wait()
}

func (h *releaseHints) read(ctx context.Context, endpoint string) any {
	switch endpoint {
	case releaseAPI, nativeReleaseAPI:
		versions, err := (&cache{client: h.client, catalogURL: endpoint}).catalog(ctx)
		if err != nil {
			return nil
		}
		return versions[0].Tag
	case codexReleaseAPI, chatGPTManifest:
	default:
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "RemoteAI-UpdateCache")
	resp, err := h.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil || len(data) > maxCatalogBytes {
		return nil
	}
	if endpoint == codexReleaseAPI {
		var value release
		if json.Unmarshal(data, &value) != nil || value.Draft || value.Prerelease ||
			!strings.HasPrefix(value.Tag, "rust-v") || versionParts(strings.TrimPrefix(value.Tag, "rust-")) == nil {
			return nil
		}
		return value.Tag
	}
	return windowsManifest(data)
}

type windowsPackage struct {
	Architecture string `json:"architecture"`
	DownloadURL  string `json:"downloadUrl"`
}

type windowsRelease struct {
	Schema   int              `json:"schemaVersion"`
	Identity string           `json:"packageIdentity,omitempty"`
	Version  string           `json:"packageVersion"`
	Packages []windowsPackage `json:"packages"`
}

var msixVersion = regexp.MustCompile(`^[0-9]{1,5}(\.[0-9]{1,5}){3}$`)

// Mirror the desktop installer's exact package identity, version and URL
// restrictions. Never send an arbitrary upstream URL or an unrecognized field.
func windowsManifest(data []byte) any {
	var value windowsRelease
	if json.Unmarshal(data, &value) != nil || value.Schema != 1 ||
		(value.Identity != "" && value.Identity != "OpenAI.Codex") || !msixVersion.MatchString(value.Version) {
		return nil
	}
	for part := range strings.SplitSeq(value.Version, ".") {
		if _, err := strconv.ParseUint(part, 10, 16); err != nil {
			return nil
		}
	}
	valid := []windowsPackage{}
	seen := map[string]bool{}
	for _, file := range value.Packages {
		arch := file.Architecture
		if arch != "x64" && arch != "arm64" {
			continue
		}
		if seen[arch] || file.DownloadURL != chatGPTCDN+"releases/"+value.Version+"/ChatGPT-"+arch+".msix" {
			return nil
		}
		seen[arch] = true
		valid = append(valid, file)
	}
	if len(valid) == 0 {
		return nil
	}
	value.Packages = valid
	return value
}
