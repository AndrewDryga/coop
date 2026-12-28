package acpctl

import (
	"bytes"
	"fmt"
	"testing"
)

// Only a session's newest prompt can be sent again after a switch. An older one that fails with a
// newer one waiting gets its error; swallowing it would leave the editor waiting for that turn for good.
func TestAnOlderPromptsFailureIsAnswered(t *testing.T) {
	for name, tc := range map[string]struct{ failure, answer string }{
		"limit":   {`"code":-32603,"message":"You've hit your usage limit"`, "usage limit"},
		"sign-in": {`"code":-32603,"message":"Failed to authenticate","data":{"errorKind":"authentication_failed"}`, "coop login claude@personal"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestControl(t)
			c.accounts = []string{"personal", "work"}
			c.sel = Selection{}
			for _, id := range []string{"p1", "p2"} {
				fromEditorPrompt(c, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hello"}]}}`+"\n", id)))
			}
			failed := func(id string) []byte {
				return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"error":{%s}}`+"\n", id, tc.failure))
			}
			out, restart := c.toEditor(failed("p1"))
			if restart || !bytes.Contains(out, []byte(`"id":"p1"`)) || !bytes.Contains(out, []byte(tc.answer)) {
				t.Fatalf("the older prompt's failure: restart=%v, editor saw %s; want its error and no switch", restart, out)
			}
			out, restart = c.toEditor(failed("p2"))
			if !restart || bytes.Contains(out, []byte(`"id":"p2"`)) || !bytes.Contains(c.resumePrompt("S"), []byte(`"id":"p2"`)) {
				t.Fatalf("the newest prompt's failure: restart=%v, editor saw %s; want a switch and a resend", restart, out)
			}
		})
	}
}
