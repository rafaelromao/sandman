package portal

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

var portalPageNoncePattern = regexp.MustCompile(`script-src 'nonce-([^']+)'`)

// portalTemplateWithoutNonces removes the nonce attribute from the raw
// portal.html template. Harnesses that load the template outside the
// handler serve it with no Content-Security-Policy, so they match and
// inject scripts against the plain <script> tags.
func portalTemplateWithoutNonces(template string) string {
	return strings.ReplaceAll(template, ` nonce="{{.CSPNonce}}"`, "")
}

// portalPageNonce returns the nonce the page's Content-Security-Policy allows.
func portalPageNonce(t *testing.T, policy string) string {
	t.Helper()
	match := portalPageNoncePattern.FindStringSubmatch(policy)
	if match == nil {
		t.Fatalf("page policy has no script nonce: %q", policy)
	}
	return match[1]
}

func TestPortalResponses_CarryContentSecurityHeaders(t *testing.T) {
	handler := waitForPortalHandler(t, newPortalHandler(newGuardTestRepo(t)))
	for _, req := range []struct{ method, host, target string }{
		{http.MethodGet, "127.0.0.1:5000", "/api/runs"},
		{http.MethodGet, "127.0.0.1:5000", "/api/instances"},
		{http.MethodGet, "127.0.0.1:5000", "/api/logs"},
		{http.MethodGet, "127.0.0.1:5000", "/missing"},
		{http.MethodPost, "127.0.0.1:5000", "/api/runs/abort"},
		{http.MethodGet, "evil.example:5000", "/"},
	} {
		resp := servePortalRequest(handler, req.method, req.host, req.target, nil, "")
		if got := resp.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s %s (Host %s): X-Content-Type-Options %q, want nosniff", req.method, req.target, req.host, got)
		}
		if got := resp.Header().Get("Content-Security-Policy"); got != "default-src 'none'" {
			t.Errorf("%s %s (Host %s): Content-Security-Policy %q, want default-src 'none'", req.method, req.target, req.host, got)
		}
	}
}

func TestPortalPage_AllowsOnlyItsOwnNoncedScriptsAndStyles(t *testing.T) {
	handler := waitForPortalHandler(t, newPortalHandler(newGuardTestRepo(t)))
	first := servePortalRequest(handler, http.MethodGet, "127.0.0.1:5000", "/", nil, "")
	if first.Code != http.StatusOK {
		t.Fatalf("GET /: status %d; body %q", first.Code, first.Body.String())
	}
	if got := first.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("page X-Content-Type-Options %q, want nosniff", got)
	}
	policy := first.Header().Get("Content-Security-Policy")
	nonce := portalPageNonce(t, policy)
	want := fmt.Sprintf("default-src 'none'; script-src 'nonce-%[1]s'; style-src 'nonce-%[1]s'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'", nonce)
	if policy != want {
		t.Fatalf("page policy\n got %q\nwant %q", policy, want)
	}

	doc, err := html.Parse(strings.NewReader(first.Body.String()))
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if n.Data == "script" || n.Data == "style" {
				counts[n.Data]++
				if got := portalNodeAttr(n, "nonce"); got != nonce {
					t.Errorf("<%s> #%d has nonce %q, want the policy nonce %q", n.Data, counts[n.Data], got, nonce)
				}
			}
			for _, attr := range n.Attr {
				if attr.Key == "style" || strings.HasPrefix(attr.Key, "on") {
					t.Errorf("<%s> has inline %s=%q, which the policy blocks", n.Data, attr.Key, attr.Val)
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	if counts["script"] < 6 || counts["style"] != 1 {
		t.Fatalf("expected the page's inline scripts and its stylesheet, got %d <script> and %d <style>", counts["script"], counts["style"])
	}

	second := servePortalRequest(handler, http.MethodGet, "127.0.0.1:5000", "/", nil, "")
	if again := portalPageNonce(t, second.Header().Get("Content-Security-Policy")); again == nonce {
		t.Fatalf("two page loads shared the nonce %q", nonce)
	}
}

func portalNodeAttr(n *html.Node, key string) string {
	for _, attr := range n.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}
