package mailbox

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestMailServerSettings(t *testing.T) {
	const password = " pASScode "
	for _, ports := range [][2]int{{imapUpgrade, smtpTLS}, {imapTLS, smtpUpgrade}} {
		servers := &mailServers{" Mail.Example.COM. ", ports[0], "邮件.example.org", ports[1]}
		input := credentials{Provider: "other", AuthMethod: appPassword, AuthorizationCode: password, Servers: servers}
		got, err := input.password()
		if err != nil || got.secret != password || got.servers.IMAPHost != "mail.example.com" ||
			!strings.HasPrefix(got.servers.SMTPHost, "xn--") {
			t.Fatal("expected normalized host names and exact password")
		}
	}
	for _, v := range []string{"https://mail.example.org", "mail.example.org:993", "localhost", "127.0.0.1",
		"[::1]", "mail.example.org/path", "a..example.org", "-bad.example.org", "user@mail.example.org"} {
		if _, err := canonicalMailHost(v); err == nil {
			t.Errorf("unexpected mail server %q", v)
		}
	}
	if (*mailServers)(nil).validateFor("other") == nil {
		t.Fatal("accepted missing servers")
	}
	for _, ports := range [][2]int{{993, 25}, {110, 587}, {465, 993}} {
		servers := &mailServers{"imap.example.org", ports[0], "smtp.example.org", ports[1]}
		if servers.validateFor("other") == nil {
			t.Fatal("unexpected ports", ports)
		}
	}
	if (&mailServers{"imap.example.org", 993, "smtp.example.org", 465}).validateFor("qq") == nil {
		t.Fatal("preconfigured provider accepted replacement servers")
	}
}

func TestPublicMailAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "192.168.10.2", "169.254.169.254", "::ffff:10.1.2.3", "::1",
		"fe80::2", "fd01::1", "198.18.1.1", "100.72.1.1", "255.255.255.255", "64:ff9b::7f00:1",
		"2002:7f00:1::", "2001:db8::1", "2001::100", "240.0.0.1", "0.1.2.3", "ff02::1"} {
		if platform.PublicIP(netip.MustParseAddr(addr)) {
			t.Error("non-public mail address", addr)
		}
	}
	for _, addr := range []string{"8.8.8.8", "2001:4860:4860::8888"} {
		if !platform.PublicIP(netip.MustParseAddr(addr)) {
			t.Error("public address rejected", addr)
		}
	}
}

func TestPublicMailDialPinsCheckedAddress(t *testing.T) {
	server := mailEndpoint{"mail.example.org", imapTLS, true}
	addresses := []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("fd00::1234")}
	calls := 0
	lookup := func(_ context.Context, network, name string) ([]netip.Addr, error) {
		calls++
		if network != "ip" || name != server.host+"." {
			t.Fatal("wrong or relative lookup", name)
		}
		return addresses, nil
	}
	var targets []string
	dial := func(_ context.Context, _, target string) (net.Conn, error) {
		targets = append(targets, target)
		return nil, nil
	}
	if _, err := dialPublicMail(t.Context(), server, lookup, dial); err == nil || len(targets) != 0 {
		t.Fatal("mixed public/private answer must not open a socket")
	}
	addresses = addresses[:1]
	if _, err := dialPublicMail(t.Context(), server, lookup, dial); err != nil ||
		!slices.Equal(targets, []string{"8.8.8.8:993"}) || calls != 2 {
		t.Fatal("expected exactly one lookup per connection and a numeric dial", targets)
	}
}
