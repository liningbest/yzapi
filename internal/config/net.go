package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	// Alibaba Cloud metadata endpoint (100.100.100.200) and AWS IPv6 IMDSv2 (fd00:ec2::254).
	aliMetadataIP  = net.ParseIP("100.100.100.200")
	awsIMDSv6IP    = net.ParseIP("fd00:ec2::254")
	_, cgnatNet, _ = net.ParseCIDR("100.64.0.0/10")
)

// BlockedOutboundIP reports whether ip must not be dialled by outbound HTTP clients.
// Link-local / cloud metadata / unspecified / multicast addresses are always blocked.
// When blockPrivate is true (YZAPI_BLOCK_PRIVATE_UPSTREAM=1), loopback, RFC1918,
// CGNAT and IPv6 ULA ranges are blocked as well.
func BlockedOutboundIP(ip net.IP, blockPrivate bool) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.Equal(aliMetadataIP) ||
		ip.Equal(awsIMDSv6IP) {
		return true
	}
	if blockPrivate {
		if ip.IsLoopback() || ip.IsPrivate() || (cgnatNet != nil && cgnatNet.Contains(ip)) {
			return true
		}
	}
	return false
}

// SafeDialControl returns a net.Dialer Control hook that validates the resolved target IP
// right before connect(2), defeating DNS rebinding to metadata or restricted addresses.
func SafeDialControl(blockPrivate bool) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			host = address
		}
		ip := net.ParseIP(host)
		if BlockedOutboundIP(ip, blockPrivate) {
			return fmt.Errorf("outbound connection to restricted IP %s is not allowed", host)
		}
		return nil
	}
}

var blockedMetadataHosts = map[string]bool{
	"metadata.google.internal":   true,
	"metadata.goog":              true,
	"metadata.tencentyun.com":    true,
	"instance-data":              true,
	"instance-data.ec2.internal": true,
}

// looksLikeNonCanonicalIPv4 catches octal/hex/decimal integer IPv4 forms (e.g. 2852039166,
// 0xa9fea9fe, 0251.0376.0251.0376) that proxies or OS resolvers may accept even though
// net.ParseIP rejects them.
func looksLikeNonCanonicalIPv4(host string) bool {
	if host == "" {
		return false
	}
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if _, err := strconv.ParseUint(p, 0, 32); err != nil {
			return false
		}
	}
	return true
}

// ValidateOutboundURL validates the target host of an outbound HTTP request before it is
// sent. Direct connections are additionally enforced at connect(2) time by SafeDialControl;
// when viaProxy is true (so DialContext only sees the proxy's IP), this also checks
// literal IPs, non-canonical numeric IP forms, cloud metadata hostnames, and any locally
// resolvable DNS records for the target host.
func ValidateOutboundURL(ctx context.Context, u *url.URL, blockPrivate, viaProxy bool) error {
	if u == nil {
		return fmt.Errorf("outbound URL is nil")
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return fmt.Errorf("outbound URL host is empty")
	}
	if blockedMetadataHosts[host] {
		return fmt.Errorf("outbound connection to metadata host %q is not allowed", host)
	}
	if blockPrivate && (host == "localhost" || strings.HasSuffix(host, ".localhost")) {
		return fmt.Errorf("outbound connection to loopback host %q is not allowed", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if BlockedOutboundIP(ip, blockPrivate) {
			return fmt.Errorf("outbound connection to restricted IP %s is not allowed", host)
		}
		return nil
	}
	if looksLikeNonCanonicalIPv4(host) {
		return fmt.Errorf("outbound connection to non-canonical numeric host %q is not allowed", host)
	}
	if viaProxy {
		if addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host); err == nil {
			for _, a := range addrs {
				if BlockedOutboundIP(a.IP, blockPrivate) {
					return fmt.Errorf("outbound proxied host %q resolves to restricted IP %s", host, a.IP.String())
				}
			}
		}
	}
	return nil
}

