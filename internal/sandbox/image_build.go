package sandbox

import (
	"os"
	"path"
	"strings"
)

// githubTokenSecret is the build secret id a recipe mounts to authenticate
// GitHub downloads, at /run/secrets/github_token.
const githubTokenSecret = "github_token"

// ImageBuildArgs shares the image-build authentication contract with prewarm
// builders. The token is offered only to a Dockerfile that mounts the
// github_token secret (see mountsGitHubToken), and only the environment
// variable name reaches argv; the runtime mounts its value transiently at
// /run/secrets/github_token for those RUN steps. A Dockerfile that cannot be
// read is offered nothing: the build itself reports the read failure.
func ImageBuildArgs(tag, dockerfile, contextDir string) []string {
	args := []string{"build", "-t", tag, "-f", dockerfile}
	if recipe, err := os.ReadFile(dockerfile); err == nil && mountsGitHubToken(recipe) {
		for _, name := range []string{"MISE_GITHUB_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"} {
			if strings.TrimSpace(os.Getenv(name)) != "" {
				args = append(args, "--secret=id="+githubTokenSecret+",src="+name+",type=env")
				break
			}
		}
	}
	return append(args, contextDir)
}

// mountsGitHubToken reports whether a Dockerfile mounts the github_token
// build secret: a --mount= flag whose options say type=secret and whose
// secret id is github_token. The id is the id= option or, without one, the
// last element of the target path, as BuildKit defaults it. A flag on a
// continued RUN line counts; one on a comment line does not.
func mountsGitHubToken(recipe []byte) bool {
	for _, line := range strings.Split(string(recipe), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if options, ok := strings.CutPrefix(field, "--mount="); ok && mountsSecret(options, githubTokenSecret) {
				return true
			}
		}
	}
	return false
}

// mountsSecret reports whether one --mount option list mounts secret id.
func mountsSecret(options, id string) bool {
	var kind, mountedID, target string
	for _, option := range strings.Split(strings.Trim(options, `"'`), ",") {
		key, value, _ := strings.Cut(option, "=")
		switch strings.ToLower(key) {
		case "type":
			kind = value
		case "id":
			mountedID = value
		case "target", "dst", "destination":
			target = value
		}
	}
	if mountedID == "" && target != "" {
		mountedID = path.Base(target)
	}
	return kind == "secret" && mountedID == id
}
