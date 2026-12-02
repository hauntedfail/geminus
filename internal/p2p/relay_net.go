package p2p

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync"
)

var blockedSSRFPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"), // RFC 6598 CGNAT
	netip.MustParsePrefix("198.18.0.0/15"), // RFC 2544 benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),   // RFC 1112 reserved & 255.255.255.255
	netip.MustParsePrefix("64:ff9b::/96"),  // RFC 6052 NAT64 well-known prefix
	netip.MustParsePrefix("100::/64"),      // RFC 6666 discard-only
}

func isBlockedSSRFIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, p := range blockedSSRFPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (s *BlindRelayServer) isAllowedHopIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if s.AllowLoopbackHop && addr.IsLoopback() {
		return true
	}
	return !isBlockedSSRFIP(ip)
}

func (s *BlindRelayServer) resolveAndValidateHopTarget(ctx context.Context, nextURL string) ([]net.IP, error) {
	u, err := url.Parse(strings.TrimSpace(nextURL))
	if err != nil || u.Host == "" || u.User != nil {
		return nil, ErrBearerFailed
	}
	host := u.Hostname()
	if host == "" {
		return nil, ErrBearerFailed
	}
	if len(s.AllowedHopHosts) > 0 {
		matched := false
		for _, allowed := range s.AllowedHopHosts {
			a := strings.TrimSpace(allowed)
			if strings.EqualFold(a, u.Host) || strings.EqualFold(a, host) {
				matched = true
				break
			}
		}
		if !matched {
			return nil, ErrBearerFailed
		}
	}

	plaintext := false
	switch u.Scheme {
	case "wss", "https":
		// Allowed; validate resolved IPs below.
	case "ws", "http":
		if !s.AllowLoopbackHop {
			return nil, ErrBearerFailed
		}
		plaintext = true
	default:
		return nil, ErrBearerFailed
	}

	var rawIPs []net.IP
	if ip := net.ParseIP(host); ip != nil {
		rawIPs = []net.IP{ip}
	} else {
		lookup := s.lookupIP
		if lookup == nil {
			lookup = func(lctx context.Context, h string) ([]net.IP, error) {
				return net.DefaultResolver.LookupIP(lctx, "ip", h)
			}
		}
		ips, lerr := lookup(ctx, host)
		if lerr != nil || len(ips) == 0 {
			return nil, ErrBearerFailed
		}
		rawIPs = ips
	}

	validated := make([]net.IP, 0, len(rawIPs))
	seen := make(map[netip.Addr]struct{}, len(rawIPs))
	for _, ip := range rawIPs {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			return nil, ErrBearerFailed
		}
		addr = addr.Unmap()
		if !s.isAllowedHopIP(addr.AsSlice()) {
			return nil, ErrBearerFailed
		}
		if plaintext && !addr.IsLoopback() {
			return nil, ErrBearerFailed
		}
		if _, dup := seen[addr]; !dup {
			seen[addr] = struct{}{}
			validated = append(validated, net.IP(addr.AsSlice()))
		}
	}
	if len(validated) == 0 {
		return nil, ErrBearerFailed
	}
	return validated, nil
}

// ValidateHopTarget enforces SSRF protection for 2-hop relay splicing (F3 / A2):
// rejects plaintext ws:// and loopback/private/link-local/CGNAT/ULA/reserved CIDRs
// unless AllowLoopbackHop is explicitly enabled for local test labs, and enforces
// AllowedHopHosts when configured.
func (s *BlindRelayServer) ValidateHopTarget(nextURL string) error {
	_, err := s.resolveAndValidateHopTarget(context.Background(), nextURL)
	return err
}

func (s *BlindRelayServer) handleHopForward(ctx context.Context, clientWS *wsConn, nextURL string) {
	pinnedIPs, err := s.resolveAndValidateHopTarget(ctx, nextURL)
	if err != nil {
		return
	}
	// Pin validated IPs inside DialContext to prevent DNS-rebinding TOCTOU (#14),
	// while keeping the original hostname for TLS ServerName and HTTP Host.
	hop2, err := dialWSContext(ctx, nextURL, s.HopTLSConfig, pinnedIPs)
	if err != nil {
		return
	}
	defer func() { _ = hop2.Close() }()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			b, err := clientWS.ReadBinary()
			if err != nil {
				_ = hop2.Close()
				return
			}
			if err := hop2.WriteBinaryContext(ctx, b); err != nil {
				_ = clientWS.Close()
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			b, err := hop2.ReadBinary()
			if err != nil {
				_ = clientWS.Close()
				return
			}
			if err := clientWS.WriteBinaryContext(ctx, b); err != nil {
				_ = hop2.Close()
				return
			}
		}
	}()
	wg.Wait()
}
