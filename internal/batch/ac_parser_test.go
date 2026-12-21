package batch

import (
	"reflect"
	"strings"
	"testing"
)

// TestParseAcceptanceCriteria_ExtractsGoTestRunLines pins the
// contract that the T1 decision oracle relies on: each `- [ ]` bullet
// under a `## Acceptance criteria` heading is a single `go test -run`
// shell line. Anything outside the AC section is ignored; anything
// unparseable is silently dropped (the caller treats no parseable
// lines as `No signal`).
func TestParseAcceptanceCriteria_ExtractsGoTestRunLines(t *testing.T) {
	t.Parallel()
	body := `## Acceptance criteria

- [ ] go test -run TestFoo ./internal/foo/...
- [ ] go test -run TestBar ./internal/bar/...

## Other section

- [ ] this is not a go test line
`
	got := ParseAcceptanceCriteria(body)
	want := []string{
		"go test -run TestFoo ./internal/foo/...",
		"go test -run TestBar ./internal/bar/...",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseAcceptanceCriteria = %v, want %v", got, want)
	}
}

// TestParseAcceptanceCriteria_NoSectionReturnsEmpty pins the
// `No signal` boundary: when the body has no `## Acceptance criteria`
// section at all, the parser returns an empty slice. The T1 oracle
// turns that into `OracleNoSignal`.
func TestParseAcceptanceCriteria_NoSectionReturnsEmpty(t *testing.T) {
	t.Parallel()
	body := `## Something else

- [ ] go test -run TestZ ./internal/z/...
`
	got := ParseAcceptanceCriteria(body)
	if len(got) != 0 {
		t.Errorf("expected empty slice, got %v", got)
	}
}

// TestParseAcceptanceCriteria_StopsAtNextHeading pins the section
// boundary: a second `##` heading closes the AC section even if it
// appears in the middle of the file.
func TestParseAcceptanceCriteria_StopsAtNextHeading(t *testing.T) {
	t.Parallel()
	body := `## Acceptance criteria

- [ ] go test -run TestA ./internal/a/...

## Architecture summary

- [ ] go test -run TestB ./internal/b/...
`
	got := ParseAcceptanceCriteria(body)
	want := []string{"go test -run TestA ./internal/a/..."}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseAcceptanceCriteria = %v, want %v", got, want)
	}
}

// TestParseAcceptanceCriteria_HandlesCheckedAndUnchecked pins that
// the parser doesn't care whether the checkbox is `[ ]` or `[x]`. Both
// carry the same `go test -run` line and both belong in the aggregate.
func TestParseAcceptanceCriteria_HandlesCheckedAndUnchecked(t *testing.T) {
	t.Parallel()
	body := `## Acceptance criteria

- [ ] go test -run TestA ./internal/a/...
- [x] go test -run TestB ./internal/b/...
`
	got := ParseAcceptanceCriteria(body)
	want := []string{
		"go test -run TestA ./internal/a/...",
		"go test -run TestB ./internal/b/...",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseAcceptanceCriteria = %v, want %v", got, want)
	}
}

