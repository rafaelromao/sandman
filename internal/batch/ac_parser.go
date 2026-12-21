package batch

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// acceptanceHeadingRe matches a `## Acceptance criteria` line, case
// insensitive, with optional trailing whitespace. It is intentionally
// narrow: only the h2 form counts, because that is the level the
// issue template uses for AC sections.
var acceptanceHeadingRe = regexp.MustCompile(`(?im)^\s*##\s+acceptance\s+criteria\s*$`)

// anyHeadingRe matches any `## ...` heading; used to bound the
// acceptance-criteria section so paragraphs after a sibling `##`
// heading are not included in the AC set.
var anyHeadingRe = regexp.MustCompile(`(?m)^\s*##\s+`)

// acBulletRe matches `- [ ]` or `- [x]` bullets (case-insensitive x).
// The capture group is the bullet body, trimmed of leading whitespace.
var acBulletRe = regexp.MustCompile(`(?m)^\s*-\s*\[[ xX]\]\s*(.+?)\s*$`)

// goTestRunRe matches a bullet that begins with `go test -run`. It only
// selects the bullets the Decision oracle looks at; ParseGoTestLine decides
// whether a selected bullet may run.
var goTestRunRe = regexp.MustCompile(`(?i)^\s*go\s+test\s+-run\b`)

