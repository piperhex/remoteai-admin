package devices

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"golang.org/x/net/idna"
)

// Only advertise a URL chosen by the operator. Host and forwarded headers can be
// supplied by the requester and must never determine where callers send a key.
func (g *ControlGateway) advertiseWebhookBase(reply gin.H) {
	raw := strings.TrimSpace(g.service.deps.Config.Get("WEBHOOK_PUBLIC_BASE_URL", ""))
	if raw == "" {
		return // Existing installations use the signed-in service's public HTTPS base.
	}
	// An invalid explicit setting suppresses the address. Never echo it or silently
	// substitute a different host. Inbox management and key revocation still work.
	reply["publicBaseUrl"] = nil
	if base := publicWebhookBase(raw); base != "" {
		reply["publicBaseUrl"] = base
	}
}

func publicWebhookBase(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.ContainsAny(raw, "?#\\") ||
		strings.HasSuffix(u.Host, ":") || !webhookPublicHost(u.Hostname()) {
		return ""
	}
	if port := u.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return ""
		}
	}
	for _, segment := range strings.Split(u.EscapedPath(), "/") {
		part, err := url.PathUnescape(segment)
		if err != nil || part == "." || part == ".." || strings.ContainsAny(part, "/\\") ||
			strings.IndexFunc(part, unicode.IsControl) >= 0 {
			return ""
		}
	}
	return strings.TrimRight(u.String(), "/")
}

func webhookPublicHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return !ip.Is4In6() && platform.PublicIP(ip)
	}
	name, err := idna.Lookup.ToASCII(strings.TrimSuffix(host, "."))
	if err != nil || !strings.Contains(name, ".") || len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
	}
	for _, suffix := range []string{"localhost", "local", "lan", "internal", "home.arpa", "localdomain", "invalid"} {
		if name == suffix || strings.HasSuffix(name, "."+suffix) {
			return false
		}
	}
	// Reject non-canonical numeric forms that URL parsers can interpret as IP literals.
	last := name[strings.LastIndexByte(name, '.')+1:]
	return last != "" && last[0] >= 'a' && last[0] <= 'z'
}
