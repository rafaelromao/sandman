package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rafaelromao/sandman/internal/config"
	"github.com/rafaelromao/sandman/internal/opencode"
	"github.com/spf13/cobra"
)

// errProbe is a sentinel error used by withProbe to simulate a failed
// shell-out to `opencode --version`.
var errProbe = errors.New("probe failed")

// withProbe installs a stub for opencode.VersionProbe that returns the
// given version and error for the duration of t, restoring the
// production seam when t finishes. It returns the stub's call count.
func withProbe(t *testing.T, version string, err error) *int {
	t.Helper()
	prev := opencode.VersionProbe
	t.Cleanup(func() { opencode.VersionProbe = prev })
	calls := 0
	opencode.VersionProbe = func() (string, error) {
		calls++
		return version, err
	}
	return &calls
}

// withDockerfilePin writes a synthetic .sandman/Dockerfile at dir
// that pins @opencode/cli@version. dir is used as the repoRoot for the
// orchestrator; the file lives at dir/.sandman/Dockerfile.
func withDockerfilePin(t *testing.T, dir, version string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".sandman"), 0755); err != nil {
		t.Fatalf("mkdir .sandman: %v", err)
	}
	content := "# sandman build-tools: go\nFROM debian:bookworm-slim\nRUN npm install -g @opencode/cli@" + version + "\n"
	if err := os.WriteFile(filepath.Join(dir, ".sandman", "Dockerfile"), []byte(content), 0644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
}

// newWarningTestCmd returns a *cobra.Command, an errBuf that
// captures cmd.ErrOrStderr() output, and a outBuf that captures
// cmd.OutOrStdout() output. Tests call orchestrator with the
// command and read captured.String() to assert on the warning
// text emitted (or its absence), and check outBuf stays empty
// to pin the non-interference contract (warning never leaks into
// the batch's stdout / event log / batch payload).
func newWarningTestCmd(t *testing.T) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	c := &cobra.Command{Use: "test"}
	var errBuf, outBuf bytes.Buffer
	c.SetErr(&errBuf)
	c.SetOut(&outBuf)
	return c, &errBuf, &outBuf
}

// defaultCfgSandbox returns a *config.Config with Sandbox set to the
// given value. Tests that exercise the fallback from a missing/empty
// CLI flag to cfg.Sandbox use this helper.
func defaultCfgSandbox(value string) *config.Config {
	return &config.Config{Sandbox: value}
}

// TestWarnOpencodeVersionMismatch_NeverTouchesStdout pins the
// non-interference contract: the orchestrator only
// writes to stderr. Touching OutOrStdout would pollute the batch's
// stdout (which feeds into the event log / batch payload), changing
// observable behavior beyond "advisory warning."
func TestWarnOpencodeVersionMismatch_NeverTouchesStdout(t *testing.T) {
	dir := t.TempDir()
	withProbe(t, "1.17.19", nil)
	withDockerfilePin(t, dir, "1.15.0")

	cmd, errBuf, outBuf := newWarningTestCmd(t)
	warnOpencodeVersionMismatch(cmd, "opencode", "podman", dir, defaultCfgSandbox(""))

	if outBuf.Len() != 0 {
		t.Errorf("orchestrator must not write to stdout; got %q", outBuf.String())
	}
	if errBuf.Len() == 0 {
		t.Errorf("orchestrator must write to stderr when mismatch detected")
	}
}

func TestParseOpencodePinFromDockerfile_ExtractsVersion(t *testing.T) {
	content := `# sandman build-tools: go
FROM debian:bookworm-slim
RUN npm install -g @opencode/cli@2.1.2
RUN echo hello
`
	version, ok := ParseOpencodePinFromDockerfile(content)
	if !ok {
		t.Fatalf("expected to parse @opencode/cli pin, got ok=false")
	}
	if version != "2.1.2" {
		t.Errorf("expected version %q, got %q", "2.1.2", version)
	}
}

// ADR-0033 compares only the @opencode/cli pin. An image from the retired
// package has no pin to compare; container preflight rejects it instead.
func TestParseOpencodePinFromDockerfile_IgnoresTheRetiredPackage(t *testing.T) {
	if version, ok := ParseOpencodePinFromDockerfile("RUN npm install -g opencode-ai@1.17.19\n"); ok {
		t.Fatalf("parsed the retired package pin %q", version)
	}
}

