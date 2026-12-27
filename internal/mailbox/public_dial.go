package mailbox

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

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
		if !platform.PublicIP(ip) {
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
