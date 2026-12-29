package agent

import (
	"encoding/json"
	"testing"
)

// Only the usage_update with the turn's token counts follows a model reply: agy also opens every turn,
// a failing one too, with a usage_update that has none.
func TestAntigravityModelRepliedNeedsTheTurnsTokenCounts(t *testing.T) {
	for update, want := range map[string]bool{
		`{"sessionUpdate":"usage_update","used":2,"size":1048576,"_meta":{"antigravity":{"turnUsage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}}}`: true,
		`{"sessionUpdate":"usage_update","used":0,"size":1048576}`:                                                                      false,
		`{"sessionUpdate":"session_info_update","title":"Running it"}`:                                                                  false,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n⚠ agent executor error: x\n"},"messageId":"step-1"}`: false,
	} {
		if got := (antigravityAgent{}).ACPModelReplied(json.RawMessage(`{"sessionId":"S","update":` + update + `}`)); got != want {
			t.Errorf("ACPModelReplied(%s) = %v, want %v", update, got, want)
		}
	}
}
