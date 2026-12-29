package portal

import (
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"testing"
)

const portalOwnedLogContent = "first line\nsecond line\n"

// TestPortalLogs_ServesOrdinaryLogs pins what GET /api/logs answers for a log
// that is a regular file inside the folder it names, including repositories
// whose own location goes through a symbolic link.
func TestPortalLogs_ServesOrdinaryLogs(t *testing.T) {
	for name, tc := range map[string]struct {
		logPath string
		prepare func(t *testing.T) (repoRoot string)
	}{
		"batch log": {
			logPath: ".sandman/batches/batch-1/runs/run-1/run.log",
			prepare: func(t *testing.T) string { return t.TempDir() },
		},
		"archived log": {
			logPath: ".sandman/archive/batch-1/runs/run-1/run.log",
			prepare: func(t *testing.T) string { return t.TempDir() },
		},
		"repository reached through a link": {
			logPath: ".sandman/batches/batch-1/runs/run-1/run.log",
			prepare: func(t *testing.T) string {
				link := filepath.Join(t.TempDir(), "repo")
				linkPortalPath(t, t.TempDir(), link)
				return link
			},
		},
		"batches folder kept elsewhere through a link": {
			logPath: ".sandman/batches/batch-1/runs/run-1/run.log",
			prepare: func(t *testing.T) string {
				repoRoot := t.TempDir()
				linkPortalPath(t, t.TempDir(), filepath.Join(repoRoot, ".sandman", "batches"))
				return repoRoot
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			repoRoot := tc.prepare(t)
			writePortalOwnedLog(t, filepath.Join(repoRoot, tc.logPath))
			server := startPortalHTTPServer(t, newPortalHandler(repoRoot))

			resp, body := getPortalLog(t, server.URL, tc.logPath, "")
			if resp.StatusCode != http.StatusOK || body != portalOwnedLogContent {
				t.Fatalf("got %d %q, want 200 and the log", resp.StatusCode, body)
			}
			if got, want := resp.Header.Get("Content-Disposition"), `attachment; filename="run.log"`; got != want {
				t.Errorf("Content-Disposition = %q, want %q", got, want)
			}
			// The host's MIME table names the type when it lists .log.
			wantType := mime.TypeByExtension(".log")
			if wantType == "" {
				wantType = http.DetectContentType([]byte(portalOwnedLogContent))
			}
			if got := resp.Header.Get("Content-Type"); got != wantType {
				t.Errorf("Content-Type = %q, want %q", got, wantType)
			}

			resp, body = getPortalLog(t, server.URL, tc.logPath, "bytes=6-9")
			if resp.StatusCode != http.StatusPartialContent || body != "line" {
				t.Errorf("range request: got %d %q, want 206 %q", resp.StatusCode, body, "line")
			}

			missing := path.Join(path.Dir(path.Dir(tc.logPath)), "run-2", "run.log")
			if resp, _ := getPortalLog(t, server.URL, missing, ""); resp.StatusCode != http.StatusNotFound {
				t.Errorf("missing log: got %d, want 404", resp.StatusCode)
			}
		})
	}
}

// TestPortalLogs_RejectsLogThatIsNotARegularFile covers a log that exists
// under a permitted name but is not a regular file itself.
func TestPortalLogs_RejectsLogThatIsNotARegularFile(t *testing.T) {
	const logPath = ".sandman/batches/batch-1/runs/run-1/run.log"
	for name, place := range map[string]func(t *testing.T, repoRoot, log string){
		"link to a file outside the log folders": func(t *testing.T, _, log string) {
			target := filepath.Join(t.TempDir(), "outside.txt")
			writePortalOwnedLog(t, target)
			linkPortalPath(t, target, log)
		},
		"link to a regular file inside the log folders": func(t *testing.T, repoRoot, log string) {
			target := filepath.Join(repoRoot, ".sandman", "batches", "batch-1", "runs", "run-2", "run.log")
			writePortalOwnedLog(t, target)
			linkPortalPath(t, target, log)
		},
		"link to a missing file": func(t *testing.T, repoRoot, log string) {
			linkPortalPath(t, filepath.Join(repoRoot, "missing"), log)
		},
		"folder": func(t *testing.T, _, log string) {
			if err := os.MkdirAll(log, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			repoRoot := t.TempDir()
			place(t, repoRoot, filepath.Join(repoRoot, logPath))
			server := startPortalHTTPServer(t, newPortalHandler(repoRoot))
			assertPortalLogRejected(t, server.URL, logPath)
		})
	}
}

// TestPortalLogs_RejectsLogOutsideTheFolderItNames covers a regular log file
// that a linked folder on its path places outside the batches or archive
// folder named in the request.
func TestPortalLogs_RejectsLogOutsideTheFolderItNames(t *testing.T) {
	for name, tc := range map[string]struct {
		logPath string
		// linked is the folder on logPath that is a link, and target is where
		// it leads inside the repository; empty means outside the repository.
		linked string
		target string
	}{
		"batch folder": {
			logPath: ".sandman/batches/batch-1/runs/run-1/run.log",
			linked:  ".sandman/batches/batch-1",
		},
		"run folder": {
			logPath: ".sandman/batches/batch-1/runs/run-1/run.log",
			linked:  ".sandman/batches/batch-1/runs/run-1",
		},
		"archived batch folder": {
			logPath: ".sandman/archive/batch-1/runs/run-1/run.log",
			linked:  ".sandman/archive/batch-1",
		},
		"batch folder leading into the archive": {
			logPath: ".sandman/batches/batch-1/runs/run-1/run.log",
			linked:  ".sandman/batches/batch-1",
			target:  ".sandman/archive/batch-1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			repoRoot := t.TempDir()
			target := t.TempDir()
			if tc.target != "" {
				target = filepath.Join(repoRoot, tc.target)
			}
			linkPortalPath(t, target, filepath.Join(repoRoot, tc.linked))
			server := startPortalHTTPServer(t, newPortalHandler(repoRoot))

			rel, err := filepath.Rel(tc.linked, tc.logPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
			// The linked folder exists; rejected before and after the log does.
			assertPortalLogRejected(t, server.URL, tc.logPath)
			writePortalOwnedLog(t, filepath.Join(target, rel))
			assertPortalLogRejected(t, server.URL, tc.logPath)
		})
	}
}

func assertPortalLogRejected(t *testing.T, serverURL, logPath string) {
	t.Helper()
	resp, body := getPortalLog(t, serverURL, logPath, "")
	if resp.StatusCode != http.StatusBadRequest || body != "invalid path\n" {
		t.Errorf("got %d %q, want 400 %q", resp.StatusCode, body, "invalid path\n")
	}
	if got := resp.Header.Get("Content-Disposition"); got != "" {
		t.Errorf("rejected log has Content-Disposition %q", got)
	}
}

func writePortalOwnedLog(t *testing.T, logPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(portalOwnedLogContent), 0o644); err != nil {
		t.Fatal(err)
	}
}

func linkPortalPath(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// getPortalLog requests a log without following redirects, so that a test
// sees the endpoint's own answer.
func getPortalLog(t *testing.T, serverURL, logPath, byteRange string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, serverURL+"/api/logs?path="+url.QueryEscape(logPath), nil)
	if err != nil {
		t.Fatal(err)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}
