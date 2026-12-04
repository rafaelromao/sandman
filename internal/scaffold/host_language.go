package scaffold

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

type hostLanguagePrompter struct {
	Prompter
	selectedHost bool
}

var defaultHostLanguageVersionProbe = probeHostLanguageVersion

var hostElixirVersionPattern = regexp.MustCompile(`^([0-9]+\.[0-9]+\.[0-9]+)-otp-([0-9]+)$`)
var hostElixirRuntimePattern = regexp.MustCompile(`(?m)^Erlang/OTP ([0-9]+)(?:\s|$)`)
var hostElixirBuildPattern = regexp.MustCompile(`(?m)^Elixir ([0-9]+\.[0-9]+\.[0-9]+) \(compiled with Erlang/OTP ([0-9]+)\)\s*$`)

func (p *hostLanguagePrompter) Select(message string, choices []string) (string, error) {
	selected, err := p.Prompter.Select(message, append([]string{"host"}, choices...))
	if errors.Is(err, io.EOF) || (err == nil && (selected == "host" || selected == "")) {
		p.selectedHost = true
		return "latest", nil
	}
	return selected, err
}

func (s *Scaffolder) resolveLanguageWithHost(r versionResolver, root, selector string, p Prompter) (string, error) {
	version, _, err := s.resolveLanguageWithHostSelection(r, root, selector, p)
	return version, err
}

func (s *Scaffolder) resolveLanguageWithHostSelection(r versionResolver, root, selector string, p Prompter) (string, bool, error) {
	if strings.TrimSpace(selector) != "" {
		version, err := resolveVersion(r, root, selector, p)
		return version, false, err
	}
	_, found, err := r.hintReader(root)
	if err != nil {
		return "", false, err
	}
	if found {
		version, err := resolveVersion(r, root, selector, p)
		return version, false, err
	}
	host, err := s.hostLanguageVersion(r.miseTool)
	if err != nil {
		version, err := resolveVersion(r, root, selector, p)
		return version, false, err
	}
	if p == nil {
		return host, true, nil
	}
	wrapped := &hostLanguagePrompter{Prompter: p}
	resolved, err := resolveVersion(r, root, selector, wrapped)
	if err != nil {
		return "", false, err
	}
	if wrapped.selectedHost {
		return host, true, nil
	}
	return resolved, false, nil
}

// hostLanguageVersion uses only unambiguous stable version strings. Project
// hints and explicit selectors take precedence at the call site.
func (s *Scaffolder) hostLanguageVersion(tool string) (string, error) {
	probe := s.HostVersion
	if probe == nil {
		probe = defaultHostLanguageVersionProbe
	}
	version, err := probe(tool)
	version = strings.TrimPrefix(version, "v")
	valid := sharedVersionPattern.MatchString(version)
	if tool == "elixir" {
		valid = hostElixirVersionPattern.MatchString(version)
	}
	if err != nil || !valid {
		return "", fmt.Errorf("host %s version unavailable", tool)
	}
	return version, nil
}

func probeHostLanguageVersion(tool string) (string, error) {
	command := tool
	if tool == "rust" {
		command = "rustc"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if tool == "erlang" {
		const readOTPVersion = `case file:read_file(filename:join([code:root_dir(),"releases",erlang:system_info(otp_release),"OTP_VERSION"])) of {ok,V} -> io:put_chars(V); _ -> halt(1) end, halt().`
		out, err := exec.CommandContext(ctx, "erl", "-noshell", "-eval", readOTPVersion).Output()
		version := strings.TrimSpace(string(out))
		if err != nil || !sharedVersionPattern.MatchString(version) {
			return "", fmt.Errorf("host OTP patch version unavailable")
		}
		return version, nil
	}
	out, err := exec.CommandContext(ctx, command, "--version").CombinedOutput()
	if err != nil {
		return "", err
	}
	if tool == "elixir" {
		runtime := hostElixirRuntimePattern.FindStringSubmatch(string(out))
		build := hostElixirBuildPattern.FindStringSubmatch(string(out))
		if len(runtime) == 2 && len(build) == 3 && runtime[1] == build[2] {
			return build[1] + "-otp-" + runtime[1], nil
		}
		return "", fmt.Errorf("host elixir and OTP versions unavailable or mismatched")
	}
	fields := strings.Fields(string(out))
	var version string
	switch tool {
	case "go":
		if len(fields) >= 3 && fields[0] == "go" && fields[1] == "version" {
			version = strings.TrimPrefix(fields[2], "go")
		}
	case "node", "dotnet":
		if len(fields) == 1 {
			version = strings.TrimPrefix(fields[0], "v")
		}
	case "python", "ruby", "rust":
		if len(fields) >= 2 && strings.EqualFold(fields[0], command) {
			version = fields[1]
		}
	case "java":
		if len(fields) >= 2 && (fields[0] == "openjdk" || fields[0] == "java") {
			version = strings.Trim(fields[1], `"`)
		}
	}
	if sharedVersionPattern.MatchString(version) {
		return version, nil
	}
	return "", fmt.Errorf("host %s version unavailable", tool)
}