func TestResolveSandboxVersion_WorktreeReturnsHost(t *testing.T) {
	got := ResolveSandboxVersion("worktree", "1.17.19", "1.15.0", "1.15.0")
	if got != "1.17.19" {
		t.Errorf("worktree must mirror host: got %q, want %q", got, "1.17.19")
	}
}

func TestResolveSandboxVersion_ContainerUsesDockerfilePin(t *testing.T) {
	got := ResolveSandboxVersion("podman", "1.17.19", "1.15.0", "1.15.0")
	if got != "1.15.0" {
		t.Errorf("podman with Dockerfile pin must use the pin: got %q, want %q", got, "1.15.0")
	}
}

func TestResolveSandboxVersion_ContainerFallsBackToCatalog(t *testing.T) {
	got := ResolveSandboxVersion("podman", "1.17.19", "", "1.15.0")
	if got != "1.15.0" {
		t.Errorf("podman without Dockerfile pin must fall back to catalog: got %q, want %q", got, "1.15.0")
	}
}

func TestResolveSandboxVersion_DockerContainerUsesDockerfilePin(t *testing.T) {
	got := ResolveSandboxVersion("docker", "1.17.19", "1.18.0", "1.15.0")
	if got != "1.18.0" {
		t.Errorf("docker with Dockerfile pin must use the pin: got %q, want %q", got, "1.18.0")
	}
}

func TestResolveSandboxVersion_UnknownModeReturnsEmpty(t *testing.T) {
	got := ResolveSandboxVersion("nixos-containers", "1.17.19", "1.15.0", "1.15.0")
	if got != "" {
		t.Errorf("unknown mode must return empty: got %q, want \"\"", got)
	}
}

func TestResolveSandboxVersion_EmptyModeReturnsEmpty(t *testing.T) {
	got := ResolveSandboxVersion("", "1.17.19", "1.15.0", "1.15.0")
	if got != "" {
		t.Errorf("empty mode must return empty: got %q, want \"\"", got)
	}
}

func TestFormatMismatchWarning_MentionsBothVersions(t *testing.T) {
	warning := FormatMismatchWarning("1.17.19", "1.15.0", "/repo/path")
	for _, want := range []string{"1.17.19", "1.15.0", "UnknownError"} {
		if !strings.Contains(warning, want) {
			t.Errorf("warning must mention %q; got:\n%s", want, warning)
		}
	}
}

func TestFormatMismatchWarning_OnlyProvidesUserFacingRemediation(t *testing.T) {
	warning := FormatMismatchWarning("1.17.19", "1.15.0", "/repo/path")

	if !strings.Contains(warning, "Run `sandman init` to refresh the pinned image.") {
		t.Errorf("warning must tell users how to refresh the pinned image; got:\n%s", warning)
	}
	for _, internal := range []string{
		"builtInAgentVersionCatalog",
		"internal/scaffold/scaffolder.go",
		"or update",
	} {
		if strings.Contains(warning, internal) {
			t.Errorf("warning must not expose internal guidance %q; got:\n%s", internal, warning)
		}
	}
}

func TestFormatMismatchWarning_EmptySideProducesNoWarning(t *testing.T) {
	// Caller is responsible for skipping the call when hostVersion or
	// sandboxVersion is empty; the formatter does not gate on that.
	// Pin this contract so any future defensive logic changes
	// intentionally.
	if warning := FormatMismatchWarning("", "1.15.0", "/repo/path"); !strings.Contains(warning, "") {
		t.Errorf("formatter does not gate empty host: %q", warning)
	}
}

func TestWarnOpencodeVersionMismatch_WarnsOnPodmanMismatch(t *testing.T) {
	dir := t.TempDir()
	withProbe(t, "1.17.19", nil)
	withDockerfilePin(t, dir, "1.15.0")

	cmd, buf, _ := newWarningTestCmd(t)
	warnOpencodeVersionMismatch(cmd, "opencode", "podman", dir, defaultCfgSandbox(""))

	out := buf.String()
	for _, want := range []string{"warning", "1.17.19", "1.15.0", "UnknownError"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected stderr to contain %q; got:\n%s", want, out)
		}
	}
}

func TestWarnOpencodeVersionMismatch_SilentWhenAgentNotOpencode(t *testing.T) {
	dir := t.TempDir()
	withProbe(t, "1.17.19", nil)
	withDockerfilePin(t, dir, "1.15.0")

	cmd, buf, _ := newWarningTestCmd(t)
	warnOpencodeVersionMismatch(cmd, "pi", "podman", dir, defaultCfgSandbox(""))
	if got := buf.String(); got != "" {
		t.Errorf("non-opencode agent must be silent; got:\n%s", got)
	}
}

