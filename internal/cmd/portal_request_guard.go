package cmd

import (
	"mime"
	"net"
	"net/http"
	"strings"
)

// portalHostAllowed reports whether a request's Host header names this
// Portal. Accepting only known names stops a DNS-rebinding host name from
// reaching the API through the operator's browser.
//
// It accepts a loopback name, the host the Portal binds to (--host), and,
// when the Portal binds every interface (0.0.0.0 or ::), any IP address,
// because an IP address cannot be a rebinding name. An empty bindHost means
// the default loopback bind. The port is ignored.
func portalHostAllowed(requestHost, bindHost string) bool {
	host := portalHostName(requestHost)
	if host == "" {
		return false
	}
	ip := net.ParseIP(host)
	if host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return true
	}
	bind := portalHostName(bindHost)
	if bind == "" {
		bind = portalDefaultHost
	}
	if host == bind {
		return true
	}
	bindIP := net.ParseIP(bind)
	if ip == nil || bindIP == nil {
		return false
	}
	return ip.Equal(bindIP) || bindIP.IsUnspecified()
}

// portalHostName normalizes a Host header or bind host for comparison: it
// drops the port, IPv6 brackets and one trailing dot, and lowercases.
func portalHostName(hostport string) string {
	host := strings.TrimSpace(hostport)
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// portalSameOrigin reports whether an Origin header names the Portal itself:
// the Portal serves plain HTTP at the address the browser put in Host.
func portalSameOrigin(origin, requestHost string) bool {
	return origin != "" && strings.EqualFold(origin, "http://"+requestHost)
}

// portalMutationGuard protects an endpoint that changes run state. A POST
// whose Origin names another site is rejected, and so is one that is not
// JSON: a page open in the operator's browser can send a simple form or
// text POST without the browser asking the Portal first, but not a JSON
// one. Other methods go straight to the endpoint, which answers them with
// 405 Method Not Allowed.
func portalMutationGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next(w, r)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !portalSameOrigin(origin, r.Host) {
			writeJSONError(w, "cross-origin request rejected", http.StatusForbidden)
			return
		}
		if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
			writeJSONError(w, "content type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		next(w, r)
	}
}
