package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"
)

// Shared settings for the web tools: one HTTP client, one response size cap,
// and one output length cap.
const (
	webRequestTimeout = 15 * time.Second
	maxWebResponse    = 2 << 20
	maxWebTextRunes   = 20_000
	maxWebRedirects   = 10
	webUserAgent      = "lune"
)

var defaultWebHTTPClient = newSafeWebHTTPClient()

var blockedWebPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF Protocol Assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("100::/64"),      // Discard-Only IPv6
	netip.MustParsePrefix("2001:db8::/32"), // Documentation IPv6
}

type safeWebRoundTripper struct {
	direct  *http.Transport
	proxied *http.Transport
}

func newSafeWebHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	direct := &http.Transport{
		Proxy:             nil,
		ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid target address %q: %w", addr, err)
			}
			ips, err := resolveAndCheckWebIPs(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}
	proxied := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		ForceAttemptHTTP2: true,
		DialContext:       dialer.DialContext,
	}
	return &http.Client{
		Timeout:   webRequestTimeout,
		Transport: &safeWebRoundTripper{direct: direct, proxied: proxied},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxWebRedirects {
				return fmt.Errorf("stopped after %d redirects", maxWebRedirects)
			}
			if _, err := parseFetchURL(req.URL.String()); err != nil {
				return fmt.Errorf("blocked redirect: %w", err)
			}
			if isBlockedWebHost(req.URL.Hostname()) {
				return fmt.Errorf("blocked redirect to non-public host %q", req.URL.Hostname())
			}
			return nil
		},
	}
}

func (rt *safeWebRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("web request URL is required")
	}
	if _, err := parseFetchURL(req.URL.String()); err != nil {
		return nil, err
	}
	host := req.URL.Hostname()
	if proxyURL, err := http.ProxyFromEnvironment(req); err == nil && proxyURL != nil {
		if _, err := resolveAndCheckWebIPs(req.Context(), host); err != nil {
			return nil, err
		}
		return rt.proxied.RoundTrip(req)
	}
	return rt.direct.RoundTrip(req)
}

func isBlockedWebHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") {
		return true
	}
	if strings.Contains(host, "%") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return isBlockedWebIP(addr)
	}
	return false
}

func isBlockedWebIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, prefix := range blockedWebPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func resolveAndCheckWebIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if isBlockedWebHost(host) {
		return nil, fmt.Errorf("blocked access to non-public host %q", host)
	}
	if addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimSpace(host), ".")); err == nil {
		return []netip.Addr{addr.Unmap()}, nil
	}
	resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve host %q: %w", host, err)
	}
	if len(resolved) == 0 {
		return nil, fmt.Errorf("host %q resolved to no addresses", host)
	}
	checked := make([]netip.Addr, 0, len(resolved))
	for _, ip := range resolved {
		addr, ok := netip.AddrFromSlice(ip.IP)
		addr = addr.Unmap()
		if !ok || isBlockedWebIP(addr) {
			return nil, fmt.Errorf("blocked access to non-public address for host %q", host)
		}
		checked = append(checked, addr)
	}
	return checked, nil
}

func readWebBody(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxWebResponse+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxWebResponse {
		return nil, fmt.Errorf("response exceeds %d bytes", maxWebResponse)
	}
	return data, nil
}

func limitWebText(text string) string {
	text = strings.ToValidUTF8(text, "�")
	if utf8.RuneCountInString(text) <= maxWebTextRunes {
		return text
	}
	var limited strings.Builder
	count := 0
	for _, r := range text {
		if count == maxWebTextRunes {
			break
		}
		limited.WriteRune(r)
		count++
	}
	return limited.String() + "\n[content truncated at 20000 characters]"
}

func responseMediaType(header string, body []byte) (string, error) {
	if strings.TrimSpace(header) == "" {
		return strings.TrimSpace(strings.Split(http.DetectContentType(body), ";")[0]), nil
	}
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return "", err
	}
	return strings.ToLower(mediaType), nil
}