// SafeTransport enforces outbound target restrictions on both direct and proxied routes
// using two isolated transports:
//   - direct (Proxy == nil): always enforces SafeDialControl(blockPrivate) with no proxy exception.
//   - proxied (only used when proxy(req) returns a non-nil proxy URL): allows dialing the
//     selected local/LAN proxy (still blocking metadata/link-local) while never allowing
//     direct connections, and only after ValidateOutboundURL approves the target URL.
type SafeTransport struct {
	proxy        func(*http.Request) (*url.URL, error)
	direct       *http.Transport
	proxied      *http.Transport
	blockPrivate bool
}

// NewSafeTransport clones base into isolated direct and proxied transports with dial-time
// IP enforcement bound strictly to the route selected for each request.
func NewSafeTransport(base *http.Transport, connTimeout, keepAlive time.Duration, blockPrivate bool) *SafeTransport {
	proxyFn := base.Proxy
	direct := base.Clone()
	direct.Proxy = nil
	direct.DialContext = (&net.Dialer{
		Timeout:   connTimeout,
		KeepAlive: keepAlive,
		Control:   SafeDialControl(blockPrivate),
	}).DialContext

	proxied := base.Clone()
	proxied.Proxy = func(r *http.Request) (*url.URL, error) {
		if proxyFn == nil {
			return nil, errors.New("direct request reached proxy transport")
		}
		pu, err := proxyFn(r)
		if err != nil {
			return nil, err
		}
		if pu == nil {
			return nil, errors.New("direct request reached proxy transport")
		}
		return pu, nil
	}
	proxied.DialContext = (&net.Dialer{
		Timeout:   connTimeout,
		KeepAlive: keepAlive,
		Control:   SafeDialControl(false), // allow selected local/LAN proxy; still block metadata/link-local
	}).DialContext

	return &SafeTransport{
		proxy:        proxyFn,
		direct:       direct,
		proxied:      proxied,
		blockPrivate: blockPrivate,
	}
}

func (s *SafeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var pu *url.URL
	if s.proxy != nil {
		var err error
		pu, err = s.proxy(req)
		if err != nil {
			return nil, err
		}
	}
	if err := ValidateOutboundURL(req.Context(), req.URL, s.blockPrivate, pu != nil); err != nil {
		return nil, err
	}
	if pu != nil {
		return s.proxied.RoundTrip(req)
	}
	return s.direct.RoundTrip(req)
}

func (s *SafeTransport) CloseIdleConnections() {
	s.direct.CloseIdleConnections()
	s.proxied.CloseIdleConnections()
}

// ParseTrustedProxies splits a comma-separated list of proxy IPs or CIDRs.
func ParseTrustedProxies(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// TrustedProxyMatcher checks whether a direct peer IP is an explicitly trusted reverse proxy.
type TrustedProxyMatcher struct {
	ips  []net.IP
	nets []*net.IPNet
}

// NewTrustedProxyMatcher parses proxy IPs / CIDRs; malformed entries are returned as an error.
func NewTrustedProxyMatcher(entries []string) (*TrustedProxyMatcher, error) {
	m := &TrustedProxyMatcher{}
	for _, raw := range entries {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			_, n, err := net.ParseCIDR(s)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", s, err)
			}
			m.nets = append(m.nets, n)
			continue
		}
		ip := net.ParseIP(s)
		if ip == nil {
			return nil, fmt.Errorf("invalid trusted proxy IP %q", s)
		}
		m.ips = append(m.ips, ip)
	}
	return m, nil
}

// Contains reports whether peer (an IP or host:port) is a trusted proxy.
func (m *TrustedProxyMatcher) Contains(peer string) bool {
	if m == nil || (len(m.ips) == 0 && len(m.nets) == 0) {
		return false
	}
	host := peer
	if h, _, err := net.SplitHostPort(peer); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}
	for _, tip := range m.ips {
		if tip.Equal(ip) {
			return true
		}
	}
	for _, n := range m.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
