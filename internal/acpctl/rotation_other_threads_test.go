package acpctl

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// One box serves every thread, so moving to another account ends the turns of all of them. Each goes on
// by itself on the next box, as after a switch the person makes, and its thread says why it paused.
func TestRotationResendsTheOtherThreadsPrompts(t *testing.T) {
	for name, tc := range map[string]struct {
		failure, notice string
	}{
		"limit":   {`"code":-32603,"message":"You've hit your usage limit"`, "Trying Claude Code account"},
		"sign-in": {`"code":-32603,"message":"Failed to authenticate","data":{"errorKind":"authentication_failed"}`, "config_option_update"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestControl(t)
			c.accounts = []string{"personal", "work"}
			c.sel = Selection{}
			for _, session := range []string{"A", "B"} {
				fromEditorPrompt(c, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":"p%s","method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":"hello"}]}}`+"\n", session, session)))
			}
			out, restart := c.toEditor([]byte(`{"jsonrpc":"2.0","id":"pA","error":{` + tc.failure + `}}` + "\n"))
			if !restart {
				t.Fatalf("the failure should switch accounts, editor saw %s", out)
			}
			for _, session := range []string{"A", "B"} {
				if !bytes.Contains(c.resumePrompt(session), []byte(`"id":"p`+session+`"`)) {
					t.Errorf("thread %s's prompt is not sent again", session)
				}
				told := false
				for line := range strings.Lines(string(out)) {
					told = told || strings.Contains(line, `"sessionId":"`+session+`"`) && strings.Contains(line, tc.notice)
				}
				if !told {
					t.Errorf("thread %s was not told %q: %s", session, tc.notice, out)
				}
			}
		})
	}
}

// With every account limited, two threads must not keep each other's wait count at the start.
func TestTwoThreadsGiveUpOnEndlessLimits(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal"}
	c.sel = Selection{Account: "personal"}
	prompt := func(session string) []byte {
		return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":"p%s","method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":"hello"}]}}`+"\n", session, session))
	}
	fromEditorPrompt(c, prompt("A"))
	fromEditorPrompt(c, prompt("B"))
	for i := range 2*maxACPLimitWaits + 2 {
		session := string("AB"[i%2])
		if _, restart := c.toEditor([]byte(`{"jsonrpc":"2.0","id":"p` + session + `","error":{"code":-32603,"message":"You've hit your usage limit"}}` + "\n")); !restart {
			return
		}
		c.childReset()
		for _, s := range []string{"A", "B"} {
			if line := c.resumePrompt(s); line != nil {
				c.promptForwarded(line, true)
			}
		}
	}
	t.Fatal("the limit was never handed over")
}