// acceptedGoTestLines is the accepted line grammar by example: each bullet
// and the argument vector it stands for.
var acceptedGoTestLines = []struct {
	name string
	line string
	want []string
}{
	{"pattern and package", "go test -run TestFoo ./internal/foo/...", []string{"go", "test", "-run", "TestFoo", "./internal/foo/..."}},
	{"several packages and extra spacing", "go test  -run TestFoo\t./internal/foo ./internal/bar/... example.com/mod/pkg", []string{"go", "test", "-run", "TestFoo", "./internal/foo", "./internal/bar/...", "example.com/mod/pkg"}},
	{"pattern only", "go test -run TestFoo", []string{"go", "test", "-run", "TestFoo"}},
	{"run flag with equals", "go test -run=TestFoo ./...", []string{"go", "test", "-run=TestFoo", "./..."}},
	{"single-quoted alternation", "go test -run 'TestA|TestB' ./...", []string{"go", "test", "-run", "TestA|TestB", "./..."}},
	{"single quotes keep every character", `go test -run 'Test\d+ [AB].*$x' ./...`, []string{"go", "test", "-run", `Test\d+ [AB].*$x`, "./..."}},
	{"quoted text joins its word", "go test -run='TestA|TestB' ./...", []string{"go", "test", "-run=TestA|TestB", "./..."}},
	{"double-quoted anchored alternation", `go test -run "^(TestA|TestB)$" ./...`, []string{"go", "test", "-run", "^(TestA|TestB)$", "./..."}},
	{"unquoted anchored pattern", "go test -run ^TestA$ ./...", []string{"go", "test", "-run", "^TestA$", "./..."}},
	{"unquoted plain regex characters", "go test -run TestA.+/sub_case:1,2 ./...", []string{"go", "test", "-run", "TestA.+/sub_case:1,2", "./..."}},
	{"boolean flags", "go test -run TestA -v -race -short -failfast -cover ./...", []string{"go", "test", "-run", "TestA", "-v", "-race", "-short", "-failfast", "-cover", "./..."}},
	{"value flags as separate words", "go test -run TestA -count 1 -timeout 2m30s -tags e2e,smoke -p 1 -parallel 4 -skip 'TestB|TestC' -shuffle on ./...", []string{"go", "test", "-run", "TestA", "-count", "1", "-timeout", "2m30s", "-tags", "e2e,smoke", "-p", "1", "-parallel", "4", "-skip", "TestB|TestC", "-shuffle", "on", "./..."}},
	{"flags before the package list", "go test -run TestA -v -count=1 ./internal/a ./internal/b", []string{"go", "test", "-run", "TestA", "-v", "-count=1", "./internal/a", "./internal/b"}},
	{"non-ASCII inside quotes", "go test -run 'Tést' ./...", []string{"go", "test", "-run", "Tést", "./..."}},
	{"value flags with equals after packages", "go test -run TestA ./... -count=1 -timeout=90s -tags=e2e -p=2 -parallel=8 -skip=TestB -shuffle=12345", []string{"go", "test", "-run", "TestA", "./...", "-count=1", "-timeout=90s", "-tags=e2e", "-p=2", "-parallel=8", "-skip=TestB", "-shuffle=12345"}},
}

// TestParseGoTestLine_Accepts pins the accepted line grammar: each bullet
// becomes exactly its argument vector.
func TestParseGoTestLine_Accepts(t *testing.T) {
	t.Parallel()
	for _, tc := range acceptedGoTestLines {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseGoTestLine(tc.line)
			if err != nil {
				t.Fatalf("ParseGoTestLine(%q): %v", tc.line, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseGoTestLine(%q) = %q, want %q", tc.line, got, tc.want)
			}
		})
	}
}

// TestParseGoTestLine_AcceptedLinesMeanTheSameToAShell pins the property the
// grammar exists for: an accepted bullet needs no shell, because a real shell
// splits it into the very same words. A bullet for which that is not true
// must be refused, never accepted with another meaning.
//
// It runs /bin/sh, so it does not run in parallel.
func TestParseGoTestLine_AcceptedLinesMeanTheSameToAShell(t *testing.T) {
	for _, tc := range acceptedGoTestLines {
		t.Run(tc.name, func(t *testing.T) {
			got := shellWords(t, tc.line)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("sh reads %q as %q, the grammar as %q", tc.line, got, tc.want)
			}
		})
	}
}

