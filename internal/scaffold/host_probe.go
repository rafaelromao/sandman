package scaffold

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/rafaelromao/sandman/internal/hostprobe"
)

// hostProbeTimeout bounds everything one host tool probe runs. A variable so
// tests can shorten it.
var hostProbeTimeout = 3 * time.Second

// hostProbe runs the commands of one tool's version probe under a single
// deadline, so a probe that needs several commands (RTK's version, then its
// hook check) cannot take several timeouts. Each command runs through the
// shared host-probe boundary, which kills its process group at the deadline,
// bounds pipe draining and honors operator signals.
type hostProbe struct{ deadline time.Time }

func newHostProbe() *hostProbe {
	return &hostProbe{deadline: time.Now().Add(hostProbeTimeout)}
}

// remaining is what is left of the probe's deadline.
func (p *hostProbe) remaining() (time.Duration, error) {
	left := time.Until(p.deadline)
	if left <= 0 {
		return 0, context.DeadlineExceeded
	}
	return left, nil
}

// output runs name with args and returns its standard output.
func (p *hostProbe) output(name string, args ...string) ([]byte, error) {
	left, err := p.remaining()
	if err != nil {
		return nil, err
	}
	return hostprobe.Output(left, name, args...)
}

// combinedOutput is output for tools that print their version on standard
// error, such as `java -version`.
func (p *hostProbe) combinedOutput(name string, args ...string) ([]byte, error) {
	left, err := p.remaining()
	if err != nil {
		return nil, err
	}
	return hostprobe.CombinedOutput(left, name, args...)
}

// goAnalyzerModules maps the analyzers installed with `go install` to the
// module whose version their build metadata records.
var goAnalyzerModules = map[string]string{
	"gocognit": "github.com/uudashr/gocognit",
	"gocyclo":  "github.com/fzipp/gocyclo",
}

// toolVersionParsers read the version a tool prints for `--version`, from the
// shapes the real tools print (checked against the installed tools, not
// assumed). A parser returns "" when the output is not the shape it expects, so
// an unrelated executable of the same name is never trusted.
var toolVersionParsers = map[string]func(output string) string{
	"mise":   fieldsParser(firstField),
	"eslint": fieldsParser(onlyField),                   // `v10.8.0`
	"radon":  fieldsParser(bareOrNamedVersion("radon")), // `6.0.1`
	"flog":   fieldsParser(namedVersion("flog")),
	"credo":  fieldsParser(credoVersion),
	"pmd":    pmdVersion, // a banner, then `PMD 7.27.0 (<sha>, <date>)`
}

// pmdVersionLine is the line PMD prints its version on, after its banner:
// `PMD 7.27.0 (<sha>, <date>)`. A line holding only `PMD <version>` is accepted
// too; anything else that merely mentions PMD is not.
var pmdVersionLine = regexp.MustCompile(`(?m)^PMD ([0-9]+\.[0-9]+\.[0-9]+)(?: \(|[ \t]*$)`)

func pmdVersion(output string) string {
	if match := pmdVersionLine.FindStringSubmatch(output); match != nil {
		return match[1]
	}
	return ""
}

func credoVersion(fields []string) string {
	if v := onlyField(fields); sharedVersionPattern.MatchString(v) {
		return v
	}
	if v := namedVersion("Credo")(fields); sharedVersionPattern.MatchString(v) {
		return v
	}
	return ""
}

// fieldsParser adapts a parser of whitespace-separated fields.
func fieldsParser(parse func(fields []string) string) func(output string) string {
	return func(output string) string { return parse(strings.Fields(output)) }
}

func firstField(fields []string) string {
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func onlyField(fields []string) string {
	if len(fields) != 1 {
		return ""
	}
	return fields[0]
}

// namedVersion parses `<name> <version>`.
func namedVersion(name string) func(fields []string) string {
	return func(fields []string) string {
		if len(fields) != 2 || fields[0] != name {
			return ""
		}
		return fields[1]
	}
}

// bareOrNamedVersion parses `<version>` or `<name> <version>`.
func bareOrNamedVersion(name string) func(fields []string) string {
	named := namedVersion(name)
	return func(fields []string) string {
		if v := onlyField(fields); v != "" {
			return v
		}
		return named(fields)
	}
}

// probeSharedToolVersion reads the version of a tool Sandman pins in the
// generated Dockerfile from the copy installed on this host. Every command it
// runs shares one deadline and goes through the bounded host-probe boundary.
func probeSharedToolVersion(tool string) (string, error) {
	probe := newHostProbe()
	if module, ok := goAnalyzerModules[tool]; ok {
		return probeGoModuleVersion(probe, tool, module)
	}
	if tool == "dotnet-crap" {
		return probeDotnetCrapVersion(probe)
	}
	_, isAgent := agentInstallers[tool]
	_, parsed := toolVersionParsers[tool]
	if tool != "rtk" && !parsed && !isAgent {
		return "", fmt.Errorf("unsupported host tool %q", tool)
	}
	out, err := probe.output(tool, "--version")
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(out))
	switch {
	case tool == "rtk":
		return probeRTKVersion(probe, fields)
	case parsed:
		if version := toolVersionParsers[tool](string(out)); version != "" {
			return version, nil
		}
		return "", fmt.Errorf("unrecognized %s version", tool)
	default:
		parse := agentInstallers[tool].parseHostVersion
		if parse == nil {
			return "", fmt.Errorf("unsupported host tool %q", tool)
		}
		return parse(fields)
	}
}

// probeRTKVersion accepts only a real RTK that supports the OpenCode hook:
// an unrelated `rtk` executable, or an older RTK, must not be selected.
func probeRTKVersion(probe *hostProbe, fields []string) (string, error) {
	if len(fields) != 2 || fields[0] != "rtk" {
		return "", fmt.Errorf("unrecognized rtk version")
	}
	if _, err := probe.output("rtk", "hook", "opencode", "--help"); err != nil {
		return "", err
	}
	return fields[1], nil
}

// probeGoModuleVersion reads an analyzer's version from the module metadata
// `go version -m` finds in its binary.
func probeGoModuleVersion(probe *hostProbe, tool, module string) (string, error) {
	path, err := exec.LookPath(tool)
	if err != nil {
		return "", err
	}
	out, err := probe.output("go", "version", "-m", path)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "mod" && fields[1] == module &&
			sharedVersionPattern.MatchString(strings.TrimPrefix(fields[2], "v")) {
			return fields[2], nil
		}
	}
	return "", fmt.Errorf("unrecognized %s module version", tool)
}

// probeDotnetCrapVersion reads the version of the Crap4DotNet global tool
// that provides the `dotnet-crap` command.
func probeDotnetCrapVersion(probe *hostProbe) (string, error) {
	if _, err := exec.LookPath("dotnet-crap"); err != nil {
		return "", err
	}
	out, err := probe.output("dotnet", "tool", "list", "--global")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && strings.EqualFold(fields[0], "crap4dotnet") &&
			fields[2] == "dotnet-crap" && sharedVersionPattern.MatchString(fields[1]) {
			return fields[1], nil
		}
	}
	return "", fmt.Errorf("unrecognized dotnet-crap global tool")
}