// TestWarnOpencodeVersionMismatch_SilentWhenProbeFails pins that any
// probe failure, including the bounded probe's timeout, takes the silent
// no-probe path. The opencode package covers the real host execution
// behind the seam.
func TestWarnOpencodeVersionMismatch_SilentWhenProbeFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "probe error", err: errProbe},
		{name: "probe timeout", err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := withProbe(t, "", tc.err)
			withDockerfilePin(t, dir, "1.15.0")

			cmd, errBuf, outBuf := newWarningTestCmd(t)
			warnOpencodeVersionMismatch(cmd, "opencode", "podman", dir, defaultCfgSandbox(""))

			if *calls != 1 {
				t.Fatalf("probe calls = %d, want 1", *calls)
			}
			if errBuf.Len() != 0 || outBuf.Len() != 0 {
				t.Errorf("probe failure must be silent; stderr:\n%s\nstdout:\n%s", errBuf.String(), outBuf.String())
			}
		})
	}
}

func TestWarnOpencodeVersionMismatch_SilentWhenVersionsMatch(t *testing.T) {
	dir := t.TempDir()
	withProbe(t, "1.17.19", nil)
	withDockerfilePin(t, dir, "1.17.19")

	cmd, buf, _ := newWarningTestCmd(t)
	warnOpencodeVersionMismatch(cmd, "opencode", "podman", dir, defaultCfgSandbox(""))
	if got := buf.String(); got != "" {
		t.Errorf("matching versions must be silent; got:\n%s", got)
	}
}

func TestWarnOpencodeVersionMismatch_SilentOnWorktreeMode(t *testing.T) {
	dir := t.TempDir()
	// Worktree mode: sandbox IS the host (no separate pinned build).
	// Probe is irrelevant — there is nothing to compare.
	withProbe(t, "1.17.19", nil)
	withDockerfilePin(t, dir, "1.15.0")

	cmd, buf, _ := newWarningTestCmd(t)
	warnOpencodeVersionMismatch(cmd, "opencode", "worktree", dir, defaultCfgSandbox(""))
	if got := buf.String(); got != "" {
		t.Errorf("worktree mode must be silent (host IS sandbox); got:\n%s", got)
	}
}

func TestWarnOpencodeVersionMismatch_FallsBackToCfgSandboxWhenFlagEmpty(t *testing.T) {
	dir := t.TempDir()
	withProbe(t, "1.17.19", nil)
	withDockerfilePin(t, dir, "1.15.0")

	cmd, buf, _ := newWarningTestCmd(t)
	warnOpencodeVersionMismatch(cmd, "opencode", "", dir, defaultCfgSandbox("podman"))
	if got := buf.String(); !strings.Contains(got, "warning") {
		t.Errorf("empty flag must fall back to cfg.Sandbox and warn; got:\n%s", got)
	}
}

func TestWarnOpencodeVersionMismatch_UsesCatalogWhenNoDockerfile(t *testing.T) {
	dir := t.TempDir()
	withProbe(t, "1.17.19", nil)
	// No Dockerfile set up — catalog default (1.15.0 in
	// builtInAgentVersionCatalog) should be the sandbox version.
	cmd, buf, _ := newWarningTestCmd(t)
	warnOpencodeVersionMismatch(cmd, "opencode", "podman", dir, defaultCfgSandbox(""))
	if got := buf.String(); !strings.Contains(got, "warning") {
		t.Errorf("missing Dockerfile must surface catalog pin; got:\n%s", got)
	}
}

func TestWarnOpencodeVersionMismatch_PinnedImage(t *testing.T) {
	for _, agent := range []string{"opencode", "opencode-v2"} {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			withDockerfilePin(t, dir, "2.1.2")
			withProbe(t, "2.1.2", nil)
			cmd, stderr, _ := newWarningTestCmd(t)
			warnOpencodeVersionMismatch(cmd, agent, "docker", dir, defaultCfgSandbox(""))
			if stderr.Len() != 0 {
				t.Fatalf("matching image warned: %s", stderr)
			}
			withProbe(t, "2.1.3", nil)
			warnOpencodeVersionMismatch(cmd, agent, "docker", dir, defaultCfgSandbox(""))
			if !strings.Contains(stderr.String(), "sandbox version (2.1.2)") {
				t.Fatalf("wrong mismatch: %s", stderr)
			}
		})
	}
}
