//go:build smoke || e2e

package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/sandbox"
	"github.com/rafaelromao/sandman/internal/scaffold"
)

// prebuiltSmokeImages maps a "provider-buildTools" key to a prebuilt image
// tag. Populated by TestMain when pre-warm is enabled. The map is read by
// preflightSmokeImage so per-test runs reuse a single image instead of
// building a fresh one for every (provider, buildTools) combination.
var prebuiltSmokeImages sync.Map

// prewarmImageFunc is the build function used by prewarmSmokeImages.
// It is a variable so tests can replace it with a fake that controls
// timing and error injection without building real containers.
var prewarmImageFunc = prewarmSmokeImage

// smokePrewarmVariants enumerates the (provider, buildTools) pairs whose
// images the pre-warm builds: the opencode provider across the buildTools
// variants (generic, go, python, elixir, node, dotnet, rust, java, ruby).
// Claude prewarming is opt-in with local live validation.
var smokePrewarmVariants = []smokePrewarmVariant{
	{provider: "opencode-v2", buildTools: "generic"},
	{provider: "opencode-v2", buildTools: "go"},
	{provider: "opencode-v2", buildTools: "python"},
	{provider: "opencode-v2", buildTools: "elixir"},
	{provider: "opencode-v2", buildTools: "node"},
	{provider: "opencode-v2", buildTools: "dotnet"},
	{provider: "opencode-v2", buildTools: "rust"},
	{provider: "opencode-v2", buildTools: "java"},
	{provider: "opencode-v2", buildTools: "ruby"},
}

type smokePrewarmVariant struct {
	provider   string
	buildTools string
}

func TestSmokePrewarmUsesOpenCodeV2(t *testing.T) {
	for _, variant := range smokePrewarmVariants {
		if variant.provider != "opencode-v2" {
			t.Errorf("prewarm %s uses %q, want opencode-v2", variant.buildTools, variant.provider)
		}
	}
}

// TestMain runs the pre-warm phase before any test executes, when the
// smoke build tag is set. The pre-warm scaffolds each (provider,
// buildTools) image once and stores the tag in a package-level map so
// the per-test preflight can reuse it instead of paying the cold build
// cost on every test invocation.
//
// Set SANDMAN_RUN_SMOKE_E2E=1 to enable the expensive real-agent smoke cases.
// When that gate is unset, TestMain skips the pre-warm entirely so the smoke
// package starts quickly and only runs the lightweight helper tests.
// When the gate is enabled, SANDMAN_SMOKE_PREFETCH=1 turns on the optional
// pre-warm fan-out before the real-agent cases execute.
func TestMain(m *testing.M) {
	applySmokeModelOverrides()
	if os.Getenv("SANDMAN_RUN_SMOKE_E2E") == "1" && os.Getenv("SANDMAN_SMOKE_PREFETCH") == "1" {
		prewarmSmokeImages()
	}
	os.Exit(m.Run())
}

// prewarmSmokeImages builds every smoke variant in parallel and stores
// the resulting image tags in prebuiltSmokeImages. Failures are
// tolerated: a missing entry just means the test that needs it falls
// back to the in-test build path.
//
// Concurrency is capped at the number of variants via a semaphore
// so a slow container runtime does not have to back off.
func prewarmSmokeImages() {
	variants := smokePrewarmVariants
	if localLiveProvider("claude") {
		variants = append(append([]smokePrewarmVariant(nil), variants...), smokePrewarmVariant{provider: "claude", buildTools: "generic"})
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, len(variants))
	for _, v := range variants {
		v := v
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			tag, err := prewarmImageFunc(v.provider, v.buildTools)
			if err != nil || tag == "" {
				return
			}
			prebuiltSmokeImages.Store(v.provider+"-"+v.buildTools, tag)
		}()
	}
	wg.Wait()
}

// prewarmSmokeImage scaffolds a throwaway repo for the given
// (provider, buildTools) pair, appends smoke-only Dockerfile lines,
// and runs `podman build`. Returns the image tag on success, "" on
// failure (the caller treats failure as "no prebuilt image; fall
// back to the per-test build").
func prewarmSmokeImage(provider, buildTools string) (string, error) {
	repoDir, err := os.MkdirTemp("", "sandman-smoke-prewarm-")
	if err != nil {
		return "", fmt.Errorf("create prewarm repo dir: %w", err)
	}
	defer os.RemoveAll(repoDir)

	s := &scaffold.Scaffolder{}
	if err := s.Scaffold(repoDir, scaffold.Options{BuildTools: buildTools, Agent: provider}, smokePrompter{}); err != nil {
		return "", fmt.Errorf("scaffold prewarm: %w", err)
	}
	if err := addSmokeDockerDeps(repoDir, provider, buildTools); err != nil {
		return "", fmt.Errorf("add smoke docker deps: %w", err)
	}

	runtime, err := resolvePrewarmRuntime()
	if err != nil {
		return "", fmt.Errorf("resolve runtime: %w", err)
	}
	tag := fmt.Sprintf("sandman-smoke-%s-%s:prewarm", provider, buildTools)
	cmd := exec.Command(runtime, sandbox.ImageBuildArgs(tag, filepath.Join(repoDir, ".sandman", "Dockerfile"), repoDir)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("prewarm build: %w: %s", err, out)
	}
	return tag, nil
}

