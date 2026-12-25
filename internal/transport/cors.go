package transport

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

var proxyHeaders = []string{
	"Cf-Connecting-Ip",
	"Cf-Ray",
	"Cf-Visitor",
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"Forwarded",
	"Tailscale-User-Login",
	"Tailscale-User-Name",
	"X-Real-Ip",
	"Via",
}

// HasProxyHeaders reports whether a proxy or a tunnel forwarded the request.
func HasProxyHeaders(r *http.Request) bool {
	for _, h := range proxyHeaders {
		if len(r.Header.Values(h)) > 0 {
			return true
		}
	}
	return false
}

// isLoopbackHostWithoutProxyHeaders reports whether the request targets a
// direct loopback Host on the expected bound port without any reverse-proxy headers.
func isLoopbackHostWithoutProxyHeaders(r *http.Request, boundPort int) bool {
	if r == nil || HasProxyHeaders(r) {
		return false
	}
	rawHost := strings.TrimSpace(r.Host)
	if rawHost == "" {
		return false
	}

	host, port, hasPort := splitHostPortLenient(rawHost)
	host = strings.ToLower(host)
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return false
	}
	if boundPort > 0 && hasPort {
		if port != strconv.Itoa(boundPort) {
			return false
		}
	}
	return true
}

func splitHostPortLenient(rawHost string) (host string, port string, hasPort bool) {
	if h, p, err := net.SplitHostPort(rawHost); err == nil {
		return h, p, true
	}
	// Handle bare IPv6 literal like "[::1]" without port.
	if strings.HasPrefix(rawHost, "[") && strings.HasSuffix(rawHost, "]") {
		return rawHost[1 : len(rawHost)-1], "", false
	}
	return rawHost, "", false
}

func maybeCors(w http.ResponseWriter, r *http.Request, boundPort int) {
	if isLoopbackHostWithoutProxyHeaders(r, boundPort) {
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, MCP-Protocol-Version")
	h.Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
}
