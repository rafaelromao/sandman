package portal

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

// portalScriptCompileJS compiles each file named on the command line as a
// classic browser script, without running it, and names every file that does
// not parse.
const portalScriptCompileJS = `
const fs = require('fs');
const vm = require('vm');
let failed = 0;
for (const file of process.argv.slice(1)) {
  try {
    new vm.Script(fs.readFileSync(file, 'utf8'), { filename: file });
  } catch (err) {
    failed++;
    const where = String(err.stack || '').split('\n')[0];
    console.log(where + ': ' + err.name + ': ' + err.message);
  }
}
process.exit(failed ? 1 : 0);
`

// TestPortalPage_EveryInlineScriptParses compiles every <script> the served
// page carries, the template-filled helpers included. A browser skips a
// script that does not parse and still renders the page, so nothing else
// would notice that its code never ran.
func TestPortalPage_EveryInlineScriptParses(t *testing.T) {
	handler := waitForPortalHandler(t, newPortalHandler(newGuardTestRepo(t)))
	resp := servePortalRequest(handler, http.MethodGet, "127.0.0.1:5000", "/", nil, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /: status %d; body %q", resp.Code, resp.Body.String())
	}
	doc, err := html.Parse(strings.NewReader(resp.Body.String()))
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	var files []string
	scripts := map[string]bool{}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "script" {
			var body strings.Builder
			for child := n.FirstChild; child != nil; child = child.NextSibling {
				body.WriteString(child.Data)
			}
			name := filepath.Join(dir, fmt.Sprintf("page-script-%02d.js", len(files)+1))
			if err := os.WriteFile(name, []byte(body.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			files = append(files, name)
			scripts[body.String()] = true
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	for name, helper := range map[string]string{
		"portal_state.js":  string(portalStateJS),
		"portal_scroll.js": string(portalScrollJS),
		"portal_log.js":    string(portalLogJS),
		"portal_diff.js":   string(portalDiffJS),
	} {
		if !scripts[helper] {
			t.Fatalf("page has no <script> holding %s, so its parse was not checked", name)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "node", append([]string{"-e", portalScriptCompileJS}, files...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("page scripts that do not parse, numbered in page order: %v\n%s", err, out)
	}
}