// resolvePrewarmRuntime returns the container runtime binary to use for
// pre-warm builds. Mirrors sandbox.ResolveRuntime but is duplicated
// here to keep this file self-contained under the smoke build tag.
func resolvePrewarmRuntime() (string, error) {
	return cachedContainerRuntime()
}

// smokePrewarmLookup returns the prebuilt image tag for the given
// (provider, buildTools) pair, or "" if no prebuilt image is
// available. Used by preflightSmokeImage to short-circuit the
// per-test build.
func smokePrewarmLookup(provider, buildTools string) string {
	if v, ok := prebuiltSmokeImages.Load(provider + "-" + buildTools); ok {
		if tag, ok := v.(string); ok {
			return tag
		}
	}
	return ""
}

// avoid an unused-import warning when this file is the only consumer
// of time.Now in the smoke build.
var _ = time.Now

// TestPrewarmFailureIsolation verifies that when one variant's build fails,
// the other variants still complete and populate the prebuiltSmokeImages map.
func TestPrewarmFailureIsolation(t *testing.T) {
	realFunc := prewarmImageFunc
	defer func() { prewarmImageFunc = realFunc }()

	prewarmImageFunc = func(provider, buildTools string) (string, error) {
		if provider == "opencode-v2" && buildTools == "elixir" {
			return "", fmt.Errorf("synthetic elixir build failure")
		}
		return "sandman-smoke-" + provider + "-" + buildTools + ":prewarm", nil
	}

	prebuiltSmokeImages = sync.Map{}

	prewarmSmokeImages()

	okVariants := []struct{ provider, buildTools string }{
		{"opencode-v2", "generic"},
		{"opencode-v2", "go"},
		{"opencode-v2", "python"},
		{"opencode-v2", "node"},
		{"opencode-v2", "dotnet"},
		{"opencode-v2", "rust"},
		{"opencode-v2", "java"},
		{"opencode-v2", "ruby"},
	}
	for _, v := range okVariants {
		tag := smokePrewarmLookup(v.provider, v.buildTools)
		if tag == "" {
			t.Errorf("expected prebuilt image for %s/%s after elixir failure, got empty string",
				v.provider, v.buildTools)
		}
	}

	if tag := smokePrewarmLookup("opencode-v2", "elixir"); tag != "" {
		t.Errorf("expected no prebuilt image for failed elixir variant, got %q", tag)
	}
}

// BenchmarkPrewarmParallelism verifies that prewarmSmokeImages runs all
// variants concurrently by measuring wall-clock time. If variants ran
// sequentially, elapsed time would be the sum of all delays (100ms).
// With true parallelism, elapsed time is dominated by the slowest
// variant (40ms). The test asserts elapsed is below the sequential sum
// and above the single-variant floor, with generous margins for CI variance.
func BenchmarkPrewarmParallelism(b *testing.B) {
	realFunc := prewarmImageFunc
	defer func() { prewarmImageFunc = realFunc }()

	variantDelays := map[string]time.Duration{
		"opencode-v2-generic": 10 * time.Millisecond,
		"opencode-v2-go":      20 * time.Millisecond,
		"opencode-v2-python":  30 * time.Millisecond,
		"opencode-v2-elixir":  40 * time.Millisecond,
		"opencode-v2-node":    50 * time.Millisecond,
		"opencode-v2-dotnet":  60 * time.Millisecond,
		"opencode-v2-rust":    70 * time.Millisecond,
		"opencode-v2-java":    80 * time.Millisecond,
		"opencode-v2-ruby":    90 * time.Millisecond,
	}

	prewarmImageFunc = func(provider, buildTools string) (string, error) {
		delay := variantDelays[provider+"-"+buildTools]
		time.Sleep(delay)
		return "sandman-smoke-" + provider + "-" + buildTools + ":prewarm", nil
	}

	var sumDelays, maxDelay time.Duration
	for _, d := range variantDelays {
		sumDelays += d
		if d > maxDelay {
			maxDelay = d
		}
	}

	for i := 0; i < b.N; i++ {
		prebuiltSmokeImages = sync.Map{}
		start := time.Now()
		prewarmSmokeImages()
		elapsed := time.Since(start)

		maxAcceptable := time.Duration(float64(sumDelays) * 1.5)
		if elapsed >= sumDelays || elapsed < maxDelay {
			b.Errorf("prewarm elapsed=%v, want >%v && <%v (parallelism broken: got sequential or faster-than-possible)",
				elapsed, maxDelay, maxAcceptable)
		}

		b.ReportMetric(float64(elapsed)/float64(maxDelay), "ratio_to_slowest_variant")
	}
}

// TestPrewarmSmokeLookup verifies that smokePrewarmLookup returns the
// correct tag for a variant after prewarmSmokeImages populates the map.
func TestPrewarmSmokeLookup(t *testing.T) {
	realFunc := prewarmImageFunc
	defer func() { prewarmImageFunc = realFunc }()

	prewarmImageFunc = func(provider, buildTools string) (string, error) {
		return "sandman-smoke-" + provider + "-" + buildTools + ":prewarm", nil
	}

	prebuiltSmokeImages = sync.Map{}
	prewarmSmokeImages()

	expected := "sandman-smoke-opencode-v2-generic:prewarm"
	if tag := smokePrewarmLookup("opencode-v2", "generic"); tag != expected {
		t.Errorf("smokePrewarmLookup(opencode-v2, generic) = %q, want %q", tag, expected)
	}
}
