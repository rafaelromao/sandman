package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// secretMountingRecipe is the shape of the generated Python install step.
const secretMountingRecipe = "FROM debian\nRUN --mount=type=secret,id=github_token if [ -s /run/secrets/github_token ]; then export GITHUB_TOKEN=\"$(cat /run/secrets/github_token)\"; fi; mise use -g --pin python@3.13.3\n"

func writeRecipe(t *testing.T, recipe string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(path, []byte(recipe), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImageBuildCredentialsStayOutOfArguments(t *testing.T) {
	for _, selected := range []string{"", "GH_TOKEN", "GITHUB_TOKEN", "MISE_GITHUB_TOKEN"} {
		t.Run(selected, func(t *testing.T) {
			for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "MISE_GITHUB_TOKEN"} {
				t.Setenv(name, "")
			}
			if selected != "" {
				t.Setenv(selected, "fixture-credential-do-not-persist")
			}
			args := ImageBuildArgs("image", writeRecipe(t, secretMountingRecipe), "context")
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "fixture-credential") || strings.Contains(joined, "--build-arg") {
				t.Fatal("credential must use a transient secret, never argv or build args")
			}
			if selected == "" && strings.Contains(joined, "--secret") {
				t.Fatal("unauthenticated local builds must remain supported")
			}
			if selected != "" && !strings.Contains(joined, "--secret=id=github_token,src="+selected+",type=env") {
				t.Fatalf("missing environment-backed secret: %v", args)
			}
			if args[len(args)-1] != "context" {
				t.Fatal("build context must follow secret options")
			}
		})
	}
}

func TestImageBuildMiseCredentialSurvivesGitHubTestShims(t *testing.T) {
	t.Setenv("MISE_GITHUB_TOKEN", "real-build-credential")
	t.Setenv("GITHUB_TOKEN", "fake")
	t.Setenv("GH_TOKEN", "fake")
	args := strings.Join(ImageBuildArgs("image", writeRecipe(t, secretMountingRecipe), "context"), " ")
	if !strings.Contains(args, "src=MISE_GITHUB_TOKEN,") || strings.Contains(args, "real-build-credential") {
		t.Fatal("build authentication must use the dedicated mise token without disclosing it")
	}
}

// The token is offered only to a recipe that mounts the github_token secret.
func TestImageBuildOffersTheTokenOnlyToARecipeThatMountsIt(t *testing.T) {
	t.Setenv("MISE_GITHUB_TOKEN", "fixture-credential-do-not-persist")
	for _, tc := range []struct {
		name, recipe string
		want         bool
	}{
		{"generated python step", secretMountingRecipe, true},
		{"options in another order", "FROM debian\nRUN --mount=id=github_token,type=secret true\n", true},
		{"named by its target", "FROM debian\nRUN --mount=type=secret,target=/run/secrets/github_token true\n", true},
		{"continued RUN line", "FROM debian\nRUN set -e; \\\n    --mount=type=secret,id=github_token true\n", true},
		{"no mount", "FROM debian\nRUN mise use -g --pin go@1.26.3\n", false},
		{"another secret", "FROM debian\nRUN --mount=type=secret,id=other true\n", false},
		{"another id at the token's path", "FROM debian\nRUN --mount=type=secret,id=other,target=/run/secrets/github_token true\n", false},
		{"cache mount with the same id", "FROM debian\nRUN --mount=type=cache,id=github_token true\n", false},
		{"commented out", "FROM debian\n# RUN --mount=type=secret,id=github_token true\nRUN true\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Contains(strings.Join(ImageBuildArgs("image", writeRecipe(t, tc.recipe), "context"), " "), "--secret")
			if got != tc.want {
				t.Fatalf("secret offered = %v, want %v for recipe:\n%s", got, tc.want, tc.recipe)
			}
		})
	}
}

// A Dockerfile that cannot be read gets no secret; the build reports the
// missing file itself.
func TestImageBuildOffersNoTokenWhenTheRecipeCannotBeRead(t *testing.T) {
	t.Setenv("MISE_GITHUB_TOKEN", "fixture-credential-do-not-persist")
	args := ImageBuildArgs("image", filepath.Join(t.TempDir(), "missing", "Dockerfile"), "context")
	if strings.Contains(strings.Join(args, " "), "--secret") {
		t.Fatalf("secret offered to a recipe that could not be read: %v", args)
	}
}
