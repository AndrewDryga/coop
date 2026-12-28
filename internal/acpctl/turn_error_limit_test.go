package acpctl

import (
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

// agy reports a failed turn as one message chunk and then ends the turn with end_turn. When that
// report is a quota hit, the turn rotates to the next account and resends, as a limit error from any
// other adapter does; an answer that merely mentions a quota, or another failure, reaches the editor.
func TestACPControlRotatesOnAgysReportedQuotaError(t *testing.T) {
	chunk := func(text string) []byte {
		return []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `"}}}}` + "\n")
	}
	endTurn := []byte(`{"jsonrpc":"2.0","id":"p1","result":{"stopReason":"end_turn"}}` + "\n")
	for _, tc := range []struct {
		name, text string
		rotates    bool
	}{
		{"quota report", "⚠ agent executor error: generating and executing: Error 429, Message: Resource has been exhausted (e.g. check quota)., Status: 429 Too Many Requests, Details: [RESOURCE_EXHAUSTED]", true},
		{"answer about quotas", "When the API answers RESOURCE_EXHAUSTED, your quota is used up.", false},
		{"another failure", "⚠ agent executor error: GenerateContent failed: Error 403, Message: native route refused , Status: 403 Forbidden, Details: []", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := New(&config.Config{ConfigDir: dir}, "antigravity", "", "", dir, Selection{},
				nil, nil, withTestAccounts(testHost(), map[string][]string{"antigravity": {"personal", "work"}}))
			c.accounts = []string{"personal", "work"}
			c.autoAccount = "personal"
			fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hi"}]}}`+"\n"))
			held, _ := c.toEditor(chunk(tc.text))
			out, restart := c.toEditor(endTurn)
			out = append(held, out...)
			if restart != tc.rotates || (c.autoAccount == "work") != tc.rotates {
				t.Fatalf("restart=%v account=%q, want rotation %v; editor saw: %s", restart, c.autoAccount, tc.rotates, out)
			}
			if tc.rotates {
				if !strings.Contains(string(out), `Trying Antigravity CLI account \"work\"`) || strings.Contains(string(out), "executor error") || len(c.resumePrompt("S")) == 0 {
					t.Errorf("a quota report should rotate silently and resend, editor saw: %s", out)
				}
				return
			}
			if !strings.Contains(string(out), tc.text[:20]) || !strings.Contains(string(out), "end_turn") {
				t.Errorf("the chunk and the turn's end must reach the editor, got: %s", out)
			}
		})
	}
}

// A login agy's provider refused arrives the same way. The turn names the sign-in command, or on an
// automatic account moves to the next one, as it does for every other agent.
func TestACPControlRecoversFromAgysReportedSignInError(t *testing.T) {
	const refused = "⚠ agent executor error: generating and executing: Error 400, Message: API key not valid. Please pass a valid API key., Status: INVALID_ARGUMENT"
	for _, tc := range []struct {
		name, account, text string
		restart             bool
		want                string
	}{
		{"chosen account", "personal", refused, false, "coop login antigravity@personal"},
		{"automatic account", "", refused, true, "config_option_update"},
		{"answer that quotes the error", "personal", "The log says: API key not valid.", false, "The log says"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := New(&config.Config{ConfigDir: dir}, "antigravity", "", tc.account, dir, Selection{Account: tc.account},
				nil, nil, withTestAccounts(testHost(), map[string][]string{"antigravity": {"personal", "work"}}))
			c.accounts = []string{"personal", "work"}
			fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hi"}]}}`+"\n"))
			held, _ := c.toEditor([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + tc.text + `"}}}}` + "\n"))
			out, restart := c.toEditor([]byte(`{"jsonrpc":"2.0","id":"p1","result":{"stopReason":"end_turn"}}` + "\n"))
			out = append(held, out...)
			if restart != tc.restart || !strings.Contains(string(out), tc.want) || strings.Contains(string(out), "executor error") {
				t.Errorf("restart=%v, editor saw %s; want restart %v and %q", restart, out, tc.restart, tc.want)
			}
		})
	}
}
