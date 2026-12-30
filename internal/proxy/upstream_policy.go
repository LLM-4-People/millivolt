package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"syscall"
)

// errPrivateUpstreamDestination is the shared sentinel for a rejected
// non-public upstream destination. The routing boundary uses it for literal
// private hosts and the upstream dialer uses it after DNS resolution, so a
// hostname cannot rebind to loopback after validation.
var errPrivateUpstreamDestination = errors.New("upstream destination is a private or local address")

// upstreamPrivatePolicyKey carries one target's resolved permission to reach
// non-public destinations through the shared upstream transports. The zero
// value is deny, so a request context without the marker stays protected.
type upstreamPrivatePolicyKey struct{}

func withUpstreamPrivatePolicy(ctx context.Context, allow bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, upstreamPrivatePolicyKey{}, allow)
}

func upstreamPrivateAllowed(ctx context.Context) bool {
	allow, _ := ctx.Value(upstreamPrivatePolicyKey{}).(bool)
	return allow
}

// isPrivateUpstreamHost reports whether a host string is a localhost name or a
// literal non-public IP. Hostnames that only resolve to a non-public address
// are caught by the dialer; this boundary check catches literal forms without
// doing DNS work on every request.
func isPrivateUpstreamHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	return !isPublicDestination(addr)
}

// nonPublicDestinationPrefixes covers special-purpose ranges that netip's
// IsGlobalUnicast/IsPrivate predicates do not classify as non-public but that
// still do not belong to an arbitrary inference caller.
var nonPublicDestinationPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved
	netip.MustParsePrefix("fec0::/10"),       // deprecated site-local
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
}

// isPublicDestination reports whether addr is a globally routable unicast
// destination that an unprivileged inference caller may target by default.
func isPublicDestination(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return false
	}
	for _, prefix := range nonPublicDestinationPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// privateDestinationControl is the socket-level half of the SSRF guard. It
// runs after DNS resolution and before connect, so the address actually dialed
// is checked even if a hostname rebinds between routing validation and dial.
// The standard dialer keeps its Happy Eyeballs behavior for dual-stack hosts.
func privateDestinationControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errPrivateUpstreamDestination
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !isPublicDestination(ip) {
		return errPrivateUpstreamDestination
	}
	return nil
}

// guardedDialContext returns a DialContext that refuses non-public resolved
// destinations unless the request context explicitly permits them. The
// guarded clone owns the Control check; the base dialer remains the explicit
// allow-private path.
func guardedDialContext(base *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	guarded := *base
	guarded.Control = privateDestinationControl
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if upstreamPrivateAllowed(ctx) {
			return base.DialContext(ctx, network, addr)
		}
		return guarded.DialContext(ctx, network, addr)
	}
}

func privateBaseURLError(baseURL string) error {
	return fmt.Errorf("base URL %q targets a private or local address; set allowed_base_urls or allow_private_base_urls to permit it", clientEcho(baseURL))
}
