package agent

import "testing"

// OnePrompt finds each client's one-prompt form, and leaves help, version and sessions alone.
func TestOnePrompt(t *testing.T) {
	for _, tc := range []struct {
		agent string
		cmd   []string
		want  bool
	}{
		{"claude", []string{"claude", "-p", "hi"}, true},
		{"claude", []string{"claude", "--model", "opus", "--print=hi"}, true},
		{"claude", []string{"claude"}, false},
		{"claude", []string{"claude", "--version"}, false},
		{"claude", []string{"claude", "--", "-p"}, false},
		{"antigravity", []string{"agy", "--prompt", "hi"}, true},
		{"antigravity", []string{"agy", "--model", "gemini-3.8-flash", "-p", "hi"}, true},
		{"antigravity", []string{"agy", "--print=hi"}, true},
		{"antigravity", []string{"agy", "--conversation", "11111111-2222-4333-8444-555555555555"}, false},
		{"antigravity", []string{"agy", "--version"}, false},
		{"grok", []string{"grok", "--single", "hi"}, true},
		{"grok", []string{"grok"}, false},
		{"codex", []string{"codex", "exec", "hi"}, true},
		{"codex", []string{"codex", "--model", "x", "e", "hi"}, true},
		{"codex", []string{"codex", "exec", "--help"}, false},
		{"codex", []string{"codex", "resume"}, false},
		{"codex", []string{"codex"}, false},
	} {
		ag, ok := Get(tc.agent)
		if !ok {
			t.Fatal(tc.agent)
		}
		if got := ag.OnePrompt(tc.cmd); got != tc.want {
			t.Errorf("%s %q = %v, want %v", tc.agent, tc.cmd, got, tc.want)
		}
	}
}