// TestParseGoTestLine_Refuses pins what the grammar never lets through: a
// bullet that a shell would not have read as one plain `go test -run`
// command, and any argument that could make `go` run another program or
// write outside the worktree.
func TestParseGoTestLine_Refuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		line string
		want string // a fragment of the refusal
	}{
		{"pipe", "go test -run TestA ./... | tee out.log", `"|"`},
		{"and-list", "go test -run TestA ./... && rm -rf build", `"&"`},
		{"second command", "go test -run TestA ./...; curl example.com", `";"`},
		{"background", "go test -run TestA ./... &", `"&"`},
		{"subshell", "go test -run (TestA) ./...", `"("`},
		{"output redirection", "go test -run TestA ./... > out.log", `">"`},
		{"input redirection", "go test -run TestA ./... < in.txt", `"<"`},
		{"variable", "go test -run $PATTERN ./...", `"$"`},
		{"braced variable", "go test -run ${PATTERN} ./...", `"$"`},
		{"command substitution", "go test -run $(cat pattern) ./...", `"$"`},
		{"backquotes", "go test -run `cat pattern` ./...", "\"`\""},
		{"tilde", "go test -run TestA ~/pkg", `"~"`},
		{"dollar inside a word", "go test -run a$b ./...", `"$"`},
		{"dollar before single quotes", "go test -run ^A$'x' ./...", `"$"`},
		{"dollar before double quotes", `go test -run ^A$"x" ./...`, `"$"`},
		{"variable in double quotes", `go test -run "$PATTERN" ./...`, `"$"`},
		{"dollar inside double quotes", `go test -run "a$b" ./...`, `"$"`},
		{"backquotes in double quotes", "go test -run \"`cat pattern`\" ./...", "\"`\""},
		{"backslash in double quotes", `go test -run "Test\d+" ./...`, `"\\"`},
		{"unquoted glob star", "go test -run TestFoo.* ./...", `"*"`},
		{"unquoted glob bracket", "go test -run Test[AB] ./...", `"["`},
		{"unquoted glob question mark", "go test -run TestFo? ./...", `"?"`},
		{"brace expansion", "go test -run Test{A,B} ./...", `"{"`},
		{"unquoted backslash", `go test -run Test\d+ ./...`, `"\\"`},
		{"comment", "go test -run TestA ./... # the main check", `"#"`},
		{"history expansion", "go test -run !TestA ./...", `"!"`},
		{"unterminated single quote", "go test -run 'TestA ./...", "unterminated single quote"},
		{"unterminated double quote", `go test -run "TestA ./...`, "unterminated double quote"},
		{"non-ASCII outside quotes", "go test -run Tést ./...", "is not plain text"},
		{"NUL in single quotes", "go test -run 'Test\x00A' ./...", "control character"},
		{"control character in single quotes", "go test -run 'Test\x01A' ./...", "control character"},
		{"DEL in single quotes", "go test -run 'Test\x7fA' ./...", "control character"},
		{"newline in single quotes", "go test -run 'Test\nA' ./...", "control character"},
		{"tab in single quotes", "go test -run 'Test\tA' ./...", "control character"},
		{"NUL in double quotes", "go test -run \"Test\x00A\" ./...", "control character"},
		{"carriage return in double quotes", "go test -run \"Test\rA\" ./...", "control character"},
		{"environment assignment first", "FOO=1 go test -run TestA ./...", "`go test -run`"},
		{"another program", "gofmt test -run TestA ./...", "`go test -run`"},
		{"uppercase program", "Go Test -run TestA ./...", "`go test -run`"},
		{"another subcommand", "go run -run TestA ./...", "`go test -run`"},
		{"run flag not first", "go test ./... -run TestA", "`go test -run`"},
		{"bare go", "go", "`go test -run`"},
		{"empty line", "", "`go test -run`"},
		{"missing pattern", "go test -run", "pattern"},
		{"empty pattern with equals", "go test -run= ./...", "pattern"},
		{"empty quoted pattern", "go test -run '' ./...", "pattern"},
		{"pattern that looks like a flag", "go test -run -v ./...", "pattern"},
		{"quoted pattern that looks like a flag", "go test -run '-exec' ./...", "pattern"},
		{"exec flag", "go test -run TestA -exec /bin/sh ./...", `"-exec"`},
		{"exec flag with equals", "go test -run TestA -exec=/bin/sh ./...", `"-exec"`},
		{"double-dash exec flag", "go test -run TestA --exec /bin/sh ./...", `"--exec"`},
		{"exec flag after a boolean", `go test -run TestA -v -exec 'sh -c "id" --' ./...`, `"-exec"`},
		{"toolexec flag", "go test -run TestA -toolexec /bin/sh ./...", `"-toolexec"`},
		{"vettool flag", "go test -run TestA -vettool /bin/sh ./...", `"-vettool"`},
		{"output flag", "go test -run TestA -o /tmp/x.test ./...", `"-o"`},
		{"compile-only flag", "go test -run TestA -c ./...", `"-c"`},
		{"args flag", "go test -run TestA ./... -args -x", `"-args"`},
		{"directory flag", "go test -run TestA -C /tmp ./...", `"-C"`},
		{"linker flags", "go test -run TestA -ldflags=-extld=/bin/sh ./...", `"-ldflags"`},
		{"compiler flags", "go test -run TestA -gcflags=-S ./...", `"-gcflags"`},
		{"overlay flag", "go test -run TestA -overlay overlay.json ./...", `"-overlay"`},
		{"modfile flag", "go test -run TestA -modfile other.mod ./...", `"-modfile"`},
		{"cover profile flag", "go test -run TestA -coverprofile=/tmp/c.out ./...", `"-coverprofile"`},
		{"cpu profile flag", "go test -run TestA -cpuprofile cpu.out ./...", `"-cpuprofile"`},
		{"json flag", "go test -run TestA -json ./...", `"-json"`},
		{"test binary flag", "go test -run TestA -test.run=TestB ./...", `"-test.run"`},
		{"second run flag", "go test -run TestA -run TestB ./...", `"-run"`},
		{"second run flag with equals", "go test -run TestA -run=TestB ./...", `"-run"`},
		{"single-quoted flag", "go test -run TestA '-exec' env ./...", `"-exec"`},
		{"double-quoted flag", `go test -run TestA "-toolexec" env ./...`, `"-toolexec"`},
		{"flag with a quoted name", "go test -run TestA -'o' x ./...", `"-o"`},
		{"flag with a double-quoted name", `go test -run TestA -"exec" env ./...`, `"-exec"`},
		{"lone dash", "go test -run TestA - ./...", `"-"`},
		{"double dash", "go test -run TestA -- ./...", `"--"`},
		{"value on a boolean flag", "go test -run TestA -v=true ./...", "takes no value"},
		{"value flag at the end", "go test -run TestA ./... -count", "has no value"},
		{"value flag followed by a flag", "go test -run TestA -count -v ./...", `does not accept the value "-v"`},
		{"count is not a number", "go test -run TestA -count=many ./...", `does not accept the value "many"`},
		{"empty count", "go test -run TestA -count= ./...", `does not accept the value ""`},
		{"parallelism is not a number", "go test -run TestA -p 1x ./...", `does not accept the value "1x"`},
		{"timeout is not a duration", "go test -run TestA -timeout soon ./...", `does not accept the value "soon"`},
		{"tags with a path", "go test -run TestA -tags a/b ./...", `does not accept the value "a/b"`},
		{"tags with a space", "go test -run TestA -tags 'a b' ./...", `does not accept the value "a b"`},
		{"shuffle with a word", "go test -run TestA -shuffle=maybe ./...", `does not accept the value "maybe"`},
		{"skip pattern that looks like a flag", "go test -run TestA -skip -exec ./...", `does not accept the value "-exec"`},
		{"empty skip pattern", "go test -run TestA -skip= ./...", `does not accept the value ""`},
		{"absolute package", "go test -run TestA /etc/...", `package "/etc/..."`},
		{"parent directory package", "go test -run TestA ../other/...", `package "../other/..."`},
		{"parent element inside a package", "go test -run TestA ./internal/../../other", `package "./internal/../../other"`},
		{"empty package", "go test -run TestA ''", `package ""`},
		{"package with a space", "go test -run TestA 'sh -c id'", `package "sh -c id"`},
		{"package with a version", "go test -run TestA 'example.com/mod@v1.2.3'", `package "example.com/mod@v1.2.3"`},
		{"package with shell text", "go test -run TestA './...;id'", `package "./...;id"`},
		{"all packages and their dependencies", "go test -run TestA all", `package "all"`},
		{"standard library", "go test -run TestA std", `package "std"`},
		{"Go commands", "go test -run TestA cmd", `package "cmd"`},
		{"pattern matching everywhere", "go test -run TestA ...", `package "..."`},
		{"pattern starting with dots", "go test -run TestA .../batch", `package ".../batch"`},
		{"package after the package list ended", "go test -run TestA ./a -count=1 ./b", `package "./b" after`},
		{"package after a boolean flag that ended the list", "go test -run TestA ./a -v ./b", `package "./b" after`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseGoTestLine(tc.line)
			if err == nil {
				t.Fatalf("ParseGoTestLine(%q) = %q, want a refusal", tc.line, got)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ParseGoTestLine(%q) refused with %q, want it to mention %s", tc.line, err, tc.want)
			}
		})
	}
}