// ParseAcceptanceCriteria extracts the `go test -run` lines from the
// `## Acceptance criteria` section of an issue body. Anything outside
// the section, or that doesn't look like a `go test -run` line, is
// ignored. An empty result is meaningful: it means the issue did not
// declare ACs and the T1 oracle should report `No signal` rather than
// attempting to run an empty test plan.
func ParseAcceptanceCriteria(body string) []string {
	headingIdx := acceptanceHeadingRe.FindStringIndex(body)
	if headingIdx == nil {
		return nil
	}
	after := body[headingIdx[1]:]
	nextIdx := anyHeadingRe.FindStringIndex(after)
	section := after
	if nextIdx != nil {
		section = after[:nextIdx[0]]
	}
	matches := acBulletRe.FindAllStringSubmatch(section, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		line := strings.TrimSpace(m[1])
		if !goTestRunRe.MatchString(line) {
			continue
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseGoTestLine turns one acceptance-criteria bullet into the argument
// vector of a `go test -run` command, or refuses it. The Decision oracle
// starts the returned vector as a program; the bullet never reaches a shell.
// A bullet is accepted only when a shell would have read it as this one
// command, word for word, so text from a work item cannot run anything else.
//
// Accepted line grammar:
//
//	line    = "go" "test" run { flag | package }
//	run     = "-run" pattern | "-run=" pattern
//	flag    = "-v" | "-race" | "-short" | "-failfast" | "-cover"
//	        | name value | name "=" value
//	name    = "-count" | "-p" | "-parallel"   (value: decimal number)
//	        | "-timeout"                      (value: Go duration, "90s")
//	        | "-tags"                         (value: tags joined by ",")
//	        | "-shuffle"                      (value: "on", "off" or a number)
//	        | "-skip"                         (value: pattern)
//	package = a relative package pattern or an import path, made of
//	          letters, digits and "_", ".", "/", "-": "./...",
//	          "./internal/foo", "example.com/mod/pkg". Never absolute,
//	          never with a ".." element, never the "all", "std" or "cmd"
//	          pattern, and never starting with "...".
//
// The packages form one list: a package after a flag that follows the list
// is refused, because `go test` would hand it to the test binary instead.
//
// Words are separated by spaces or tabs and written in one of three ways,
// which may be joined in one word:
//
//   - Unquoted: ASCII letters, digits and "_", "-", ".", "/", ":", "=", ",",
//     "+", "^", plus a "$" that ends the word ("^TestFoo$").
//   - Single-quoted: any text without a single quote, taken as it is
//     ('TestA|TestB', 'Test[AB].*').
//   - Double-quoted: any text without a double quote, a backquote or a
//     backslash; "$" only right before the closing quote ("^(TestA|TestB)$").
//
// Quoted text never holds a control character (a byte below 0x20, or 0x7f):
// an argument cannot carry a NUL, and a line break is not one bullet.
//
// A pattern or a value never starts with "-". What a word is (flag, value or
// package) is decided after its quotes are removed, so quoting cannot pass a
// flag off as a package.
//
// Everything else is refused: shell operators and a second command ("|",
// "&&", ";", "&", parentheses, redirections), expansions ("$VAR", "$(...)",
// backquotes, "~", unquoted "*", "?", "[", "{"), backslashes outside single
// quotes, comments, a variable assignment before "go", any other program or
// `go` subcommand, and every flag outside the list above. That list holds
// only flags that neither make `go` start another program nor name a file;
// "-exec", "-toolexec", "-vettool", "-o", "-C", "-overlay" and the profile
// flags are refused for that reason. An unquoted glob character is refused
// even though a shell often passes it through, because its meaning depends
// on the files in the directory; quote the pattern instead.
func ParseGoTestLine(line string) ([]string, error) {
	words, err := splitACWords(line)
	if err != nil {
		return nil, err
	}
	if len(words) < 3 || words[0] != "go" || words[1] != "test" || (words[2] != "-run" && !strings.HasPrefix(words[2], "-run=")) {
		return nil, errors.New("not a `go test -run` command")
	}
	pattern, rest := strings.TrimPrefix(words[2], "-run="), words[3:]
	if words[2] == "-run" {
		if len(rest) == 0 {
			return nil, errors.New("-run has no pattern")
		}
		pattern, rest = rest[0], rest[1:]
	}
	if pattern == "" || strings.HasPrefix(pattern, "-") {
		return nil, fmt.Errorf("-run pattern %q is empty or starts with a dash", pattern)
	}
	inPackages, packagesEnded := false, false
	for i := 0; i < len(rest); i++ {
		if !strings.HasPrefix(rest[i], "-") {
			switch {
			case !isACPackage(rest[i]):
				return nil, fmt.Errorf("package %q is absolute, leaves the worktree or names packages outside it", rest[i])
			case packagesEnded:
				return nil, fmt.Errorf("package %q after the package list ended", rest[i])
			}
			inPackages = true
			continue
		}
		if inPackages {
			inPackages, packagesEnded = false, true
		}
		name, value, hasValue := strings.Cut(rest[i], "=")
		accepts, known := acFlagValues[name]
		switch {
		case !known:
			return nil, fmt.Errorf("flag %q is not accepted", name)
		case accepts == nil && hasValue:
			return nil, fmt.Errorf("flag %q takes no value", name)
		case accepts == nil:
			continue
		}
		if !hasValue {
			if i++; i >= len(rest) {
				return nil, fmt.Errorf("flag %q has no value", name)
			}
			value = rest[i]
		}
		if strings.HasPrefix(value, "-") || !accepts(value) {
			return nil, fmt.Errorf("flag %q does not accept the value %q", name, value)
		}
	}
	return words, nil
}

// acFlagValues is the allowlist of `go test` flags a bullet may carry besides
// -run. None of them makes `go` start another program or names a file. A nil
// entry is a boolean flag, which takes no value; any other entry takes
// exactly one value and reports whether it accepts it.
var acFlagValues = map[string]func(string) bool{
	"-v":        nil,
	"-race":     nil,
	"-short":    nil,
	"-failfast": nil,
	"-cover":    nil,
	"-count":    isDecimal,
	"-p":        isDecimal,
	"-parallel": isDecimal,
	"-timeout":  func(v string) bool { _, err := time.ParseDuration(v); return err == nil },
	"-tags":     acTagsRe.MatchString,
	"-shuffle":  func(v string) bool { return v == "on" || v == "off" || isDecimal(v) },
	"-skip":     func(v string) bool { return v != "" },
}

// acPackageRe matches the characters of a relative or import-path package
// pattern. It leaves out a leading slash; isACPackage refuses the rest.
var acPackageRe = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_./-]*$`)

// acMetaPackages are the `go` package patterns that name packages beyond the
// worktree's module: its dependencies, the standard library, Go's commands.
var acMetaPackages = []string{"all", "std", "cmd"}

// isACPackage reports whether word is a package pattern a bullet may use: a
// relative pattern or an import path that is not absolute, has no
// parent-directory element, is not a meta-pattern and does not start with a
// wildcard. An import path may still name a package outside the worktree,
// such as a standard library one; `go test` then tests Go's own copy.
func isACPackage(word string) bool {
	return acPackageRe.MatchString(word) &&
		!slices.Contains(strings.Split(word, "/"), "..") &&
		!slices.Contains(acMetaPackages, word) &&
		!strings.HasPrefix(word, "...")
}

// acTagsRe matches a comma-separated list of build tags.
var acTagsRe = regexp.MustCompile(`^[A-Za-z0-9_.]+(,[A-Za-z0-9_.]+)*$`)

// splitACWords splits a bullet into words the way a shell would, for the
// subset of shell syntax that only ever yields literal text.
func splitACWords(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == ' ' || c == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated single quote")
			}
			if err := refuseControlBytes(line[i+1 : i+1+end]); err != nil {
				return nil, err
			}
			word.WriteString(line[i+1 : i+1+end])
			inWord = true
			i += end + 1
		case c == '"':
			end := strings.IndexByte(line[i+1:], '"')
			if end < 0 {
				return nil, errors.New("unterminated double quote")
			}
			quoted := line[i+1 : i+1+end]
			if err := refuseControlBytes(quoted); err != nil {
				return nil, err
			}
			for j := 0; j < len(quoted); j++ {
				switch q := quoted[j]; {
				case q == '`' || q == '\\', q == '$' && j != len(quoted)-1:
					return nil, fmt.Errorf("%q inside double quotes is not plain text to a shell", string(q))
				}
			}
			word.WriteString(quoted)
			inWord = true
			i += end + 1
		case isPlainWordByte(c), c == '$' && endsWord(line, i+1):
			word.WriteByte(c)
			inWord = true
		default:
			return nil, fmt.Errorf("unquoted %q is not plain text to a shell", string(c))
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}

// refuseControlBytes refuses quoted text that holds a control character.
func refuseControlBytes(quoted string) error {
	for i := 0; i < len(quoted); i++ {
		if c := quoted[i]; c < 0x20 || c == 0x7f {
			return fmt.Errorf("control character %q inside quotes is not accepted", string(c))
		}
	}
	return nil
}

// isPlainWordByte reports whether a shell reads c as itself wherever it
// appears in an unquoted word.
func isPlainWordByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("_-./:=,+^", c) >= 0
}

// endsWord reports whether the word being read ends at line[i].
func endsWord(line string, i int) bool {
	return i >= len(line) || line[i] == ' ' || line[i] == '\t'
}
