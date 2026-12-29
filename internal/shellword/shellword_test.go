package shellword

import (
	"os/exec"
	"testing"
)

func TestQuoteReadsBackAsTheSameArgument(t *testing.T) {
	shells := []string{"sh"}
	for _, shell := range []string{"bash", "zsh"} {
		if _, err := exec.LookPath(shell); err == nil {
			shells = append(shells, shell)
		}
	}
	for arg, want := range map[string]string{
		"":                     "''",
		"api/.agent/tasks":     "api/.agent/tasks",
		"codex:gpt-5.5/high@w": "codex:gpt-5.5/high@w",
		"--flag=100%,a+b_c":    "--flag=100%,a+b_c",
		"-rf":                  "-rf",
		"two words":            "'two words'",
		"tab\there":            "'tab\there'",
		"line\nnext\n":         "'line\nnext\n'",
		"it's":                 `'it'\''s'`,
		"'":                    `''\'''`,
		`say "hi"`:             `'say "hi"'`,
		"$HOME ${x} $(id)":     "'$HOME ${x} $(id)'",
		"`id`":                 "'`id`'",
		`back\slash\`:          `'back\slash\'`,
		"~":                    "'~'",
		"~/work":               "'~/work'",
		"=ls":                  "'=ls'",
		"a;b&c|d<e>f(g)":       "'a;b&c|d<e>f(g)'",
		"*?[a]{b,c}":           "'*?[a]{b,c}'",
		"#note":                "'#note'",
		"!!":                   "'!!'",
		"a^b":                  "'a^b'",
		"größe/日本":             "'größe/日本'",
		"\xff":                 "'\xff'",
	} {
		got := Quote(arg)
		if got != want {
			t.Errorf("Quote(%q) = %s, want %s", arg, got, want)
		}
		for _, shell := range shells {
			// The count proves it is one argument; the mark keeps a trailing newline.
			out, err := exec.Command(shell, "-c", `eval "set -- $1"; printf '%s:%s.' "$#" "$1"`, shell, got).Output()
			if err != nil || string(out) != "1:"+arg+"." {
				t.Errorf("%s reads %s as %q (%v), want %q", shell, got, out, err, "1:"+arg+".")
			}
		}
	}
}

func TestJoinQuotesEachArgument(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, ""},
		{[]string{"go", "test", "./..."}, "go test ./..."},
		{[]string{"sh", "-c", "echo it's ok"}, `sh -c 'echo it'\''s ok'`},
		{[]string{"printf", ""}, "printf ''"},
	} {
		if got := Join(tc.args); got != tc.want {
			t.Errorf("Join(%q) = %s, want %s", tc.args, got, tc.want)
		}
	}
}
