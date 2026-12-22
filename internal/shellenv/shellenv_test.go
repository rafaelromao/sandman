package shellenv

import (
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestShellenvValidateKey covers the full accept/reject matrix of
// ValidateKey in one place.
func TestShellenvValidateKey(t *testing.T) {
	t.Run("accepts", func(t *testing.T) {
		accepts := []string{"FOO", "FOO_BAR_2", "_A", "a", "X1", "MIXED_case_42"}
		for _, key := range accepts {
			if err := ValidateKey(key); err != nil {
				t.Errorf("ValidateKey(%q) returned %v, want nil", key, err)
			}
		}
	})
	t.Run("rejects", func(t *testing.T) {
		rejects := []string{
			"",
			"FOO; rm -rf /",
			"FOO&BAR",
			"FOO|BAR",
			"FOO=BAR",
			"FOO BAR",
			"1FOO",
			"FOO-BAR",
			"FOO.BAR",
			"FOO'BAR",
		}
		for _, key := range rejects {
			t.Run(key, func(t *testing.T) {
				err := ValidateKey(key)
				if err == nil {
					t.Fatalf("ValidateKey(%q) returned nil, want error", key)
				}
				var inv *InvalidKeyError
				if !errors.As(err, &inv) {
					t.Fatalf("ValidateKey(%q) returned %T, want *InvalidKeyError", key, err)
				}
				if len(inv.Keys) != 1 || inv.Keys[0] != key {
					t.Errorf("InvalidKeyError.Keys = %v, want [%q]", inv.Keys, key)
				}
			})
		}
	})
}

func TestShellenvForward(t *testing.T) {
	t.Run("empty env returns cmd unchanged", func(t *testing.T) {
		cmd := "opencode run .sandman/task.md"
		for _, env := range []map[string]string{nil, {}} {
			got, environ, err := Forward(env, cmd)
			if err != nil || got != cmd || len(environ) != 0 {
				t.Errorf("Forward(%v, %q) = %q, %q, %v, want cmd and no helpers", env, cmd, got, environ, err)
			}
		}
	})
	t.Run("command names every entry in order and holds no value", func(t *testing.T) {
		got, environ, err := Forward(map[string]string{"B": "two words", "A": "one"}, "<cmd>")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := `export A="${SANDMAN_AGENT_ENV_A?}"; export B="${SANDMAN_AGENT_ENV_B?}"; ` +
			"unset SANDMAN_AGENT_ENV_A SANDMAN_AGENT_ENV_B; <cmd>"
		if got != want {
			t.Errorf("Forward command:\ngot:  %q\nwant: %q", got, want)
		}
		if want := []string{"SANDMAN_AGENT_ENV_A=one", "SANDMAN_AGENT_ENV_B=two words"}; !slices.Equal(environ, want) {
			t.Errorf("Forward environ = %q, want %q", environ, want)
		}
	})
	t.Run("rejects all bad keys with a single error", func(t *testing.T) {
		got, environ, err := Forward(map[string]string{
			"GOOD":     "ok",
			"FOO; rm":  "x",
			"1BAD":     "y",
			"ALSO BAD": "z",
		}, "echo hi")
		var inv *InvalidKeyError
		if !errors.As(err, &inv) {
			t.Fatalf("Forward returned %T, want *InvalidKeyError", err)
		}
		if got != "" || environ != nil {
			t.Errorf("Forward = %q, %q on error, want nothing", got, environ)
		}
		slices.Sort(inv.Keys)
		if want := []string{"1BAD", "ALSO BAD", "FOO; rm"}; !slices.Equal(inv.Keys, want) {
			t.Errorf("InvalidKeyError.Keys = %q, want exactly %q", inv.Keys, want)
		}
	})
	t.Run("helpers never take the name of an entry", func(t *testing.T) {
		env := map[string]string{"A": "1", "SANDMAN_AGENT_ENV_A": "2", "SANDMAN_AGENT_ENV__A": "3"}
		_, environ, err := Forward(env, "true")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, entry := range environ {
			name, _, _ := strings.Cut(entry, "=")
			if _, taken := env[name]; taken {
				t.Errorf("helper %s has the name of an entry", name)
			}
		}
	})
}

// FuzzForward runs the command under a real shell: the value must arrive
// unchanged whatever it holds.
func FuzzForward(f *testing.F) {
	for _, value := range []string{"", "value with spaces", "it's fine", "$(id) `id` ${X}", "a\nb\n\n", "\x01\x7f", "\\", "ação"} {
		f.Add(value)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if strings.ContainsRune(value, 0) {
			t.Skip("no process environment holds a NUL byte")
		}
		command, environ, err := Forward(map[string]string{"DEMO": value}, `printf '%s' "$DEMO"`)
		if err != nil {
			t.Fatalf("Forward: %v", err)
		}
		cmd := exec.Command("sh", "-c", command)
		cmd.Env = append(cmd.Environ(), environ...)
		out, err := cmd.Output()
		if err != nil || string(out) != value {
			t.Errorf("the command sees %q (err: %v), want %q", out, err, value)
		}
	})
}

// FuzzValidateKey rejects any key outside the POSIX shell-variable regex and
// ensures ValidateKey's return type is *InvalidKeyError on every failure.
func FuzzValidateKey(f *testing.F) {
	f.Add("FOO_BAR_2")
	f.Add("FOO; rm -rf /")
	f.Add("")
	f.Add("1FOO")
	f.Add("ALPHA_BETA_gamMA_3")
	f.Add("ALPHA-BETA")

	f.Fuzz(func(t *testing.T, key string) {
		err := ValidateKey(key)
		if err == nil {
			// Sanity: a key that passes ValidateKey must be acceptable to Forward
			// when used on its own.
			if _, _, ferr := Forward(map[string]string{key: "v"}, "true"); ferr != nil {
				t.Errorf("ValidateKey(%q) accepted but Forward rejected: %v", key, ferr)
			}
			return
		}
		var inv *InvalidKeyError
		if !errors.As(err, &inv) {
			t.Errorf("ValidateKey(%q) error is %T, want *InvalidKeyError", key, err)
		}
		if len(inv.Keys) != 1 || inv.Keys[0] != key {
			t.Errorf("InvalidKeyError.Keys = %v, want exactly [%q]", inv.Keys, key)
		}
	})
}

// TestShellenvQuote covers Quote's always-quoted contract: every
// non-empty value must be wrapped in single quotes and embedded
// single quotes must be escaped via the `'\”` idiom. Empty values
// also render as the empty-quote literal so callers can blindly
// interpolate the result.
func TestShellenvQuote(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "", want: "''"},
		{in: "main", want: "'main'"},
		{in: "42-fix-bug", want: "'42-fix-bug'"},
		{in: "two words", want: "'two words'"},
		{in: "it's fine", want: `'it'"'"'s fine'`},
		{in: "'; rm -rf /", want: `''"'"'; rm -rf /'`},
	}
	for _, tc := range cases {
		if got := Quote(tc.in); got != tc.want {
			t.Errorf("Quote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
