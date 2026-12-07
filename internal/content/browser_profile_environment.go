package content

import (
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Validate IANA zones even in images without a system zoneinfo database.

	"golang.org/x/text/language"
)

// Missing settings inherit the device's WebView defaults.
type browserDeviceEnvironment struct {
	Platform            string           `json:"platform,omitempty"`
	Viewport            *browserViewport `json:"viewport,omitempty"`
	Touch               *bool            `json:"touch,omitempty"`
	HardwareConcurrency *int             `json:"hardwareConcurrency,omitempty"`
}

type browserViewport struct {
	Width  int     `json:"width"`
	Height int     `json:"height"`
	DPR    float64 `json:"dpr,omitempty"`
}

type browserProfileEnvironment struct {
	Desktop  browserDeviceEnvironment `json:"desktop"`
	Mobile   browserDeviceEnvironment `json:"mobile"`
	Language string                   `json:"language,omitempty"`
	Timezone string                   `json:"timezone,omitempty"`
	Storage  string                   `json:"storage,omitempty"`
	Proxy    string                   `json:"proxy,omitempty"`
}

var dnsLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

// An endpoint only. Never accept credentials, PAC scripts, URL parameters or browser flags.
func validProfileProxy(endpoint string) bool {
	if endpoint == "" {
		return true
	}
	u, err := url.Parse(endpoint)
	if err != nil || len(endpoint) > 300 || (u.Scheme != "http" && u.Scheme != "socks5") ||
		u.User != nil || endpoint != u.Scheme+"://"+u.Host || len(u.Hostname()) > 253 {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return false
	}
	if net.ParseIP(u.Hostname()) != nil {
		return true
	}
	for _, label := range strings.Split(u.Hostname(), ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (d browserDeviceEnvironment) valid() bool {
	if d.Platform != "" && (len(d.Platform) > 80 || !validAgentHeader(d.Platform)) {
		return false
	}
	if n := d.HardwareConcurrency; n != nil && (*n < 1 || *n > 256) {
		return false
	}
	v := d.Viewport
	if v == nil {
		return true
	}
	validSize := (v.Width == 0 && v.Height == 0) ||
		(v.Width >= 1 && v.Width <= 16384 && v.Height >= 1 && v.Height <= 16384)
	return validSize && (v.DPR == 0 || (v.DPR >= 0.25 && v.DPR <= 8))
}

func (e browserProfileEnvironment) valid() bool {
	if !e.Desktop.valid() || !e.Mobile.valid() || !validProfileProxy(e.Proxy) {
		return false
	}
	switch e.Storage {
	case "", "shared", "isolated", "temporary":
	default:
		return false
	}
	if e.Language != "" {
		if len(e.Language) > 64 || strings.Contains(e.Language, "_") {
			return false
		}
		if _, err := language.Parse(e.Language); err != nil {
			return false
		}
	}
	if e.Timezone == "" {
		return true
	}
	if len(e.Timezone) > 128 || e.Timezone == "Local" {
		return false
	}
	_, err := time.LoadLocation(e.Timezone)
	return err == nil
}
