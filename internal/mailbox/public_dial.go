package mailbox

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"time"
)

// These special-use networks can pass IsGlobalUnicast, including transition ranges
// which can translate a globally shaped IPv6 address to a private IPv4 target.
var reservedMailNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"), netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("2620:4f:8000::/48"),
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func publicMailAddress(address netip.Addr) bool {
	ip := address.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return false
	}
	for _, prefix := range reservedMailNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

type lookupAddresses func(context.Context, string, string) ([]netip.Addr, error)
type dialAddress func(context.Context, string, string) (net.Conn, error)

func dialPublicMail(ctx context.Context, endpoint mailEndpoint, lookup lookupAddresses, dial dialAddress) (net.Conn, error) {
	// Resolve the absolute name once for this connection. Never hand the hostname back
	// to a dialer: a changing DNS answer must not redirect the socket after validation.
	ips, err := lookup(ctx, "ip", endpoint.host+".")
	if err != nil || len(ips) == 0 {
		return nil, unavailable()
	}
	for _, ip := range ips {
		if !publicMailAddress(ip) {
			return nil, invalid()
		}
	}
	for _, ip := range ips {
		if ctx.Err() != nil {
			break
		}
		addr := net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(endpoint.port))
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := dial(attempt, "tcp", addr)
		cancel()
		if err == nil {
			return conn, nil
		}
	}
	return nil, unavailable()
}
