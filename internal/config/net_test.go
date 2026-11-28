package config

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestBlockedOutboundIP(t *testing.T) {
	// Link-local / cloud metadata / unspecified / multicast are always blocked.
	for _, ip := range []string{"169.254.169.254", "169.254.0.1", "fe80::1", "100.100.100.200", "fd00:ec2::254", "0.0.0.0", "::", "224.0.0.1"} {
		if !BlockedOutboundIP(net.ParseIP(ip), false) {
			t.Fatalf("expected %s to be blocked even with blockPrivate=false", ip)
		}
	}
	// Public IP is allowed in both modes.
	if BlockedOutboundIP(net.ParseIP("8.8.8.8"), true) {
		t.Fatal("expected public IP 8.8.8.8 to be allowed")
	}
	// Private / loopback IPs are allowed by default (LAN Ollama/ES/vLLM) and blocked when blockPrivate=true.
	for _, ip := range []string{"127.0.0.1", "::1", "10.0.0.5", "192.168.1.10", "172.16.0.1"} {
		if BlockedOutboundIP(net.ParseIP(ip), false) {
			t.Fatalf("expected %s to be allowed when blockPrivate=false", ip)
		}
		if !BlockedOutboundIP(net.ParseIP(ip), true) {
			t.Fatalf("expected %s to be blocked when blockPrivate=true", ip)
		}
	}
}

func TestTrustedProxyMatcher(t *testing.T) {
	m, err := NewTrustedProxyMatcher(ParseTrustedProxies("127.0.0.1, 10.0.0.0/8"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.Contains("127.0.0.1:54321") || !m.Contains("10.20.30.40:80") {
		t.Fatal("expected trusted proxies to match")
	}
	if m.Contains("203.0.113.5:1234") || m.Contains("192.168.1.1:80") {
		t.Fatal("expected untrusted peer not to match")
	}
	if _, err := NewTrustedProxyMatcher([]string{"not-an-ip"}); err == nil {
		t.Fatal("expected malformed proxy entry to fail")
	}
}

func TestSafeTransportBlocksRestrictedTargetsThroughHTTPProxy(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(200)
	}))
	defer proxySrv.Close()

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	baseTr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	client := &http.Client{Transport: NewSafeTransport(baseTr, 5*time.Second, 30*time.Second, false)}

	// Metadata IP, non-canonical numeric IP, and cloud metadata hostname must be blocked
	// BEFORE dialling the HTTP proxy.
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://2852039166/latest/meta-data/",
		"http://0xa9fea9fe/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
	} {
		if _, err := client.Get(target); err == nil {
			t.Fatalf("expected proxied request to %s to be blocked", target)
		}
	}
	// With blockPrivate=true, loopback / private hosts (including localhost resolving to 127.0.0.1)
	// must also be blocked before dialling the proxy.
	strictClient := &http.Client{Transport: NewSafeTransport(baseTr, 5*time.Second, 30*time.Second, true)}
	for _, target := range []string{
		"http://127.0.0.1:8080/",
		"http://10.0.0.1/",
		"http://localhost:8080/",
	} {
		if _, err := strictClient.Get(target); err == nil {
			t.Fatalf("expected strict proxied request to %s to be blocked", target)
		}
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("blocked proxied requests must not reach the proxy, got %d hits", proxyHits.Load())
	}

	// Strict mode (YZAPI_BLOCK_PRIVATE_UPSTREAM=1) with an explicitly configured local
	// proxy (127.0.0.1) MUST still allow normal requests to public targets through that
	// local proxy while continuing to block private/metadata targets before touching the proxy.
	resp, err := strictClient.Get("http://93.184.216.34/v1/models")
	if err != nil {
		t.Fatalf("strict mode with explicit local proxy must allow public target through proxy, got err: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || proxyHits.Load() != 1 {
		t.Fatalf("expected public target to succeed via local proxy (status=%d hits=%d)", resp.StatusCode, proxyHits.Load())
	}
	// Private target through the same local proxy must still be blocked without hitting the proxy.
	if _, err := strictClient.Get("http://127.0.0.1:8080/v1/models"); err == nil {
		t.Fatal("strict mode must still block private target even via configured local proxy")
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("blocked private target must not reach local proxy (hits=%d)", proxyHits.Load())
	}

	// Direct route (e.g. NO_PROXY returning nil from Proxy) MUST NEVER inherit the proxy
	// dial exception — even when targeting the exact host:port of the configured proxy.
	noProxyTr := &http.Transport{
		Proxy: func(r *http.Request) (*url.URL, error) {
			if r.URL.Host == proxyURL.Host {
				return nil, nil // direct route selected (e.g. NO_PROXY)
			}
			return proxyURL, nil
		},
	}
	stNoProxy := NewSafeTransport(noProxyTr, 5*time.Second, 30*time.Second, true)
	directClient := &http.Client{Transport: stNoProxy}
	if _, err := directClient.Get(proxySrv.URL + "/direct-check"); err == nil {
		t.Fatal("direct route to local proxy address must be blocked in strict mode")
	}
	// Even calling direct transport's DialContext directly with the proxy's exact addr must fail.
	if conn, err := stNoProxy.direct.DialContext(t.Context(), "tcp", proxyURL.Host); err == nil {
		conn.Close()
		t.Fatal("direct transport DialContext must enforce blockPrivate even for proxy's host:port")
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("direct blocked requests must not reach proxy server (hits=%d)", proxyHits.Load())
	}
}
