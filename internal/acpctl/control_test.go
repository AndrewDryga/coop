package acpctl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ladder"
)

func newTestControl(t *testing.T) *Control {
	return newTestControlWithHost(t, withTestAccounts(testHost(), map[string][]string{"claude": {"personal", "work"}}))
}

// newTestControlWithHost is newTestControl with an injectable Host — used by the opportunistic
// model-cache tests (RISK 2 in spec.md) to supply a capturing WriteModelsCache instead of the
// default no-op, since the real on-disk cache format is cli-owned and unreachable from here.
func newTestControlWithHost(t *testing.T, host Host) *Control {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir}
	return New(cfg, "claude", "opus[1m]", "", dir, Selection{}, []string{"frontier"}, nil, host)
}

func configOptionIDs(t *testing.T, out []byte) ([]string, map[string]json.RawMessage) {
	t.Helper()
	var m, res map[string]json.RawMessage
	json.Unmarshal(out, &m)
	json.Unmarshal(m["result"], &res)
	var opts []map[string]json.RawMessage
	json.Unmarshal(res["configOptions"], &opts)
	var ids []string
	byID := map[string]json.RawMessage{}
	for _, o := range opts {
		var id string
		json.Unmarshal(o["id"], &id)
		ids = append(ids, id)
		b, _ := json.Marshal(o)
		byID[id] = b
	}
	return ids, res
}

// toEd is the toEditor output bytes only (dropping the restart flag) — most tests just check the line.
func toEd(c *Control, line []byte) []byte { out, _ := c.toEditor(line); return out }

// fromEditorPrompt models the proxy boundary: FromEditor may rewrite the raw prompt, then the common
// forwarding path admits that frame only after target gating and records request/provider ownership.
func fromEditorPrompt(c *Control, line []byte) (handled bool, resp, toAdapter []byte, restart bool) {
	handled, resp, toAdapter, restart = c.fromEditor(line)
	if !handled && !restart {
		forwarded := line
		if len(toAdapter) > 0 {
			forwarded = toAdapter
		}
		c.promptForwarded(forwarded, false)
	}
	return handled, resp, toAdapter, restart
}

// TestACPControlRewrite: coop's toolbar rewrite on a session/new result — drop mode+agent+modes,
// keep model/effort/fast (with the model defaulted to coop's), prepend coop's dropdowns, keep sessionId.
func TestACPControlRewrite(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"personal"}})
	in := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","modes":{"currentModeId":"default"},"configOptions":[` +
		`{"id":"mode","type":"select","currentValue":"default","options":[]},` +
		`{"id":"model","type":"select","currentValue":"default","options":[{"value":"opus[1m]","name":"Opus"},{"value":"sonnet","name":"Sonnet"}]},` +
		`{"id":"effort","type":"select","currentValue":"default","options":[]},` +
		`{"id":"fast","type":"select","currentValue":"off","options":[]},` +
		`{"id":"agent","type":"select","currentValue":"default","options":[]}]}}` + "\n"
	ids, res := configOptionIDs(t, toEd(c, []byte(in)))
	if _, ok := res["modes"]; ok {
		t.Error("modes not stripped")
	}
	if string(res["sessionId"]) != `"s1"` {
		t.Errorf("sessionId lost in rewrite: %s", res["sessionId"])
	}
	if len(ids) < 3 || ids[0] != "coop_preset" || ids[1] != "coop_provider" || ids[2] != "coop_account" {
		t.Errorf("coop's dropdowns must lead (preset, provider, account), got %v", ids)
	}
	for _, bad := range []string{"mode", "agent"} {
		if slices.Contains(ids, bad) {
			t.Errorf("%s dropdown not stripped: %v", bad, ids)
		}
	}
	for _, keep := range []string{"model", "effort", "fast"} {
		if !slices.Contains(ids, keep) {
			t.Errorf("native %s dropdown wrongly dropped: %v", keep, ids)
		}
	}
	// The model defaults to coop's (opus[1m] is one of the adapter's offered values).
	if !strings.Contains(string(toEd(c, []byte(in))), `"currentValue":"opus[1m]"`) {
		t.Error("model currentValue not defaulted to coop's model")
	}
	// The Account dropdown lists the lead's credentials, the Preset dropdown the repo's presets —
	// bare values plus the auto/none placeholders.
	rewritten := string(toEd(c, []byte(in)))
	for _, val := range []string{`"value":"personal"`, `"value":"work"`, `"value":"auto"`, `"value":"frontier"`, `"value":"none"`} {
		if !strings.Contains(rewritten, val) {
			t.Errorf("coop dropdowns must carry %s: %s", val, rewritten)
		}
	}
}

// TestACPControlRewriteConfigUpdateNotification: coop's toolbar rewrite must ALSO apply to a
// config_option_update NOTIFICATION (params.update.configOptions), not just a session/new result — it's
// the shape the adapter pushes on a mid-session change and the one coop's replay rebuilds after a
// credential/preset switch. Missing it dropped coop's dropdowns from the toolbar after a switch
// (the reported bug: switching profile→credential left only the raw adapter dropdowns).
func TestACPControlRewriteConfigUpdateNotification(t *testing.T) {
	c := newTestControl(t)
	c.sel = Selection{Account: "work"} // a credential session (preset == ""), so the model retarget applies too
	in := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"config_option_update","configOptions":[` +
		`{"id":"mode","type":"select","currentValue":"default","options":[]},` +
		`{"id":"model","type":"select","currentValue":"default","options":[{"value":"opus[1m]","name":"Opus"},{"value":"sonnet","name":"Sonnet"}]},` +
		`{"id":"effort","type":"select","currentValue":"default","options":[]},` +
		`{"id":"agent","type":"select","currentValue":"default","options":[]}]}}}` + "\n"
	out := toEd(c, []byte(in))
	// The configOptions live at params.update.configOptions in a notification (not m["result"]).
	var m, params, update map[string]json.RawMessage
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	json.Unmarshal(m["params"], &params)
	if string(params["sessionId"]) != `"s1"` {
		t.Errorf("sessionId lost in the rewrite: %s", params["sessionId"])
	}
	json.Unmarshal(params["update"], &update)
	var opts []map[string]json.RawMessage
	if err := json.Unmarshal(update["configOptions"], &opts); err != nil {
		t.Fatalf("update.configOptions missing/unparseable — the notification wasn't rewritten:\n%s", out)
	}
	var ids []string
	for _, o := range opts {
		var id string
		json.Unmarshal(o["id"], &id)
		ids = append(ids, id)
	}
	if !slices.Equal(ids, []string{CoopPresetID, CoopAccountID, "model", "effort"}) {
		t.Errorf("coop's dropdowns must lead in a config_option_update too, got %v", ids)
	}
	for _, bad := range []string{"mode", "agent"} {
		if slices.Contains(ids, bad) {
			t.Errorf("%s dropdown not stripped in a config_option_update: %v", bad, ids)
		}
	}
	s := string(out)
	if !strings.Contains(s, `"currentValue":"work"`) {
		t.Errorf("the Account dropdown should reflect the active selection work:\n%s", s)
	}
	if !strings.Contains(s, `"currentValue":"opus[1m]"`) {
		t.Errorf("model not retargeted to coop's in a config_option_update:\n%s", s)
	}
}

// TestACPControlInjectsSetupWhenAdapterHasNoConfigOptions: an adapter may answer session/new with a
// sessionId but NO configOptions — Grok's answer carries only a `models` field. coop must still inject
// its selectors so the coop dropdowns appear for every agent, the reported "no dropdown options at all".
func TestACPControlInjectsSetupWhenAdapterHasNoConfigOptions(t *testing.T) {
	c := newTestControl(t)
	// A models-only session/new result: sessionId + a models field, but no configOptions and no modes.
	in := `{"jsonrpc":"2.0","id":"2","result":{"sessionId":"g1","models":{"currentModelId":"auto","availableModels":[{"modelId":"auto","name":"Auto"}]}}}` + "\n"
	out := toEd(c, []byte(in))
	ids, res := configOptionIDs(t, out)
	if string(res["sessionId"]) != `"g1"` {
		t.Errorf("sessionId lost: %s", res["sessionId"])
	}
	if !slices.Equal(ids, []string{CoopPresetID, CoopAccountID}) {
		t.Errorf("coop's dropdowns must be injected even when the adapter sends no configOptions, got %v", ids)
	}
	if _, ok := res["models"]; !ok {
		t.Error("the adapter's own models field should be preserved, not dropped")
	}
	if !strings.Contains(string(out), `"value":"frontier"`) {
		t.Errorf("the injected Preset dropdown should list the presets:\n%s", out)
	}
}

// newGrokControl is a control led by Grok, whose session/new answer carries its models in a `models`
// field and no native `model` configOption, so coop synthesizes the model dropdown and switches it
// through session/set_model.
func newGrokControl(t *testing.T, model string) *Control {
	return newGrokControlWithHost(t, model, testHost())
}

// newGrokControlWithHost is newGrokControl with an injectable Host — see newTestControlWithHost.
func newGrokControlWithHost(t *testing.T, model string, host Host) *Control {
	t.Helper()
	dir := t.TempDir()
	return New(&config.Config{ConfigDir: dir}, "grok", model, "", dir, Selection{}, []string{"frontier"}, nil, host)
}

// newAntigravityControl is a control led by agy, which offers its own `model` select and takes the
// target's model by session/set_model.
func newAntigravityControl(t *testing.T, model string) *Control {
	t.Helper()
	dir := t.TempDir()
	return New(&config.Config{ConfigDir: dir}, "antigravity", model, "", dir, Selection{}, []string{"frontier"}, nil, testHost())
}

// modelOption is the subset of a synthesized `model` configOption the tests assert on.
type modelOption struct {
	Type         string   `json:"type"`
	CurrentValue string   `json:"currentValue"`
	Options      []Option `json:"options"`
}

// findModelOption pulls the `model` configOption out of a rewritten session/new result.
func findModelOption(t *testing.T, res map[string]json.RawMessage) modelOption {
	t.Helper()
	var opts []map[string]json.RawMessage
	if err := json.Unmarshal(res["configOptions"], &opts); err != nil {
		t.Fatalf("configOptions: %v", err)
	}
	for _, o := range opts {
		var id string
		json.Unmarshal(o["id"], &id)
		if id == "model" {
			b, _ := json.Marshal(o)
			var m modelOption
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			return m
		}
	}
	t.Fatal("no model option found")
	return modelOption{}
}

// Grok's session/new wire shape: a `models` field ({availableModels:[{modelId,name,description?}],
// currentModelId}) and NO native model option.
const grokSessionNew = `{"jsonrpc":"2.0","id":"2","result":{"sessionId":"g1","models":{"currentModelId":"grok-4.5","availableModels":[{"modelId":"grok-4.5","name":"Grok 4.5"},{"modelId":"grok-4.6","name":"Grok 4.6","description":"faster"}]}}}` + "\n"

// agy's session/new wire shape: a native `model` select over its model families beside a `models`
// field listing the effort-suffixed IDs, and a modes mirror.
const antigravitySessionNew = `{"jsonrpc":"2.0","id":"2","result":{"sessionId":"a1",` +
	`"models":{"currentModelId":"gemini-3.1-pro-low","availableModels":[{"modelId":"gemini-3.1-pro-low","name":"Gemini 3.1 Pro (Low)"},{"modelId":"gemini-3.8-flash-high","name":"Gemini 3.8 Flash (High)"}]},` +
	`"modes":{"currentModeId":"default","availableModes":[{"id":"default","name":"Default"}]},` +
	`"configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"gemini-3.1-pro","options":[{"value":"gemini-3.1-pro","name":"Gemini 3.1 Pro"},{"value":"gemini-3.8-flash","name":"Gemini 3.8 Flash"}]}]}}` + "\n"

// TestACPControlSynthesizesModelDropdown: a session/new carrying model choices in a `models` field
// with no `model` configOption gets a coop-owned model select (after coop dropdowns) listing
// availableModels, defaulting to currentModelId.
func TestACPControlSynthesizesModelDropdown(t *testing.T) {
	c := newGrokControl(t, "") // no coop launch-model → currentValue tracks the box's currentModelId
	out := toEd(c, []byte(grokSessionNew))
	ids, res := configOptionIDs(t, out)
	if !slices.Equal(ids, []string{CoopPresetID, "model"}) {
		t.Fatalf("want coop dropdowns first + a synthesized model option, got %v", ids)
	}
	model := findModelOption(t, res)
	if model.Type != "select" || model.CurrentValue != "grok-4.5" {
		t.Errorf("model select currentValue = %q (type %q), want grok-4.5/select", model.CurrentValue, model.Type)
	}
	if len(model.Options) != 2 || model.Options[0].Value != "grok-4.5" || model.Options[1].Value != "grok-4.6" {
		t.Errorf("model options = %+v, want the two availableModels by modelId", model.Options)
	}
	if !c.leadUsesSetModel {
		t.Error("leadUsesSetModel must latch once coop synthesizes a model dropdown from a models field")
	}
}

// TestACPControlTranslatesSynthesizedModelSet: setting coop's synthesized model dropdown is translated
// into the adapter's session/set_model (a live switch, no restart) using the editor's request id. The
// editor is acknowledged only after provider success, then the accepted model rides the next box swap.
func TestACPControlTranslatesSynthesizedModelSet(t *testing.T) {
	c := newGrokControl(t, "")
	toEd(c, []byte(grokSessionNew)) // latch leadUsesSetModel + cache the option set

	handled, resp, toAdapter, restart := c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
	if handled || restart || len(resp) != 0 {
		t.Fatalf("a synthesized model set must await the adapter (handled=%v restart=%v resp=%s)", handled, restart, resp)
	}
	// The adapter gets a session/set_model{sessionId, modelId}, not a set_config_option.
	var inj struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			ModelID   string `json:"modelId"`
		} `json:"params"`
	}
	if err := json.Unmarshal(toAdapter, &inj); err != nil {
		t.Fatalf("no adapter inject: %v (%s)", err, toAdapter)
	}
	if inj.Method != "session/set_model" || inj.Params.SessionID != "g1" || inj.Params.ModelID != "grok-4.6" {
		t.Errorf("inject = %s, want session/set_model{g1, grok-4.6}", toAdapter)
	}
	if string(inj.ID) != "9" {
		t.Fatalf("translated request id = %s, want editor id 9", inj.ID)
	}
	if c.model == "grok-4.6" || strings.Contains(string(c.cached["g1"]), `"currentValue":"grok-4.6"`) {
		t.Fatal("unaccepted model was committed or acknowledged before the provider response")
	}
	resp = toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"result":{}}`))
	if len(c.nativePending) != 0 {
		t.Fatalf("successful synthesized model set leaked pending request ids: %v", c.nativePending)
	}
	if c.model != "grok-4.6" {
		t.Errorf("coop should remember the pick for the next swap, c.model = %q", c.model)
	}
	// The translated provider response becomes the editor ack and echoes the full option set.
	if !strings.Contains(string(resp), `"id":9`) || !strings.Contains(string(resp), `"currentValue":"grok-4.6"`) {
		t.Errorf("editor ack should show the new model value:\n%s", resp)
	}
}

// TestACPControlAntigravityModelSurvivesSwap: agy offers its own model select, so an editor pick is a
// native set_config_option the adapter answers. Once agy accepts it, sessionReady re-applies it with
// session/set_model on every (re)established session — this is what carries the pick across a box swap.
func TestACPControlAntigravityModelSurvivesSwap(t *testing.T) {
	c := newAntigravityControl(t, "")
	toEd(c, []byte(antigravitySessionNew))
	set := []byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"a1","configId":"model","value":"gemini-3.8-flash"}}`)
	if handled, resp, toAdapter, restart := c.fromEditor(set); handled || restart || len(resp) != 0 || len(toAdapter) != 0 {
		t.Fatalf("agy's own model option must reach it unchanged (handled=%v restart=%v resp=%s rewritten=%s)", handled, restart, resp, toAdapter)
	}
	if msgs := c.sessionReady("a2"); len(msgs) != 0 {
		t.Fatalf("a model agy has not accepted was applied: %s", bytes.Join(msgs, nil))
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"result":{}}`))
	if c.model != "gemini-3.8-flash" || len(c.nativePending) != 0 {
		t.Fatalf("accepted agy model was not kept: model=%q pending=%v", c.model, c.nativePending)
	}

	msgs := c.sessionReady("a2") // a fresh session on the respawned box
	var found bool
	for _, m := range msgs {
		if strings.Contains(string(m), `"method":"session/set_model"`) && strings.Contains(string(m), `"modelId":"gemini-3.8-flash","sessionId":"a2"`) {
			found = true
		}
		if strings.Contains(string(m), `"session/set_config_option"`) {
			t.Errorf("agy's session target is applied only by session/set_model: %s", m)
		}
	}
	if !found {
		t.Errorf("sessionReady must re-apply the chosen agy model via session/set_model, got %s", bytes.Join(msgs, nil))
	}
}

// TestACPControlRejectedAntigravityModelDoesNotPoisonReplay: a model agy refuses reaches the editor as
// agy's own error and never becomes what sessionReady applies to the next session.
func TestACPControlRejectedAntigravityModelDoesNotPoisonReplay(t *testing.T) {
	c := newAntigravityControl(t, "gemini-3.1-pro")
	toEd(c, []byte(antigravitySessionNew))
	_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"a1","configId":"model","value":"gemini-3.8-flash"}}`))
	refusal := toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32602,"message":"unsupported model"}}`))
	if len(c.nativePending) != 0 {
		t.Fatalf("rejected agy model set leaked pending request ids: %v", c.nativePending)
	}
	if !strings.Contains(string(refusal), `"id":9`) || !strings.Contains(string(refusal), `"message":"unsupported model"`) ||
		strings.Contains(string(refusal), `"result"`) {
		t.Fatalf("agy's refusal did not reach the editor as a failed request:\n%s", refusal)
	}
	joined := string(bytes.Join(c.sessionReady("a2"), nil))
	if c.model != "gemini-3.1-pro" || c.target.Model != "gemini-3.1-pro" || strings.Contains(joined, "gemini-3.8-flash") ||
		!strings.Contains(joined, `"modelId":"gemini-3.1-pro"`) {
		t.Fatalf("rejected agy model poisoned the replay: model=%q target=%+v settings=%s", c.model, c.target, joined)
	}
}

func TestACPControlRejectedSynthesizedModelDoesNotPoisonRecreate(t *testing.T) {
	c := newGrokControl(t, "grok-4.5")
	toEd(c, []byte(grokSessionNew))
	_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
	rollback := toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32602,"message":"unsupported model"}}`))
	if len(c.nativePending) != 0 {
		t.Fatalf("rejected synthesized model set leaked pending request ids: %v", c.nativePending)
	}
	if !strings.Contains(string(rollback), `"id":9`) ||
		!strings.Contains(string(rollback), "Model grok-4.6 was rejected: unsupported model. Restored grok-4.5.") ||
		strings.Contains(string(rollback), `"result"`) ||
		strings.Contains(string(rollback), "different target") {
		t.Fatalf("rejected synthesized model did not remain a visible failed request:\n%s", rollback)
	}
	// Grok takes its model on the launch command, so the recreate target is the next spawn's.
	next, _, ok := c.PeekSpawnTarget()
	if c.model != "grok-4.5" || c.target.Model != "grok-4.5" || !ok || next.Model != "grok-4.5" {
		t.Fatalf("rejected synthesized model poisoned the recreate target: model=%q target=%+v next=%+v ok=%v", c.model, c.target, next, ok)
	}
}

func TestACPControlModelAgentMigrationRestartsAndRecreatesEverySession(t *testing.T) {
	c := newGrokControl(t, "grok-4.5")
	toEd(c, []byte(grokSessionNew))
	toEd(c, []byte(strings.Replace(grokSessionNew, `"sessionId":"g1"`, `"sessionId":"g2"`, 1)))
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":77,"method":"session/prompt","params":{"sessionId":"g2","prompt":[{"type":"text","text":"still working"}]}}`))

	handled, _, translated, _ := c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
	if handled || !strings.Contains(string(translated), `"method":"session/set_model"`) {
		t.Fatalf("model request was not translated through the provider: handled=%v request=%s", handled, translated)
	}
	response := []byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32600,"message":"agent type mismatch","data":{"code":"MODEL_SWITCH_INCOMPATIBLE_AGENT","suggestion":"start_new_session"}}}`)
	out, restart := c.toEditor(response)
	if !restart || strings.Contains(string(out), `"error"`) || !strings.Contains(string(out), `"currentValue":"grok-4.6"`) {
		t.Fatalf("structured new-session recovery = restart %v response %s, want successful model ack", restart, out)
	}
	if c.model != "grok-4.6" || c.target.Model != "grok-4.6" {
		t.Fatalf("migration target was not committed: model=%q target=%+v", c.model, c.target)
	}
	for _, sid := range []string{"g1", "g2"} {
		if !c.shouldRecreateSession(sid) {
			t.Errorf("active session %s was not marked for fresh native recreation", sid)
		}
	}
	if !c.resend["g2"] {
		t.Error("in-flight prompt on another session was not armed for transparent resend")
	}

	snapshot := c.Snapshot()
	restored := newGrokControl(t, "grok-4.5")
	restored.Restore(snapshot)
	if !restored.shouldRecreateSession("g1") || !restored.shouldRecreateSession("g2") {
		t.Fatalf("snapshot lost forced recreation intent: %v", restored.recreate)
	}
	c.sessionRecreated("g1")
	if c.shouldRecreateSession("g1") || !c.needPreamble["g1"] {
		t.Fatalf("successful recreation did not consume intent and arm carry: recreate=%v preamble=%v", c.recreate, c.needPreamble)
	}
	c.sessionClosed("g2")
	if c.shouldRecreateSession("g2") {
		t.Fatal("closing a session retained stale recreation intent")
	}
}

func TestACPControlModelAgentMigrationRequiresExactLatestSignal(t *testing.T) {
	t.Run("near miss remains rejection", func(t *testing.T) {
		c := newGrokControl(t, "grok-4.5")
		toEd(c, []byte(grokSessionNew))
		_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
		out, restart := c.toEditor([]byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32600,"message":"agent type mismatch","data":{"code":"MODEL_SWITCH_INCOMPATIBLE_AGENT","suggestion":"retry"}}}`))
		if restart || !strings.Contains(string(out), `"error"`) || c.model != "grok-4.5" {
			t.Fatalf("near-miss signal changed target: restart=%v model=%q response=%s", restart, c.model, out)
		}
	})

	t.Run("superseded response cannot restart", func(t *testing.T) {
		c := newGrokControl(t, "grok-4.5")
		toEd(c, []byte(grokSessionNew))
		_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
		_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":10,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-composer-2.5-fast"}}`))
		toEd(c, []byte(`{"jsonrpc":"2.0","id":10,"result":{}}`))
		out, restart := c.toEditor([]byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32600,"message":"agent type mismatch","data":{"code":"MODEL_SWITCH_INCOMPATIBLE_AGENT","suggestion":"start_new_session"}}}`))
		if restart || !strings.Contains(string(out), `"error"`) || c.model != "grok-composer-2.5-fast" || len(c.recreate) != 0 {
			t.Fatalf("stale migration response overrode latest target: restart=%v model=%q recreate=%v response=%s", restart, c.model, c.recreate, out)
		}
	})
}

func TestACPControlDelayedModelSuccessStaysWithOriginProvider(t *testing.T) {
	c := newGrokControl(t, "grok-4.5")
	toEd(c, []byte(grokSessionNew))
	_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"default"}})
	if handled, restart, _ := selectorSet(t, c, CoopProviderID, "codex"); !handled || !restart {
		t.Fatalf("provider switch = handled %v restart %v", handled, restart)
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"result":{}}`))
	if c.lead != "codex" || c.target.Provider != "codex" || c.model == "grok-4.6" || c.target.Model == "grok-4.6" {
		t.Fatalf("delayed Grok response poisoned active target: lead=%q model=%q target=%+v", c.lead, c.model, c.target)
	}
	if got := c.plainTargets["grok"].Model; got != "grok-4.6" {
		t.Fatalf("accepted origin-provider preference = %q, want grok-4.6", got)
	}
}

func TestACPControlChildResetDiscardsUnacceptedSynthesizedModel(t *testing.T) {
	c := newGrokControl(t, "grok-4.5")
	toEd(c, []byte(grokSessionNew))
	_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
	if got := string(c.cached["g1"]); !strings.Contains(got, `"currentValue":"grok-4.5"`) || strings.Contains(got, `"currentValue":"grok-4.6"`) {
		t.Fatalf("unaccepted model changed the cached toolbar before reset: %s", got)
	}
	c.childReset()
	if len(c.nativePending) != 0 || len(c.nativeLatest) != 0 {
		t.Fatalf("child reset retained unresolved target changes: pending=%v latest=%v", c.nativePending, c.nativeLatest)
	}
	if got := string(c.cached["g1"]); !strings.Contains(got, `"currentValue":"grok-4.5"`) || strings.Contains(got, `"currentValue":"grok-4.6"`) {
		t.Fatalf("child reset changed the last accepted model: %s", got)
	}
}

func TestACPControlSynthesizedModelResponsesUseRequestOrder(t *testing.T) {
	c := newGrokControl(t, "grok-4.5")
	toEd(c, []byte(grokSessionNew))
	_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
	_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":10,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-composer-2.5-fast"}}`))
	// The newest response wins even when it arrives first; the older late success is stale.
	toEd(c, []byte(`{"jsonrpc":"2.0","id":10,"result":{}}`))
	toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"result":{}}`))
	if c.model != "grok-composer-2.5-fast" || c.plainTargets["grok"].Model != "grok-composer-2.5-fast" {
		t.Fatalf("reversed responses selected model=%q preference=%+v, want newest grok-composer-2.5-fast", c.model, c.plainTargets["grok"])
	}
}

func TestACPControlSynthesizedLatestFailureRestoresEarlierAcceptedChange(t *testing.T) {
	c := newGrokControl(t, "grok-4.5")
	toEd(c, []byte(grokSessionNew))
	_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-4.6"}}`))
	_, _, _, _ = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":10,"method":"session/set_config_option","params":{"sessionId":"g1","configId":"model","value":"grok-composer-2.5-fast"}}`))
	toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"result":{}}`))
	rollback := toEd(c, []byte(`{"jsonrpc":"2.0","id":10,"error":{"code":-32602,"message":"unsupported model"}}`))
	if c.model != "grok-4.6" || !strings.Contains(string(rollback), "Restored grok-4.6") {
		t.Fatalf("latest rejection did not restore earlier accepted change: model=%q\n%s", c.model, rollback)
	}
}

// TestACPControlAntigravityPresetHidesModel: on a preset the ladder owns the model — agy's model select
// stays hidden, a stale editor pick is ignored, and sessionReady re-applies the active rung through
// agy's session/set_model. A models-field answer gets no synthesized dropdown on a preset either.
func TestACPControlAntigravityPresetHidesModel(t *testing.T) {
	c := newAntigravityControl(t, "gemini-3.1-pro")
	c.sel = Selection{Preset: "frontier"}
	c.target = agents.Target{Provider: "antigravity", Model: "gemini-3.1-pro"}
	out := toEd(c, []byte(antigravitySessionNew))
	ids, _ := configOptionIDs(t, out)
	if slices.Contains(ids, "model") {
		t.Errorf("on a preset agy's model select is hidden — the ladder owns it, got %v", ids)
	}
	// Zed may still replay a persisted model pick: swallowed, never forwarded to the adapter,
	// never recorded as coop's model.
	h, _, inject, restart := c.fromEditor([]byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"a1","configId":"model","value":"gemini-3.8-flash"}}` + "\n"))
	if !h || inject != nil || restart {
		t.Errorf("a model set on a preset must be swallowed (handled, no inject, no restart), got h=%v inject=%s restart=%v", h, inject, restart)
	}
	if c.model == "gemini-3.8-flash" {
		t.Error("a preset session must not overwrite coop's model with a live pick — the ladder owns it")
	}
	joined := string(bytes.Join(c.sessionReady("a1"), nil))
	if !strings.Contains(joined, `"method":"session/set_model"`) || !strings.Contains(joined, `"modelId":"gemini-3.1-pro"`) {
		t.Errorf("sessionReady must re-apply the active agy preset target: %s", joined)
	}

	synth := newGrokControl(t, "grok-4.5")
	synth.sel = Selection{Preset: "frontier"}
	if ids, _ := configOptionIDs(t, toEd(synth, []byte(grokSessionNew))); slices.Contains(ids, "model") || synth.leadUsesSetModel {
		t.Errorf("on a preset no model dropdown is synthesized from a models field, got %v (set_model latched: %v)", ids, synth.leadUsesSetModel)
	}
}

// TestACPControlNativeModelNotSynthesized: codex-acp (verified against its source) and agy emit BOTH a
// `models` field AND a native `model` configOption, so coop must NOT synthesize its own — the native
// option flows through and a model set stays a native set_config_option (leadUsesSetModel off).
func TestACPControlNativeModelNotSynthesized(t *testing.T) {
	codexNew := `{"jsonrpc":"2.0","id":"3","result":{"sessionId":"c1","models":{"currentModelId":"gpt-5.5","availableModels":[{"modelId":"gpt-5.5","name":"GPT-5.5"}]},"configOptions":[{"id":"model","type":"select","currentValue":"gpt-5.5","options":[{"value":"gpt-5.5","name":"GPT-5.5"},{"value":"gpt-5","name":"GPT-5"}]}]}}` + "\n"
	for _, tc := range []struct{ provider, sessionNew, sid, pick string }{
		{"codex", codexNew, "c1", "gpt-5"},
		{"antigravity", antigravitySessionNew, "a1", "gemini-3.8-flash"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			dir := t.TempDir()
			c := New(&config.Config{ConfigDir: dir}, tc.provider, "", "", dir, Selection{}, []string{"frontier"}, nil, testHost())
			out := toEd(c, []byte(tc.sessionNew))
			ids, _ := configOptionIDs(t, out)
			// Exactly one model option — the adapter's native one, not a coop duplicate.
			n := 0
			for _, id := range ids {
				if id == "model" {
					n++
				}
			}
			if n != 1 {
				t.Errorf("want exactly one (native) model option, got %d in %v", n, ids)
			}
			if c.leadUsesSetModel {
				t.Error("leadUsesSetModel must stay off when the adapter already emits a native model option")
			}
			// A native model set passes through to the adapter (handled=false), never translated.
			set := `{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"` + tc.sid + `","configId":"model","value":"` + tc.pick + `"}}`
			if h, _, adapter, _ := c.fromEditor([]byte(set)); h || adapter != nil {
				t.Errorf("a native model set must pass through (handled=%v, inject=%s)", h, adapter)
			}
		})
	}
}

// TestACPControlRetargetsLegacyCurrentModel: an editor without config options reads the model from a
// session result's models.currentModelId, so it must name what sessionReady applies next, as the model
// option does. Codex ids carry the effort, and a Codex model change keeps the session's effort.
func TestACPControlRetargetsLegacyCurrentModel(t *testing.T) {
	const codexModels = `{"currentModelId":"gpt-6.1-sol[low]","availableModels":[{"modelId":"gpt-6.1-sol[low]","name":"Sol"},{"modelId":"gpt-6-luna[low]","name":"Luna"},{"modelId":"gpt-6-luna[high]","name":"Luna"}]}`
	for _, tc := range []struct {
		name, provider, model, effort, models, want string
	}{
		{"codex model and effort", "codex", "gpt-6-luna", "high", codexModels, "gpt-6-luna[high]"},
		{"codex keeps the session effort", "codex", "gpt-6-luna", "", codexModels, "gpt-6-luna[low]"},
		{"codex model it does not list", "codex", "gpt-7", "high", codexModels, "gpt-6.1-sol[low]"},
		{"antigravity set_model id", "antigravity", "gemini-3.8-flash-high", "", `{"currentModelId":"gemini-3.1-pro-low","availableModels":[{"modelId":"gemini-3.1-pro-low"},{"modelId":"gemini-3.8-flash-high"}]}`, "gemini-3.8-flash-high"},
		{"antigravity family and effort", "antigravity", "gemini-3.6-flash", "low", `{"currentModelId":"gemini-3.1-pro-low","availableModels":[{"modelId":"gemini-3.1-pro-low"},{"modelId":"gemini-3.6-flash-high"},{"modelId":"gemini-3.6-flash-low"}]}`, "gemini-3.6-flash-low"},
		{"grok sets no model in session", "grok", "grok-4.5", "", `{"currentModelId":"grok-4.6","availableModels":[{"modelId":"grok-4.5"},{"modelId":"grok-4.6"}]}`, "grok-4.6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := New(&config.Config{ConfigDir: dir}, tc.provider, tc.model, tc.effort, dir, Selection{}, nil, nil, testHost())
			for _, result := range []string{`{"sessionId":"S","models":` + tc.models + `}`, `{"models":` + tc.models + `}`} {
				out := toEd(c, []byte(`{"jsonrpc":"2.0","id":2,"result":`+result+`}`+"\n"))
				var m struct {
					Result struct {
						Models struct {
							CurrentModelID string `json:"currentModelId"`
						} `json:"models"`
					} `json:"result"`
				}
				if err := json.Unmarshal(out, &m); err != nil {
					t.Fatalf("decode %s: %v", out, err)
				}
				if m.Result.Models.CurrentModelID != tc.want {
					t.Errorf("%s: currentModelId = %q, want %q", result, m.Result.Models.CurrentModelID, tc.want)
				}
			}
		})
	}
}

// TestACPControlSessionAnswerShowsTheTargetEffort: the settings sessionReady sends right after a
// session/new answer reach the editor in a config_option_update, but an editor that never reads it
// keeps what the answer lists. So the answer already names the target's model and effort, wherever
// the adapter lists that effort. A later notification or option answer shows the adapter's own values.
func TestACPControlSessionAnswerShowsTheTargetEffort(t *testing.T) {
	const (
		codex = `[{"id":"model","type":"select","currentValue":"gpt-6.1-sol","options":[{"value":"gpt-6.1-sol","name":"Sol"},{"value":"gpt-6-luna","name":"Luna"}]},` +
			`{"id":"reasoning_effort","type":"select","currentValue":"low","options":[{"value":"low","name":"Low"},{"value":"medium","name":"Medium"},{"value":"high","name":"High"}]}]`
		claude = `[{"id":"mode","type":"select","currentValue":"default","options":[{"value":"default","name":"Default"},{"value":"bypassPermissions","name":"Bypass"}]},` +
			`{"id":"model","type":"select","currentValue":"default","options":[{"value":"default","name":"Default"},{"value":"sonnet","name":"Sonnet"}]},` +
			`{"id":"effort","type":"select","currentValue":"default","options":[{"value":"default","name":"Default"},{"value":"low","name":"Low"},{"value":"high","name":"High"}]}]`
	)
	for _, tc := range []struct {
		name, provider, model, effort, options, effortID string
		adapterEffort, wantEffort                        string // the adapter's own value, and what session/new should show
	}{
		{"codex", "codex", "gpt-6-luna", "high", codex, "reasoning_effort", "low", "high"},
		{"claude", "claude", "sonnet", "high", claude, "effort", "default", "high"},
		{"an effort the adapter does not list", "codex", "gpt-6-luna", "xhigh", codex, "reasoning_effort", "low", "low"},
		{"no effort to set", "codex", "gpt-6-luna", "", codex, "reasoning_effort", "low", "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := &config.Config{ConfigDir: dir}
			c := New(cfg, tc.provider, tc.model, tc.effort, dir, Selection{}, nil, nil, testHost())
			shown := func(line string) map[string]string {
				t.Helper()
				out := toEd(c, []byte(line+"\n"))
				var m struct {
					Result struct {
						ConfigOptions []struct{ ID, CurrentValue string } `json:"configOptions"`
					} `json:"result"`
					Params struct {
						Update struct {
							ConfigOptions []struct{ ID, CurrentValue string } `json:"configOptions"`
						} `json:"update"`
					} `json:"params"`
				}
				if err := json.Unmarshal(out, &m); err != nil {
					t.Fatalf("decode %s: %v", out, err)
				}
				options := append(m.Result.ConfigOptions, m.Params.Update.ConfigOptions...)
				values := map[string]string{}
				for _, o := range options {
					values[o.ID] = o.CurrentValue
				}
				return values
			}
			answer := shown(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S","configOptions":` + tc.options + `}}`)
			if answer["model"] != tc.model || answer[tc.effortID] != tc.wantEffort {
				t.Errorf("session/new shows model=%q %s=%q, want %q and %q", answer["model"], tc.effortID, answer[tc.effortID], tc.model, tc.wantEffort)
			}
			if _, listed := answer["mode"]; listed {
				t.Errorf("coop's permission mode reached the editor: %v", answer)
			}
			// What the adapter says about a running session stays its word.
			update := shown(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"config_option_update","configOptions":` + tc.options + `}}}`)
			reply := shown(`{"jsonrpc":"2.0","id":3,"result":{"configOptions":` + tc.options + `}}`)
			if update[tc.effortID] != tc.adapterEffort || reply[tc.effortID] != tc.adapterEffort {
				t.Errorf("after session/new, %s shows %q in an update and %q in an option answer, want the adapter's %q",
					tc.effortID, update[tc.effortID], reply[tc.effortID], tc.adapterEffort)
			}
		})
	}
}

// TestACPControlPassthrough: a non-config line (the bulk of ACP traffic) is returned byte-identical.
func TestACPControlPassthrough(t *testing.T) {
	c := newTestControl(t)
	line := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}` + "\n")
	if got := toEd(c, line); string(got) != string(line) {
		t.Errorf("passthrough changed a non-config line:\n%s", got)
	}
}

func TestACPControlSelectorsRequireSettingMethod(t *testing.T) {
	for _, method := range []string{"session/set_model", "session/update", "unknown", ""} {
		t.Run(method, func(t *testing.T) {
			c := newTestControl(t)
			c.sel = Selection{Account: "personal"}
			before := c.selection()
			line := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":%q,"params":{"sessionId":"s","configId":"coop_account","value":"work"}}`, method))
			handled, response, rewrite, restart := c.fromEditor(line)
			if handled || len(response) != 0 || len(rewrite) != 0 || restart || c.selection() != before {
				t.Errorf("unrelated method changed selection: handled=%v response=%s rewrite=%s restart=%v selection=%+v", handled, response, rewrite, restart, c.selection())
			}
		})
	}
}

// TestACPControlFromEditor: coop's own selector set is intercepted; a REAL change restarts and the ack
// shows the new currentValue; a NO-OP set (the value it's already on — Zed's default_config_options
// echo at startup) is acked but does NOT restart; a native option set passes straight through.
func TestACPControlFromEditor(t *testing.T) {
	c := newTestControl(t)
	c.sel = Selection{Account: "personal"} // deterministic starting point
	// A prior session/new rewrite would have cached the option array (coop's dropdowns first).
	c.cached["s"] = json.RawMessage(`[{"id":"coop_account","currentValue":"personal"},{"id":"model"}]`)

	// A native option set (model/effort/fast) passes through to the adapter untouched.
	if h, _, _, _ := c.fromEditor([]byte(`{"jsonrpc":"2.0","id":5,"method":"session/set_config_option","params":{"sessionId":"s","configId":"model","value":"sonnet"}}`)); h {
		t.Error("a native model set must pass through (handled=false), not be intercepted")
	}

	// A NO-OP account set (the value it's already on) is handled but must NOT restart — else it respawns
	// the box at startup before any transcript, and session/load fails "Resource not found" (the reported bug).
	if h, _, _, restart := c.fromEditor([]byte(`{"jsonrpc":"2.0","id":6,"method":"session/set_config_option","params":{"sessionId":"s","configId":"coop_account","value":"personal"}}`)); !h || restart {
		t.Errorf("no-op coop_account = (handled=%v restart=%v), want handled with NO restart", h, restart)
	}

	// A real change restarts, updates the selection, and the ack echoes the NEW currentValue.
	h, resp, _, restart := c.fromEditor([]byte(`{"jsonrpc":"2.0","id":7,"method":"session/set_config_option","params":{"sessionId":"s","configId":"coop_account","value":"work"}}`))
	if !h || !restart {
		t.Errorf("coop_account change = (handled=%v restart=%v), want both true", h, restart)
	}
	if !strings.Contains(string(resp), `"currentValue":"work"`) {
		t.Errorf("ack's Account dropdown must show the new currentValue work (not the stale cache), got: %s", resp)
	}
	if sel := c.selection(); sel.Account != "work" || sel.Preset != "" {
		t.Errorf("after account work, selection = %+v", sel)
	}

	_, resp, _, restart = c.fromEditor([]byte(`{"jsonrpc":"2.0","id":8,"method":"session/set_config_option","params":{"sessionId":"s","configId":"coop_preset","value":"frontier"}}`))
	if !restart {
		t.Fatal("entering a preset must restart")
	}
	if sel := c.selection(); sel != (Selection{Preset: "frontier"}) {
		t.Errorf("after preset frontier, selection = %+v; preset must clear plain state", sel)
	}
	if ids, _ := configOptionIDs(t, resp); !slices.Equal(ids, []string{CoopPresetID}) {
		t.Errorf("active preset ack options = %v, want only %s", ids, CoopPresetID)
	}
}

// TestACPControlSessionReady: for claude, coop force-sets mode=bypassPermissions + its model on the
// adapter, via InjectPrefix ids the proxy swallows.
func TestACPControlSessionReady(t *testing.T) {
	c := newTestControl(t)
	var joined string
	for _, m := range c.sessionReady("s1") {
		joined += string(m)
	}
	for _, want := range []string{"bypassPermissions", "opus[1m]", acpproxy.InjectPrefix, "session/set_config_option"} {
		if !strings.Contains(joined, want) {
			t.Errorf("sessionReady force-sets missing %q:\n%s", want, joined)
		}
	}
}

// TestACPControlPresetForcesActiveTarget: the preset ladder owns the complete target. sessionReady
// applies that rung's model then effort, never the launch-time model that predated the preset.
func TestACPControlPresetForcesActiveTarget(t *testing.T) {
	c := newTestControl(t) // model = opus[1m]
	c.sel = Selection{Preset: "frontier"}
	c.target = agents.Target{Provider: "claude", Model: "claude-fable-5", Effort: "xhigh"}

	joined := string(bytes.Join(c.sessionReady("s1"), nil))
	modelAt := strings.Index(joined, `"configId":"model"`)
	effortAt := strings.Index(joined, `"configId":"effort"`)
	if modelAt < 0 || effortAt <= modelAt || !strings.Contains(joined, `"value":"claude-fable-5"`) || !strings.Contains(joined, `"value":"xhigh"`) {
		t.Errorf("sessionReady must force the active preset model then effort:\n%s", joined)
	}
	if strings.Contains(joined, `"value":"opus[1m]"`) {
		t.Errorf("sessionReady leaked the pre-preset launch model:\n%s", joined)
	}

	// On a preset the native dropdowns are hidden outright — the ladder and roles own them.
	in := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","configOptions":[` +
		`{"id":"model","type":"select","currentValue":"claude-fable-5","options":[{"value":"opus[1m]","name":"Opus"},{"value":"claude-fable-5","name":"Fable"}]},` +
		`{"id":"effort","type":"select","currentValue":"high","options":[]},` +
		`{"id":"fast","type":"select","currentValue":"off","options":[]}]}}` + "\n"
	ids, _ := configOptionIDs(t, toEd(c, []byte(in)))
	for _, id := range ids {
		if id == "model" || id == "effort" || id == "fast" {
			t.Errorf("preset session must hide the native %q dropdown, got %v", id, ids)
		}
	}
	if !slices.Contains(ids, "coop_preset") {
		t.Errorf("coop's own dropdowns must survive the preset filter, got %v", ids)
	}

	// Back on a credential, the natives return and the retarget applies again.
	c.sel = Selection{Account: "personal"}
	out := toEd(c, []byte(in))
	if !strings.Contains(string(out), `"currentValue":"opus[1m]"`) {
		t.Errorf("credential session should default the model to coop's:\n%s", out)
	}
}

// TestACPControlPresetSwallowsNativeSet: on a preset a native set_config_option (Zed replaying its
// persisted defaults) is answered by coop and never reaches the adapter; on a credential it passes
// through untouched. Selecting the preset itself acks with the natives already gone — the cache
// can't resurrect them ahead of the restart's box truth.
func TestACPControlPresetSwallowsNativeSet(t *testing.T) {
	c := newTestControl(t)
	c.sel = Selection{Account: "personal"}

	// Cache a full native option set, as a session/new rewrite would.
	in := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","configOptions":[` +
		`{"id":"model","type":"select","currentValue":"opus[1m]","options":[{"value":"opus[1m]","name":"Opus"}]},` +
		`{"id":"effort","type":"select","currentValue":"high","options":[]}]}}` + "\n"
	toEd(c, []byte(in))

	// On a credential a native set passes through to the adapter.
	set := []byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"effort","value":"max"}}` + "\n")
	if h, _, _, _ := c.fromEditor(set); h {
		t.Fatal("a native set on a credential session must pass through (handled=false)")
	}

	// Selecting a preset acks with coop-only options.
	sw := []byte(`{"jsonrpc":"2.0","id":10,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"coop_preset","value":"frontier"}}` + "\n")
	h, ack, _, restart := c.fromEditor(sw)
	if !h || !restart {
		t.Fatalf("selecting a preset must be handled + restart, got h=%v restart=%v", h, restart)
	}
	ids, _ := configOptionIDs(t, ack)
	for _, id := range ids {
		if !strings.HasPrefix(id, "coop_") {
			t.Errorf("the preset-select ack must not resurrect native option %q, got %v", id, ids)
		}
	}

	// Under the preset the same native set is swallowed: handled, nothing to the adapter, no restart.
	if h, _, inject, restart := c.fromEditor(set); !h || inject != nil || restart {
		t.Errorf("a native set on a preset must be swallowed, got h=%v inject=%s restart=%v", h, inject, restart)
	}
}

// TestACPControlSessionReadyNonClaude: mode=bypassPermissions is a claude option, so a non-claude lead
// must NOT get it (yolo comes from autoReply instead); coop's model set still goes out.
func TestACPControlSessionReadyNonClaude(t *testing.T) {
	c := New(&config.Config{ConfigDir: t.TempDir()}, "codex", "gpt-5", "", t.TempDir(), Selection{}, nil, nil, testHost())
	c.target = agents.Target{Provider: "codex", Model: "gpt-5", Effort: "xhigh"}
	joined := string(bytes.Join(c.sessionReady("s1"), nil))
	if strings.Contains(joined, "bypassPermissions") {
		t.Errorf("codex must not get claude's mode=bypassPermissions:\n%s", joined)
	}
	modelAt := strings.Index(joined, `"configId":"model"`)
	effortAt := strings.Index(joined, `"configId":"reasoning_effort"`)
	if modelAt < 0 || effortAt <= modelAt || !strings.Contains(joined, `"value":"gpt-5"`) || !strings.Contains(joined, `"value":"xhigh"`) {
		t.Errorf("Codex target must apply model then reasoning effort:\n%s", joined)
	}
}

func TestACPControlInjectedSettingFailureIsVisible(t *testing.T) {
	c := New(&config.Config{ConfigDir: t.TempDir()}, "codex", "gpt-5", "", t.TempDir(), Selection{}, nil, nil, testHost())
	c.target = agents.Target{Provider: "codex", Model: "gpt-5"}
	msg := c.sessionReady("s1")[0]
	var request struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(msg, &request); err != nil || request.ID == "" {
		t.Fatalf("decode injected request: %v (%s)", err, msg)
	}
	failed := []byte(`{"jsonrpc":"2.0","id":"` + request.ID + `","error":{"code":-32602,"message":"unsupported model"}}`)
	notice := c.injectedResponse(msg, failed)
	for _, want := range []string{"session/update", `"sessionId":"s1"`, "model=gpt-5", "unsupported model", "different target"} {
		if !strings.Contains(string(notice), want) {
			t.Errorf("visible setting failure missing %q: %s", want, notice)
		}
	}
}

// Claude offers fast mode only for a model that has it. Its refusal on another model is optional:
// no "could not apply" notice, while a refused model still gets one.
// A server's model that refuses the target's effort keeps its own level, and the session says which.
func TestACPControlRefusedServerEffortNamesTheLevelInUse(t *testing.T) {
	agents.SetServerAccounts(func(account string) string {
		if account == "openrouter" {
			return "openrouter"
		}
		return ""
	})
	t.Cleanup(func() { agents.SetServerAccounts(nil) })
	c := New(&config.Config{ConfigDir: t.TempDir()}, "codex", "", "", t.TempDir(), Selection{}, nil, nil, testHost())
	c.target = agents.Target{Provider: "codex", Model: "deepseek-flash", Effort: "xhigh", Accounts: []string{"openrouter"}}
	if said := signInText("codex", "openrouter"); !strings.Contains(said, "coop login openrouter") {
		t.Errorf("a server's failed sign-in names another command: %s", said)
	}
	var effort []byte
	for _, msg := range c.sessionReady("s1") {
		if strings.Contains(string(msg), `"configId":"reasoning_effort"`) {
			effort = msg
		}
	}
	if effort == nil || !c.optionalSetting(effort) {
		t.Fatalf("a server target's effort is not an optional setting: %s", effort)
	}
	var said bytes.Buffer
	old := stderr
	stderr = &said
	t.Cleanup(func() { stderr = old })
	refused := []byte(`{"jsonrpc":"2.0","id":"x","error":{"code":-32602,"message":"Invalid params"}}`)

	// Before the adapter's list is seen, the notice names no level it cannot know.
	if notice := string(c.injectedResponse(effort, refused)); !strings.Contains(notice, "does not take reasoning effort xhigh") || !strings.Contains(notice, "the model's own level") {
		t.Errorf("notice without the adapter's list: %s", notice)
	}
	options := json.RawMessage(`[{"id":"reasoning_effort","currentValue":"medium","options":[{"value":"low","name":"Low"},{"value":"medium","name":"Medium"},{"value":"high","name":"High"}]}]`)
	if out := c.retargetSettings(options); string(out) != string(options) {
		t.Errorf("an unlisted level changed the options: %s", out)
	}
	said.Reset()
	notice := string(c.injectedResponse(effort, refused))
	want := "deepseek-flash does not take reasoning effort xhigh. The session runs at medium. It takes low, medium, high."
	if !strings.Contains(notice, want) || !strings.Contains(notice, `"sessionId":"s1"`) {
		t.Errorf("notice = %s", notice)
	}
	if said.String() != "coop: "+want+"\n" {
		t.Errorf("stderr = %q", said.String())
	}
	// A level the model lists is set with no word.
	c.target.Effort = "high"
	for _, msg := range c.sessionReady("s1") {
		if strings.Contains(string(msg), `"configId":"reasoning_effort"`) {
			if got := c.injectedResponse(msg, []byte(`{"jsonrpc":"2.0","id":"x","result":{}}`)); got != nil {
				t.Errorf("an accepted level produced a notice: %s", got)
			}
		}
	}
}

func TestACPControlRefusedClaudeFastModeIsOptional(t *testing.T) {
	c := New(&config.Config{ConfigDir: t.TempDir()}, "claude", "", "", t.TempDir(), Selection{}, nil, nil, testHost())
	c.target = agents.Target{Provider: "claude", Model: "sonnet", Fast: true}
	var fast, model []byte
	for _, msg := range c.sessionReady("s1") {
		switch {
		case strings.Contains(string(msg), `"configId":"fast"`):
			fast = msg
		case strings.Contains(string(msg), `"configId":"model"`):
			model = msg
		}
	}
	if fast == nil || model == nil {
		t.Fatal("claude+fast target did not send model and fast settings")
	}
	refused := []byte(`{"jsonrpc":"2.0","id":"x","error":{"code":-32602,"message":"Unknown config option: fast"}}`)
	if !c.optionalSetting(fast) || c.optionalSetting(model) {
		t.Fatalf("optional: fast=%v model=%v", c.optionalSetting(fast), c.optionalSetting(model))
	}
	if notice := c.injectedResponse(fast, refused); notice != nil {
		t.Errorf("refused optional fast mode produced a notice: %s", notice)
	}
	if notice := c.injectedResponse(model, refused); notice == nil {
		t.Error("refused model produced no notice")
	}
}

func TestACPControlNativeTargetSelectionSurvivesRecreate(t *testing.T) {
	c := newTestControl(t)
	model := []byte(`{"jsonrpc":"2.0","id":1,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"model","value":"sonnet"}}` + "\n")
	if handled, _, _, _ := c.fromEditor(model); handled {
		t.Fatal("native model setting must still reach the adapter")
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":1,"result":{"configOptions":[]}}`+"\n"))
	effort := []byte(`{"jsonrpc":"2.0","id":2,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"effort","value":"high"}}` + "\n")
	if handled, _, _, _ := c.fromEditor(effort); handled {
		t.Fatal("native effort setting must still reach the adapter")
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":2,"result":{"configOptions":[]}}`+"\n"))
	joined := string(bytes.Join(c.sessionReady("s1"), nil))
	if !strings.Contains(joined, `"configId":"model","sessionId":"s1","value":"sonnet"`) ||
		!strings.Contains(joined, `"configId":"effort","sessionId":"s1","value":"high"`) {
		t.Fatalf("recreated session lost the native target:\n%s", joined)
	}
}

func TestACPControlRejectedNativeTargetDoesNotPoisonRecreate(t *testing.T) {
	c := newTestControl(t)
	set := []byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"model","value":"not-a-model"}}` + "\n")
	if handled, _, _, _ := c.fromEditor(set); handled {
		t.Fatal("native model setting must reach the adapter")
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32602,"message":"unsupported model"}}`+"\n"))
	joined := string(bytes.Join(c.sessionReady("s1"), nil))
	if strings.Contains(joined, "not-a-model") || !strings.Contains(joined, `"value":"opus[1m]"`) {
		t.Fatalf("recreate target was poisoned by rejected native setting:\n%s", joined)
	}
}

func TestACPControlAdapterRequestCannotAcknowledgeNativeChoice(t *testing.T) {
	c := newTestControl(t)
	set := []byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"model","value":"not-a-model"}}` + "\n")
	c.fromEditor(set)
	request := []byte(`{"jsonrpc":"2.0","id":9,"method":"fs/read_text_file","params":{"path":"example"}}` + "\n")
	if out := toEd(c, request); !bytes.Equal(out, request) {
		t.Fatalf("adapter request changed: %s", out)
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32602,"message":"unsupported model"}}`+"\n"))
	if replay := string(bytes.Join(c.sessionReady("s1"), nil)); strings.Contains(replay, "not-a-model") ||
		!strings.Contains(replay, `"value":"opus[1m]"`) {
		t.Fatalf("adapter request falsely acknowledged rejected choice: %s", replay)
	}
}

func TestACPControlOlderAcceptedTargetWinsAfterNewerRejectsFirst(t *testing.T) {
	c := newTestControl(t)
	first := []byte(`{"jsonrpc":"2.0","id":1,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"model","value":"sonnet"}}` + "\n")
	second := []byte(`{"jsonrpc":"2.0","id":2,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"model","value":"opus"}}` + "\n")
	c.fromEditor(first)
	c.fromEditor(second)
	toEd(c, []byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"unsupported"}}`+"\n"))
	toEd(c, []byte(`{"jsonrpc":"2.0","id":1,"result":{"configOptions":[]}}`+"\n"))
	if c.model != "sonnet" || c.target.Model != "sonnet" {
		t.Fatalf("older accepted response did not become effective after newer rejection: model=%q target=%+v", c.model, c.target)
	}
	if replay := string(bytes.Join(c.sessionReady("s1"), nil)); !strings.Contains(replay, `"value":"sonnet"`) {
		t.Fatalf("effective accepted model was not replayable: %s", replay)
	}
}

func TestACPControlLocalTargetRejectionClearsReusedRequestID(t *testing.T) {
	c := New(&config.Config{ConfigDir: t.TempDir()}, "grok", "grok-4.5", "high", t.TempDir(), Selection{}, nil, nil, testHost())
	c.leadUsesSetModel = true
	c.cached["s1"] = json.RawMessage(`[{"id":"model","currentValue":"grok-4.5"}]`)
	set := []byte(`{"jsonrpc":"2.0","id":9,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"model","value":"grok-composer-2.5-fast"}}` + "\n")
	if handled, _, rewritten, _ := c.fromEditor(set); handled || len(rewritten) == 0 {
		t.Fatalf("synthesized model was not registered for provider forwarding: handled=%v request=%s", handled, rewritten)
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32002,"message":"session unavailable"}}`+"\n"))
	toEd(c, []byte(`{"jsonrpc":"2.0","id":9,"result":{}}`+"\n")) // legal id reuse by an unrelated later request
	if c.model != "grok-4.5" || c.target.Model != "grok-4.5" || len(c.nativePending) != 0 {
		t.Fatalf("locally rejected target survived id reuse: model=%q target=%+v pending=%v", c.model, c.target, c.nativePending)
	}
}

// A model switch keeps the session's effort, so a model that cannot carry it is refused before the
// adapter sees the switch — never run at the provider's default thinking. Claude is the adapter whose
// effort rules refuse a model, so its lead is put on the synthesized session/set_model path here.
func TestACPControlRefusesAModelSwitchTheEffortCannotFollow(t *testing.T) {
	c := New(&config.Config{ConfigDir: t.TempDir()}, "claude", "opus", "high", t.TempDir(), Selection{}, nil, nil, testHost())
	c.leadUsesSetModel = true
	c.cached["s1"] = json.RawMessage(`[{"id":"model","currentValue":"opus"}]`)
	set := func(id int, model string) (bool, []byte, []byte) {
		line := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/set_config_option","params":{"sessionId":"s1","configId":"model","value":%q}}`+"\n", id, model)
		handled, reply, rewritten, _ := c.fromEditor([]byte(line))
		return handled, reply, rewritten
	}
	if handled, reply, rewritten := set(1, "claude-haiku-4-5"); !handled || len(rewritten) != 0 || !strings.Contains(string(reply), "without /high") {
		t.Fatalf("switch to a model without effort = handled %v reply %s forwarded %s, want refused naming the fix", handled, reply, rewritten)
	}
	if c.target.Model != "opus" || len(c.nativePending) != 0 {
		t.Fatalf("refused switch changed the target: %+v pending %v", c.target, c.nativePending)
	}
	if handled, _, rewritten := set(2, "sonnet"); handled || !strings.Contains(string(rewritten), `"session/set_model"`) {
		t.Fatalf("switch to a model that takes the effort = handled %v forwarded %s, want it sent to the adapter", handled, rewritten)
	}
}

func TestACPControlFiltersOnlyExactCarriedPromptEcho(t *testing.T) {
	c := newTestControl(t)
	c.mu.Lock()
	c.appendHistoryLocked("s1", "claude", "user", "earlier question")
	c.appendHistoryLocked("s1", "claude", "assistant", "earlier answer")
	c.mu.Unlock()
	c.sessionRecreated("s1")
	prompt := []byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"real follow-up"}]}}` + "\n")
	_, _, rewritten, _ := fromEditorPrompt(c, prompt)
	preamble := carriedPreamble(rewritten)
	if preamble == "" {
		t.Fatal("rewritten prompt has no carried preamble")
	}
	echo := func(text string) []byte {
		encoded, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
			"sessionId": "s1", "update": map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": text}},
		}})
		return append(encoded, '\n')
	}
	titleEcho := func(text string) []byte {
		encoded, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
			"sessionId": "s1", "update": map[string]any{"sessionUpdate": "session_info_update", "title": text, "meta": "keep"},
		}})
		return append(encoded, '\n')
	}
	queueEcho := func(text string) []byte {
		encoded, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "_x.ai/queue/changed", "params": map[string]any{
			"sessionId": "s1", "entries": []any{map[string]any{"id": "q1", "kind": "prompt", "position": 0, "text": text, "version": 0, "meta": "keep"}},
		}})
		return append(encoded, '\n')
	}
	title := string(toEd(c, titleEcho(strings.Join(strings.Fields(preamble), " ")+" real follow-up")))
	if strings.Contains(title, "[coop] This thread continues") || !strings.Contains(title, "real follow-up") || !strings.Contains(title, `"meta":"keep"`) {
		t.Fatalf("session title filtering changed real text or leaked carry: %s", title)
	}
	// A provider may report the same admitted prompt through more than one update shape.
	if out := toEd(c, echo(preamble)); len(out) != 0 {
		t.Fatalf("exact synthetic echo reached editor: %s", out)
	}

	// Re-admit the same wrapped prompt and reverse the echo order. The exact synthetic substring is
	// removed while both surrounding user-authored fragments and a later title echo survive.
	c.promptForwarded(rewritten, false)
	out := string(toEd(c, echo("before "+preamble+" after")))
	if strings.Contains(out, "[coop] This thread continues") || !strings.Contains(out, "before  after") {
		t.Fatalf("combined echo filtering changed real user text or leaked carry: %s", out)
	}
	if out := toEd(c, titleEcho(preamble)); strings.Contains(string(out), "[coop] This thread continues") || !strings.Contains(string(out), `"meta":"keep"`) {
		t.Fatalf("exact title filtering lost sibling fields or leaked carry: %s", out)
	}
	queued := string(toEd(c, queueEcho("queued "+preamble+" request")))
	if strings.Contains(queued, "[coop] This thread continues") || !strings.Contains(queued, "queued  request") ||
		!strings.Contains(queued, `"meta":"keep"`) || !strings.Contains(queued, `"id":"q1"`) {
		t.Fatalf("queue filtering changed real text/metadata or leaked carry: %s", queued)
	}

	nearMiss := strings.Replace(preamble, "[coop]", "[user]", 1)
	if out := string(toEd(c, echo(nearMiss))); !strings.Contains(out, "[user] This thread continues") {
		t.Fatalf("near-miss user text was filtered: %s", out)
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`+"\n"))
	if out := string(toEd(c, echo(preamble))); !strings.Contains(out, "[coop] This thread continues") {
		t.Fatalf("completed turn retained a stale carry filter: %s", out)
	}

	c.promptForwarded(rewritten, false)
	ordinary := string(toEd(c, echo("user-authored [coop] words")))
	if !strings.Contains(ordinary, "user-authored [coop] words") {
		t.Fatalf("ordinary user chunk was filtered: %s", ordinary)
	}
}

// TestACPControlAutoReply: coop approves every session/request_permission by selecting the adapter's
// allow option (preferring a lasting allow), replying to the adapter and NOT forwarding to the editor;
// any other agent→editor request passes through untouched.
func TestACPControlAutoReply(t *testing.T) {
	c := newTestControl(t)
	perm := `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s1","options":[` +
		`{"optionId":"rej","kind":"reject_once"},{"optionId":"once","kind":"allow_once"},{"optionId":"always","kind":"allow_always"}]}}`
	reply, forward := c.autoReply([]byte(perm))
	if forward {
		t.Error("a permission request must NOT be forwarded to the editor")
	}
	if !strings.Contains(string(reply), `"optionId":"always"`) {
		t.Errorf("autoReply should prefer allow_always, got: %s", reply)
	}
	if !strings.Contains(string(reply), `"outcome":"selected"`) || !strings.Contains(string(reply), `"id":9`) {
		t.Errorf("autoReply must select the option on the same request id, got: %s", reply)
	}
	// A non-permission agent→editor request is left alone.
	if r, fwd := c.autoReply([]byte(`{"jsonrpc":"2.0","id":10,"method":"fs/read_text_file","params":{}}`)); r != nil || !fwd {
		t.Errorf("non-permission request must pass through, got reply=%s forward=%v", r, fwd)
	}
}

// TestACPControlAutoRotate: a rate-limit error on an automatic (Auto) account rotates to the next
// signed-in account and asks for a restart; once every account is cooling it forwards the error
// unchanged; a preset session and non-error lines never credential-rotate.
func TestACPControlAutoRotate(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work"} // the temp cfg isn't "authed", so set the rotation set
	c.autoAccount = "personal"

	limitErr := []byte(`{"jsonrpc":"2.0","id":3,"error":{"code":-32000,"message":"HTTP 429: usage limit reached"}}` + "\n")
	out, restart := c.toEditor(limitErr)
	if !restart {
		t.Fatal("a rate-limit error on a credential session must trigger a restart (rotation)")
	}
	if c.autoAccount != "work" {
		t.Errorf("expected rotation to work, auto account = %q", c.autoAccount)
	}
	if !strings.Contains(string(out), `Claude Code account \"personal\" reached its usage limit. Switched to Claude Code account \"work\". Send your last message again.`) {
		t.Errorf("editor should get coop's switched-to note, got: %s", out)
	}

	// Now on work with personal cooling → nowhere free → forward the error unchanged, no restart.
	out2, restart2 := c.toEditor(limitErr)
	if restart2 {
		t.Error("with every account cooling, must not rotate again")
	}
	if !strings.Contains(string(out2), "429") {
		t.Errorf("the original error should pass through when it can't rotate, got: %s", out2)
	}

	// A non-error line is never a rotation.
	if _, r := c.toEditor([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{}}` + "\n")); r {
		t.Error("a non-error line must not trigger a rotation")
	}

	// A preset session doesn't credential-rotate (it rotates via its own models ladder).
	c.sel, c.limited = Selection{Preset: "frontier"}, map[string]time.Time{}
	if _, r := c.toEditor(limitErr); r {
		t.Error("a preset session must not credential-rotate")
	}
}

// TestChooseAllow: kind preference and fallbacks.
func TestChooseAllow(t *testing.T) {
	cases := []struct {
		opts []permOption
		want string
	}{
		{[]permOption{{"a", "allow_once"}, {"b", "allow_always"}}, "b"},           // lasting beats one-shot
		{[]permOption{{"a", "reject_once"}, {"y", "allow_once"}}, "y"},            // pick the allow
		{[]permOption{{"no", "reject_once"}, {"allow-it", "custom"}}, "allow-it"}, // id-based allow-ish
		{[]permOption{{"first", "weird"}, {"second", "odd"}}, "first"},            // fallback to first
		{nil, ""}, // nothing offered
	}
	for i, tc := range cases {
		if got := chooseAllow(tc.opts); got != tc.want {
			t.Errorf("case %d: chooseAllow=%q want %q", i, got, tc.want)
		}
	}
}

// TestACPControlAutoResendOnRotate: a captured prompt whose turn rate-limits is re-sent transparently
// on the backup credential — the error is swallowed (no editor message) and the session flagged.
func TestACPControlAutoResendOnRotate(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work"}
	c.autoAccount = "personal"

	prompt := []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	if handled, _, _, _ := fromEditorPrompt(c, prompt); handled {
		t.Fatal("a session/prompt must pass through (handled=false)")
	}
	if c.lastPrompt["S"] == nil || c.promptSession[`"p1"`] != "S" {
		t.Fatalf("prompt not captured: lastPrompt=%v promptSession=%v", c.lastPrompt["S"], c.promptSession)
	}

	limitErr := []byte(`{"jsonrpc":"2.0","id":"p1","error":{"code":-32000,"message":"You've hit your session limit"}}` + "\n")
	out, restart := c.toEditor(limitErr)
	if !restart {
		t.Fatal("a rate-limit error must restart")
	}
	// The error is swallowed; the editor sees a config_option_update (the Account menu stays on Auto)
	// and the note that work is being tried.
	if !strings.Contains(string(out), "config_option_update") || !strings.Contains(string(out), `Trying Claude Code account \"work\"`) {
		t.Errorf("rotate should push a dropdown update and say work is tried, got: %s", out)
	}
	if strings.Contains(string(out), `"error"`) || strings.Contains(string(out), "session limit") {
		t.Errorf("the rate-limit error must not reach the editor, got: %s", out)
	}
	if c.autoAccount != "work" {
		t.Errorf("must rotate to work, got %q", c.autoAccount)
	}
	if !c.resend["S"] {
		t.Error("session S must be flagged for resend")
	}
	resumed := c.resumePrompt("S")
	if got := resumed; string(got) != string(prompt) {
		t.Errorf("resumePrompt should return the captured prompt, got: %s", got)
	}
	if got := c.resumePrompt("S"); string(got) != string(prompt) {
		t.Errorf("unadmitted resume must remain retryable, got: %s", got)
	}
	c.promptForwarded(resumed, true)
	if got := c.resumePrompt("S"); got != nil {
		t.Errorf("admitted resume must be consumed, got: %s", got)
	}
}

func TestACPControlAutomaticAccountRateLimitKeepsPolicy(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work"}
	c.autoAccount = "personal"
	prompt := []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	fromEditorPrompt(c, prompt)

	limitErr := []byte(`{"jsonrpc":"2.0","id":"p1","error":{"code":-32603,"message":"provider declined","data":{"errorKind":"rate_limit"}}}` + "\n")
	out, restart := c.toEditor(limitErr)
	if !restart {
		t.Fatal("an automatic account must rotate and retry after a rate limit")
	}
	if sel := c.selection(); sel.Account != "" {
		t.Fatalf("automatic policy became pinned: %+v", sel)
	}
	if c.autoAccount != "work" {
		t.Fatalf("concrete automatic account = %q, want work", c.autoAccount)
	}
	if !bytes.Contains(out, []byte("Trying Claude Code account")) || !bytes.Contains(out, []byte(`\"work\"`)) {
		t.Fatalf("physical rotation must be announced: %s", out)
	}
	if !bytes.Contains(out, []byte(`"id":"coop_account"`)) || !bytes.Contains(out, []byte(`"currentValue":"auto"`)) {
		t.Fatalf("toolbar must remain on Auto after physical rotation: %s", out)
	}
	if _, ok := c.limited[accountLimitKey("claude", "personal")]; !ok {
		t.Fatal("the limited provider/account was not recorded")
	}
	if !c.resend["S"] {
		t.Fatal("automatic rate-limit recovery did not arm the prompt resend")
	}
}

// An account the person chose, in the target or in the Account menu, is used alone (docs/agents.md:
// "A target with `@account`, like `claude:opus@work`, uses only that account"). At its usage limit
// the session waits for that account's reset and sends the prompt again there; only Auto moves to
// another account.
func TestACPControlPinnedAccountWaitsForItsOwnReset(t *testing.T) {
	prompt := []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	limitErr := []byte(`{"jsonrpc":"2.0","id":"p1","error":{"code":-32000,"message":"You've hit your session limit"}}` + "\n")
	newPinned := func(t *testing.T) *Control {
		c := newTestControl(t)
		c.accounts = []string{"personal", "work"}
		c.sel = Selection{Account: "personal"}
		fromEditorPrompt(c, prompt)
		return c
	}

	t.Run("waits on the same account and sends the prompt again", func(t *testing.T) {
		c := newPinned(t)
		out, restart := c.toEditor(limitErr)
		if !restart {
			t.Fatal("a limit on a pinned account must restart the box, to wait for the reset and send the prompt again")
		}
		if sel := c.selection(); sel != (Selection{Account: "personal"}) || c.autoAccount != "" {
			t.Fatalf("the session left its pinned account: selection %+v, auto account %q", sel, c.autoAccount)
		}
		if !bytes.Contains(out, []byte(`Waiting for account \"personal\" on Claude Code to reset its usage limit`)) ||
			bytes.Contains(out, []byte("Trying")) || bytes.Contains(out, []byte("session limit")) {
			t.Fatalf("the editor should hear that it waits for personal, and nothing about another account or the raw error: %s", out)
		}
		if !c.Cooling("claude", "personal") || c.Cooling("claude", "work") {
			t.Fatalf("only the pinned account cools: %v", c.limited)
		}
		if !c.resend["S"] {
			t.Fatal("the prompt must be sent again once the account is back")
		}
		// The next box starts on the pinned account, which is what the factory waits on.
		if target, _, ok := c.SpawnTarget(); !ok || target.Account() != "personal" {
			t.Fatalf("the next box would run on %q (ok=%v), want personal", target.Account(), ok)
		}
	})

	t.Run("passes the limit on when there is no prompt to send again", func(t *testing.T) {
		c := newTestControl(t)
		c.accounts = []string{"personal", "work"}
		c.sel = Selection{Account: "personal"}
		out, restart := c.toEditor(limitErr)
		if restart || !bytes.Contains(out, []byte("session limit")) {
			t.Fatalf("with no prompt to send again the editor gets the provider's own error: restart=%v %s", restart, out)
		}
		if sel := c.selection(); sel != (Selection{Account: "personal"}) {
			t.Fatalf("the session left its pinned account: %+v", sel)
		}
	})

	t.Run("hands over the limit after many waits with no turn completing", func(t *testing.T) {
		c := newPinned(t)
		for i := 1; i <= maxACPLimitWaits; i++ {
			if _, restart := c.toEditor(limitErr); !restart {
				t.Fatalf("wait %d should still wait", i)
			}
			fromEditorPrompt(c, prompt)
		}
		if out, restart := c.toEditor(limitErr); restart || !bytes.Contains(out, []byte("session limit")) {
			t.Fatalf("after %d waits the editor gets the limit error: restart=%v %s", maxACPLimitWaits, restart, out)
		}
	})
}

func TestACPControlCooldownsAreProviderScoped(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"default", "work"}
	c.limited[accountLimitKey("claude", "default")] = time.Now().Add(time.Hour)

	if account, _ := c.nearestReset("codex"); account != "" {
		t.Fatalf("Codex inherited Claude's cooldown for the same account name: %q", account)
	}
	if next := c.nextAccount("codex", "work", time.Now().Add(time.Hour), time.Now()); next != "default" {
		t.Fatalf("Codex should see its default account as free, next = %q", next)
	}
}

// TestACPControlResendOnManualSwitch: a credential/preset switch made while a turn is in flight
// arms the same transparent resend a rate-limit rotation does — the turn completes on the new
// target instead of dying with "agent restarted, please retry".
func TestACPControlResendOnManualSwitch(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work"}
	c.sel = Selection{Account: "personal"}

	prompt := []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	fromEditorPrompt(c, prompt)

	sw := []byte(`{"jsonrpc":"2.0","id":"s1","method":"session/set_config_option","params":{"sessionId":"S","configId":"coop_account","value":"work"}}` + "\n")
	handled, _, _, restart := c.fromEditor(sw)
	if !handled || !restart {
		t.Fatalf("an account switch must be handled + restart, got handled=%v restart=%v", handled, restart)
	}
	if !c.resend["S"] {
		t.Fatal("the in-flight session must be flagged for resend on a manual switch")
	}
	if got := c.resumePrompt("S"); string(got) != string(prompt) {
		t.Errorf("resumePrompt should return the in-flight prompt, got: %s", got)
	}
}

// TestACPControlNoResendForCompletedTurn: a switch AFTER the turn finished must not re-send the
// last prompt — the terminal response already dropped it from the in-flight tracking.
func TestACPControlNoResendForCompletedTurn(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work"}
	c.sel = Selection{Account: "personal"}

	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hi"}]}}`+"\n"))
	c.toEditor([]byte(`{"jsonrpc":"2.0","id":"p1","result":{"stopReason":"end_turn"}}` + "\n"))

	sw := []byte(`{"jsonrpc":"2.0","id":"s1","method":"session/set_config_option","params":{"sessionId":"S","configId":"coop_account","value":"work"}}` + "\n")
	if _, _, _, restart := c.fromEditor(sw); !restart {
		t.Fatal("the switch itself must still restart")
	}
	if c.resend["S"] {
		t.Fatal("a completed turn must not be flagged for resend")
	}
	if got := c.resumePrompt("S"); got != nil {
		t.Errorf("resumePrompt must return nil after a completed turn, got: %s", got)
	}
}

// TestACPControlSuppressesLimitChunk: the rate-limit notice the adapter streams before erroring is
// held and then dropped (not flushed) when the rate-limit error follows — a seamless resend.
func TestACPControlSuppressesLimitChunk(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work"}
	c.sel = Selection{Account: "personal"}
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"continue"}]}}`+"\n"))

	chunk := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"You've hit your session limit"}}}}` + "\n")
	if out, _ := c.toEditor(chunk); out != nil {
		t.Errorf("a rate-limit chunk must be held (not forwarded), got: %s", out)
	}
	if _, restart := c.toEditor([]byte(`{"jsonrpc":"2.0","id":"p1","error":{"message":"You've hit your session limit"}}` + "\n")); !restart {
		t.Fatal("the error must rotate")
	}
	// Model the proxy's restart path: the synthetic resend starts the replacement turn.
	resumed := c.resumePrompt("S")
	if len(resumed) == 0 {
		t.Fatal("rate-limit rotation did not arm a resend")
	}
	c.promptForwarded(resumed, true)
	// A later normal chunk for S must not carry the dropped notice.
	upd := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello"}}}}` + "\n")
	out, _ := c.toEditor(upd)
	if strings.Contains(string(out), "session limit") {
		t.Errorf("the suppressed notice must not resurface, got: %s", out)
	}
	if !strings.Contains(string(out), "hello") {
		t.Errorf("the normal update must pass through, got: %s", out)
	}
	c.toEditor([]byte(`{"jsonrpc":"2.0","id":"p1","result":{"stopReason":"end_turn"}}` + "\n"))
	c.mu.Lock()
	pre := c.preambleLocked("S", false)
	c.mu.Unlock()
	if strings.Contains(pre, "session limit") {
		t.Errorf("the suppressed notice must not enter carried history:\n%s", pre)
	}
}

// TestACPControlFlushesHeldChunkOnContinue: a chunk that merely MENTIONS a limit (no error follows) is
// flushed intact once the turn continues — coop never silently drops legitimate output.
func TestACPControlFlushesHeldChunkOnContinue(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work"}
	c.sel = Selection{Account: "personal"}
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"explain limits"}]}}`+"\n"))

	chunk := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"a 429 rate limit means"}}}}` + "\n")
	if out, _ := c.toEditor(chunk); out != nil {
		t.Errorf("a limit-mentioning chunk is held pending the outcome, got: %s", out)
	}
	next := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":" too many requests"}}}}` + "\n")
	out, _ := c.toEditor(next)
	if !strings.Contains(string(out), "429 rate limit means") || !strings.Contains(string(out), "too many requests") {
		t.Errorf("the held chunk must be flushed before the continuation, got: %s", out)
	}
	if strings.Count(string(out), "\n") != 2 {
		t.Errorf("expected two newline-delimited frames, got: %s", out)
	}
	c.toEditor([]byte(`{"jsonrpc":"2.0","id":"p1","result":{"stopReason":"end_turn"}}` + "\n"))
	c.mu.Lock()
	h := c.history["S"]
	c.mu.Unlock()
	if h == nil || len(h.entries) != 2 || strings.Count(h.entries[1].text, "429 rate limit means") != 1 || strings.Count(h.entries[1].text, "too many requests") != 1 {
		t.Errorf("released warning should be captured exactly once, history=%+v", h)
	}
}

// A session that cannot rotate still holds an auth-looking chunk, so the next content chunk must
// release it in place rather than leave it for the end of the turn.
func TestACPControlFlushesHeldAuthChunkInUngatedSession(t *testing.T) {
	c := newTestControlWithHost(t, testHost()) // no accounts, no preset: nothing to rotate to
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"explain"}]}}`+"\n"))
	notice := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"a 401 means not authenticated"}}}}` + "\n")
	if out, _ := c.toEditor(notice); out != nil {
		t.Fatalf("an auth-looking chunk is held pending the outcome, got: %s", out)
	}
	next := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":" and so on"}}}}` + "\n")
	out, _ := c.toEditor(next)
	if first, second := strings.Index(string(out), "not authenticated"), strings.Index(string(out), "and so on"); first < 0 || second < first {
		t.Fatalf("the held chunk must be flushed in place before the continuation, got: %s", out)
	}
}

func TestACPHistoryIgnoresPrePromptStatus(t *testing.T) {
	c := newTestControl(t)
	startup := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Authentication required"}}}}` + "\n")
	if out, restart := c.toEditor(startup); restart || !bytes.Contains(out, []byte("Authentication required")) {
		t.Fatalf("pre-prompt status should remain editor-visible, out=%s restart=%v", out, restart)
	}
	c.sel = Selection{Account: "personal"}
	limitStatus := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"You've hit your session limit"}}}}` + "\n")
	if out, restart := c.toEditor(limitStatus); restart || !bytes.Contains(out, []byte("session limit")) {
		t.Fatalf("pre-prompt limit status should not be buffered, out=%s restart=%v", out, restart)
	}
	if held := c.takeHeld("S"); held != nil {
		t.Fatalf("pre-prompt limit status leaked into the hold buffer: %s", held)
	}
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hello"}]}}`+"\n"))
	c.toEditor([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"real answer"}}}}` + "\n"))
	c.toEditor([]byte(`{"jsonrpc":"2.0","id":"p1","result":{"stopReason":"end_turn"}}` + "\n"))
	c.mu.Lock()
	h := c.history["S"]
	c.mu.Unlock()
	if h == nil || len(h.entries) != 2 || strings.Contains(h.entries[1].text, "Authentication required") || h.entries[1].text != "real answer" {
		t.Errorf("pre-prompt status contaminated history: %+v", h)
	}
}

func TestACPChildResetClosesOnlyUnresumedPartial(t *testing.T) {
	partial := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"old partial"}}}}` + "\n")
	prompt := []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"first"}]}}` + "\n")

	t.Run("unexpected crash closes partial", func(t *testing.T) {
		c := newTestControl(t)
		fromEditorPrompt(c, prompt)
		toEd(c, partial)
		c.childReset()
		fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p2","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"second"}]}}`+"\n"))
		toEd(c, []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"new answer"}}}}`+"\n"))
		toEd(c, []byte(`{"jsonrpc":"2.0","id":"p2","result":{"stopReason":"end_turn"}}`+"\n"))
		c.mu.Lock()
		h := c.history["S"]
		c.mu.Unlock()
		if h == nil || len(h.entries) != 4 || h.entries[1].text != "old partial" || h.entries[3].text != "new answer" {
			t.Fatalf("crash mixed old and new assistant turns: %+v", h)
		}
	})

	t.Run("armed resend preserves partial", func(t *testing.T) {
		c := newTestControl(t)
		fromEditorPrompt(c, prompt)
		toEd(c, partial)
		c.mu.Lock()
		c.resend["S"] = true
		c.mu.Unlock()
		c.childReset()
		resumed := c.resumePrompt("S")
		c.promptForwarded(resumed, true)
		toEd(c, []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":" then done"}}}}`+"\n"))
		toEd(c, []byte(`{"jsonrpc":"2.0","id":"p1","result":{"stopReason":"end_turn"}}`+"\n"))
		c.mu.Lock()
		h := c.history["S"]
		c.mu.Unlock()
		if h == nil || len(h.entries) != 2 || h.entries[1].text != "old partial then done" {
			t.Fatalf("armed resend did not preserve its partial: %+v", h)
		}
	})
}

func TestACPControlSuppressesAuthenticationChunkFromCarry(t *testing.T) {
	c := newTestControl(t)
	c.sel = Selection{Account: "personal"} // pinned: prove suppression without Auto failover
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hello"}]}}`+"\n"))
	authChunk := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Authentication required"}}}}` + "\n")
	if out, restart := c.toEditor(authChunk); out != nil || restart {
		t.Fatalf("auth chunk should wait for the terminal outcome, out=%s restart=%v", out, restart)
	}
	authError := []byte(`{"jsonrpc":"2.0","id":"p1","error":{"code":-32000,"message":"Authentication required"}}` + "\n")
	out, restart := c.toEditor(authError)
	if restart || !bytes.Contains(out, []byte(`"error"`)) || bytes.Contains(out, []byte(`session/update`)) {
		t.Fatalf("terminal auth error should remain without duplicate chunk, out=%s restart=%v", out, restart)
	}
	c.mu.Lock()
	pre := c.preambleLocked("S", false)
	c.mu.Unlock()
	if strings.Contains(pre, "Authentication required") {
		t.Errorf("suppressed auth chunk entered carried history:\n%s", pre)
	}
}

func TestACPControlHidesProviderAuthenticationMethods(t *testing.T) {
	c := newTestControl(t)
	line := []byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"Grok"},"authMethods":[{"id":"grok-login","name":"Grok Login"}],"agentCapabilities":{"loadSession":true,"auth":{"logout":{}}}}}` + "\n")
	out, restart := c.toEditor(line)
	if restart {
		t.Fatal("initialize response must not restart")
	}
	if !bytes.Contains(out, []byte(`"authMethods":[]`)) || bytes.Contains(out, []byte("grok-login")) || bytes.Contains(out, []byte(`"logout"`)) {
		t.Fatalf("provider auth methods leaked into co:op's immutable editor contract: %s", out)
	}
	if !bytes.Contains(out, []byte(`"name":"Grok"`)) || !bytes.Contains(out, []byte(`"loadSession":true`)) {
		t.Fatalf("hiding auth methods lost unrelated initialize capabilities: %s", out)
	}
}

func TestACPControlRejectsEditorAuthenticationAndLogout(t *testing.T) {
	c := newTestControl(t)
	c.sel = Selection{Account: "personal"}
	for _, method := range []string{"authenticate", "logout"} {
		handled, response, toAdapter, restart := c.fromEditor([]byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":9,"method":%q,"params":{"methodId":"claude-login"}}`+"\n", method,
		)))
		if !handled || restart || toAdapter != nil || !bytes.Contains(response, []byte("coop login claude@personal")) {
			t.Fatalf("%s was not owned by co:op: handled=%v restart=%v adapter=%s response=%s", method, handled, restart, toAdapter, response)
		}
	}
}

func TestACPControlAuthenticationRotatesAutomaticAccountAndResends(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work"}
	c.sel = Selection{} // Account Auto: personal is the current default, work is the fallback.
	prompt := []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hello"}]}}` + "\n")
	fromEditorPrompt(c, prompt)
	authChunk := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Failed to authenticate: OAuth session expired and could not be refreshed"}}}}` + "\n")
	if out, restart := c.toEditor(authChunk); out != nil || restart {
		t.Fatalf("auth chunk should be held for terminal recovery, out=%s restart=%v", out, restart)
	}
	authError := []byte(`{"jsonrpc":"2.0","id":"p1","error":{"code":-32603,"message":"Failed to authenticate: OAuth session expired and could not be refreshed","data":{"errorKind":"authentication_failed"}}}` + "\n")
	out, restart := c.toEditor(authError)
	if !restart || !bytes.Contains(out, []byte("config_option_update")) || !bytes.Contains(out, []byte(`"currentValue":"auto"`)) || bytes.Contains(out, []byte("OAuth session expired")) {
		t.Fatalf("automatic auth recovery should rotate silently, out=%s restart=%v", out, restart)
	}
	if sel := c.selection(); sel.Account != "" {
		t.Fatalf("automatic auth recovery silently pinned the policy: %+v", sel)
	}
	if target, _, ok := c.SpawnTarget(); !ok || target.Account() != "work" {
		t.Fatalf("automatic auth recovery spawn target = %+v, want work", target)
	}
	if !c.resend["S"] || c.heldChunk["S"] != nil {
		t.Fatalf("automatic auth recovery did not arm a clean resend: resend=%v held=%s", c.resend, c.heldChunk["S"])
	}
}

// A session started with --egress offline reaches no provider, so its agent's failed sign-in check is
// no sign-in problem: the session says it is offline, keeps its account, and never asks for coop login.
// That holds for an Auto, a pinned and a preset-owned account, and for a session re-created after a
// restart (the replay hook is the same recovery).
func TestACPControlOfflineAuthenticationNamesTheNetwork(t *testing.T) {
	offline := "An offline session cannot reach Anthropic, which Claude Code needs. Start it without --egress offline."
	authChunk := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Failed to authenticate: OAuth session expired and could not be refreshed"}}}}` + "\n")
	authError := []byte(`{"jsonrpc":"2.0","id":"p1","error":{"code":-32603,"message":"Failed to authenticate: OAuth session expired and could not be refreshed","data":{"errorKind":"authentication_failed"}}}` + "\n")
	for name, sel := range map[string]Selection{
		"auto":   {}, // online, this would rotate to work and resend
		"pinned": {Account: "work"},
		"preset": {Preset: "frontier"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestControl(t)
			c.accounts = []string{"personal", "work"}
			c.sel = sel
			c.MarkOffline()
			before, _, _ := c.SpawnTarget()
			fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hello"}]}}`+"\n"))
			if out, restart := c.toEditor(authChunk); out != nil || restart {
				t.Fatalf("the auth chunk should be held for the turn's outcome, out=%s restart=%v", out, restart)
			}
			out, restart := c.toEditor(authError)
			if restart || !bytes.Contains(out, []byte(offline)) || bytes.Contains(out, []byte("coop login")) || bytes.Contains(out, []byte("OAuth session expired")) || !bytes.Contains(out, []byte(`"code":-32603`)) {
				t.Fatalf("an offline session's auth failure = restart %v, %s; want the offline explanation and no sign-in advice", restart, out)
			}
			if after, _, _ := c.SpawnTarget(); after.String() != before.String() || c.resend["S"] || c.heldChunk["S"] != nil || c.turnActive["S"] {
				t.Fatalf("an offline session changed account or kept turn state: %s -> %s, resend %v, held %s, active %v", before.String(), after.String(), c.resend, c.heldChunk["S"], c.turnActive["S"])
			}
		})
	}
	c := newTestControl(t)
	c.MarkOffline()
	replayed := []byte(`{"jsonrpc":"2.0","id":"coop-replay-new-S","error":{"code":-32603,"message":"Failed to authenticate","data":{"errorKind":"authentication_failed"}}}` + "\n")
	if out, restart, handled := c.maybeRecoverAuthentication(replayed); !handled || restart || !bytes.Contains(out, []byte(offline)) {
		t.Fatalf("a session re-created offline = handled %v, restart %v, %s; want the offline explanation", handled, restart, out)
	}
}

func TestACPControlAuthenticationGivesPinnedLoginRecovery(t *testing.T) {
	c := newTestControl(t)
	c.sel = Selection{Account: "personal"}
	authError := []byte(`{"jsonrpc":"2.0","id":7,"error":{"code":-32603,"message":"Failed to authenticate: OAuth session expired and could not be refreshed","data":{"errorKind":"authentication_failed"}}}` + "\n")
	out, restart := c.toEditor(authError)
	if restart {
		t.Fatal("a pinned account with no automatic fallback must not restart-loop")
	}
	if !bytes.Contains(out, []byte("Sign in to claude@personal on the host:\\n\\n```\\ncoop login claude@personal\\n```")) || bytes.Contains(out, []byte("OAuth session expired")) || !bytes.Contains(out, []byte(`"code":-32603`)) {
		t.Fatalf("pinned account recovery is not actionable: %s", out)
	}
}

func TestAuthenticationErrorRecognizesProviderFailureShapes(t *testing.T) {
	for name, line := range map[string]string{
		"structured adapter error": `{"error":{"message":"provider declined","data":{"errorKind":"authentication_failed"}}}`,
		"existing required shape":  `{"error":{"message":"Authentication required"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if !authenticationError([]byte(line)) {
				t.Fatalf("authentication error was not recognized: %s", line)
			}
		})
	}
	// The pinned Grok client's structured payload: only its own 401 status marks a rejected login.
	grokStatus := func(status int) []byte {
		return []byte(fmt.Sprintf(`{"error":{"code":-32603,"message":"Internal error","data":{"message":"Auth recovery succeeded but 4 authenticated inference requests were still rejected (401); giving up after 3 retries.","http_status":%d}}}`, status))
	}
	if !authenticationError(grokStatus(401)) {
		t.Fatal("the Grok client's 401 status was not recognized as an authentication failure")
	}
	for _, status := range []int{402, 403, 500} {
		if authenticationError(grokStatus(status)) {
			t.Fatalf("a %d status with 401 only in its prose was classified as an authentication failure", status)
		}
	}
	if authenticationError([]byte(`{"result":{"message":"authentication_failed"}}`)) {
		t.Fatal("successful result text was classified as an authentication error")
	}
	if authenticationError([]byte(`{"error":{"message":"Failed to authenticate to a third-party tool"}}`)) {
		t.Fatal("unstructured tool authentication prose was classified as a provider credential failure")
	}
}

func TestACPControlAccountSelectorOmitsAccountAbsentFromHost(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	c := New(cfg, "claude", "", "", t.TempDir(), Selection{}, nil, nil, withTestAccounts(testHost(), map[string][]string{"claude": {"personal"}}))

	if got := c.Creds(); !slices.Equal(got, []string{"personal"}) {
		t.Fatalf("account selector credentials = %v, want only runnable personal", got)
	}
	if next, recognized := c.SelectorSelection(CoopAccountID, "personal_backup"); !recognized || next.Account != "" {
		t.Fatalf("known-dead account selection = (%+v, %v), want unchanged Auto", next, recognized)
	}
	encoded, _ := json.Marshal(c.coopOptions())
	if bytes.Contains(encoded, []byte("personal_backup")) {
		t.Fatalf("account selector advertised known-dead credential: %s", encoded)
	}
}

// Auto stays selected after a limit moves a session to another account, so the option names the
// account in use for an editor that marks it in its own list. A picked account needs no such note.
func TestACPControlAutoAccountOptionNamesTheAccountInUse(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	c := New(cfg, "claude", "", "", t.TempDir(), Selection{}, nil, nil,
		withTestAccounts(testHost(), map[string][]string{"claude": {"personal", "personal_backup"}}))
	account := func() map[string]any {
		t.Helper()
		for _, raw := range c.coopOptions() {
			var option map[string]any
			if err := json.Unmarshal(raw, &option); err != nil {
				t.Fatal(err)
			}
			if option["id"] == CoopAccountID {
				return option
			}
		}
		t.Fatal("no account option")
		return nil
	}
	if option := account(); option["_meta"] != nil {
		t.Fatalf("an Auto session that has not started names an account: %v", option["_meta"])
	}
	c.autoAccount = "personal_backup"
	option := account()
	meta, _ := option["_meta"].(map[string]any)
	coop, _ := meta["coop"].(map[string]any)
	if option["currentValue"] != "auto" || coop["account"] != "personal_backup" {
		t.Fatalf("account option = %v, want Auto with personal_backup in use", option)
	}
	c.sel.Account = "personal"
	if option := account(); option["currentValue"] != "personal" || option["_meta"] != nil {
		t.Fatalf("picked account option = %v, want personal and no note", option)
	}
}

// A Grok session whose login the service rejects gets the same credential policy as any provider's
// authentication failure: Auto moves to the next signed-in account and resends, and a pinned
// account is told how to sign in again instead of seeing the client's raw payload.
func TestACPControlGrokRejectedLoginFollowsTheCredentialPolicy(t *testing.T) {
	grokControl := func(sel Selection) *Control {
		dir := t.TempDir()
		cfg := &config.Config{ConfigDir: dir}
		c := New(cfg, "grok", "", "", dir, sel, nil, nil, withTestAccounts(testHost(), map[string][]string{"grok": {"personal", "work"}}))
		c.accounts = []string{"personal", "work"}
		return c
	}
	rejected := []byte(`{"jsonrpc":"2.0","id":"p1","error":{"code":-32603,"message":"Internal error","data":{"message":"Auth recovery succeeded but 4 authenticated inference requests were still rejected (401); giving up after 3 retries. Turn ran 8s wall-clock.","http_status":401}}}` + "\n")

	c := grokControl(Selection{})
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hello"}]}}`+"\n"))
	out, restart := c.toEditor(rejected)
	if !restart || bytes.Contains(out, []byte("Auth recovery")) {
		t.Fatalf("Auto did not move off the rejected Grok login, out=%s restart=%v", out, restart)
	}
	if target, _, ok := c.SpawnTarget(); !ok || target.Account() != "work" || !c.resend["S"] {
		t.Fatalf("after the rejected login: target %+v, resend %v; want work and a resend", target, c.resend)
	}

	c = grokControl(Selection{Account: "personal"})
	out, restart = c.toEditor(rejected)
	var shown struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if restart || json.Unmarshal(out, &shown) != nil || shown.Error.Message != "Sign in to grok@personal on the host:\n\n```\ncoop login grok@personal\n```" {
		t.Fatalf("a pinned Grok account was not told how to sign in again, out=%s restart=%v", out, restart)
	}
}

func TestACPControlAuthenticationGivesPresetLoginRecovery(t *testing.T) {
	c := presetControl(t)
	if _, _, ok := c.SpawnTarget(); !ok {
		t.Fatal("resolve preset target")
	}
	authError := []byte(`{"jsonrpc":"2.0","id":"req1","error":{"code":-32000,"message":"Authentication required"}}` + "\n")
	out, restart := c.toEditor(authError)
	if restart || !bytes.Contains(out, []byte("coop login claude@personal")) {
		t.Fatalf("preset auth failure should stay exact and name its login, out=%s restart=%v", out, restart)
	}
	if got := c.rot.Active(); got.Model != "claude-fable-5" {
		t.Fatalf("preset auth failure changed the answering rung: %+v", got)
	}
	if c.resend["sess1"] {
		t.Fatal("preset auth failure armed a resend without changing credentials")
	}
}

func TestACPControlAuthenticationAutoSkipsRateLimitedFallback(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal", "work", "backup"}
	c.autoAccount = "personal"
	c.limited[accountLimitKey("claude", "work")] = time.Now().Add(time.Hour)
	authError := []byte(`{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"Authentication required"}}` + "\n")
	out, restart := c.toEditor(authError)
	if !restart || !bytes.Contains(out, []byte("co:op switched this session to claude@backup")) {
		t.Fatalf("automatic auth fallback should skip cooling work: out=%s restart=%v", out, restart)
	}
	if c.autoAccount != "backup" {
		t.Fatalf("automatic account = %q, want backup", c.autoAccount)
	}
}

// TestACPControlWaitsForReset: with no free account, coop points at the nearest reset, tells the editor
// it's waiting, flags the resend, and keeps the account marked limited so the factory blocks.
func TestACPControlWaitsForReset(t *testing.T) {
	c := newTestControl(t)
	c.accounts = []string{"personal"} // single account → nowhere to rotate
	c.sel = Selection{Account: "personal"}
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"S"}}`+"\n"))

	epoch := time.Now().Add(time.Hour).Unix()
	limitErr := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":"p1","error":{"message":"Claude AI usage limit reached|%d"}}`, epoch) + "\n")
	out, restart := c.toEditor(limitErr)
	if !restart {
		t.Fatal("must restart to wait on the reset")
	}
	if !strings.Contains(string(out), `Waiting for account \"personal\" on Claude Code to reset its usage limit at `) {
		t.Errorf("editor should get the waiting status, got: %s", out)
	}
	if !strings.Contains(string(out), "config_option_update") {
		t.Errorf("editor should also get a dropdown update for the account being waited on, got: %s", out)
	}
	if sel := c.selection(); sel.Account != "personal" {
		t.Errorf("selection should stay on personal to wait, got %+v", sel)
	}
	if !c.resend["S"] {
		t.Error("session must be flagged for resend after the wait")
	}
	if _, ok := c.limited[accountLimitKey("claude", "personal")]; !ok {
		t.Error("personal must be marked limited so the factory waits")
	}
}

// presetControl is a control on a preset session with a pre-built 2-rung ladder (fable→opus), bypassing
// the disk load (presetRotation reuses c.rot when rotFor matches the selection). A prompt is
// in-flight so a rotation can transparently re-send it.
func presetControl(t *testing.T) *Control {
	t.Helper()
	c := newTestControl(t)
	c.sel = Selection{Preset: "frontier"}
	c.rotFor = c.sel
	c.rot = ladder.NewRotation([]agents.Target{
		{Provider: "claude", Model: "claude-fable-5", Accounts: []string{"personal"}},
		{Provider: "claude", Model: "claude-opus-4-8", Accounts: []string{"personal"}},
	})
	// Drive a real session/prompt so promptSession (keyed by the raw id) + lastPrompt are captured the
	// way the wire does — the error below correlates back to it for the transparent re-send.
	prompt := []byte(`{"jsonrpc":"2.0","id":"req1","method":"session/prompt","params":{"sessionId":"sess1","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	fromEditorPrompt(c, prompt)
	return c
}

// TestACPControlPresetLadderFailover: a preset session rotates its MODEL ladder on a rate limit
// (fable→opus) — the step a persistent ACP session can't take via the loop. The rung is advanced, the
// prompt flagged for a transparent re-send, and the raw error is swallowed (the Preset selector stays
// active; the model catches up via the replay). This is the reported "per-model rate limits
// not handled" bug — before the fix maybeRotate returned early for any preset.
func TestACPControlPresetLadderFailover(t *testing.T) {
	c := presetControl(t)
	// The Fable limit error, tagged structurally (errorKind) like the real adapter.
	errLine := []byte(`{"jsonrpc":"2.0","id":"req1","error":{"code":-32603,"message":"You've reached your Fable 5 limit.","data":{"errorKind":"rate_limit"}}}` + "\n")
	out, restart := c.toEditor(errLine)

	if !restart {
		t.Fatal("a preset rate limit should trigger a restart (rotate + resend)")
	}
	if got := c.rot.Active(); got.Model != "claude-opus-4-8" {
		t.Errorf("rung after the fable limit = %q, want claude-opus-4-8@personal", got)
	}
	if !c.resend["sess1"] {
		t.Error("the prompt must be flagged for a transparent re-send")
	}
	s := string(out)
	if strings.Contains(s, `"error"`) {
		t.Errorf("the raw rate-limit error must not reach the editor:\n%s", s)
	}
	if !strings.Contains(s, "config_option_update") || !strings.Contains(s, `"currentValue":"frontier"`) {
		t.Errorf("expected a config_option_update keeping the Preset dropdown on the preset:\n%s", s)
	}
	c.presets = []string{"frontier"}
	if got := string(c.coopOptions()[0]); !strings.Contains(got, `"name":"frontier · Claude Code · claude-opus-4-8"`) ||
		!strings.Contains(got, `"description":"Active target: claude:claude-opus-4-8@personal"`) {
		t.Errorf("preset selector does not expose the effective rung:\n%s", got)
	}
}

// TestACPControlPresetLadderAllLimited: when every rung is already limited, coop points at the
// soonest-resetting rung and returns a waiting status (the factory blocks before respawning) rather
// than forwarding the error — same shape as the credential all-limited path.
func TestACPControlPresetLadderAllLimited(t *testing.T) {
	c := presetControl(t)
	// opus already cooling
	c.rot.SetLimits(map[string]time.Time{c.rot.Members()[1]: time.Now().Add(30 * time.Minute)})
	errLine := []byte(`{"jsonrpc":"2.0","id":"req1","error":{"message":"reached your Fable 5 limit","data":{"errorKind":"rate_limit"}}}` + "\n")
	out, restart := c.toEditor(errLine)

	if !restart {
		t.Fatal("all rungs limited should still restart (wait + resend)")
	}
	if !c.resend["sess1"] {
		t.Error("the prompt must be flagged for a re-send after the wait")
	}
	s := string(out)
	if strings.Contains(s, `"error"`) {
		t.Errorf("the raw error must not reach the editor when waiting:\n%s", s)
	}
	if !strings.Contains(s, "config_option_update") {
		t.Errorf("expected a config_option_update + wait status:\n%s", s)
	}
}

// TestACPControlPresetSuppressesLimitChunk: the adapter streams the "You've reached your Fable 5
// limit" notice, then a usage_update, THEN the error. The notice must stay buffered across the
// usage_update and be dropped on the rotate — never reaching the editor. The reported regression was
// the usage_update flushing the held notice before the error arrived.
func TestACPControlPresetSuppressesLimitChunk(t *testing.T) {
	c := presetControl(t)
	notice := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"You've reached your Fable 5 limit. Run /usage-credits to continue or switch models with /model."},"messageId":"m1"}}}` + "\n")
	usage := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess1","update":{"sessionUpdate":"usage_update","used":0,"size":200000}}}` + "\n")
	errLine := []byte(`{"jsonrpc":"2.0","id":"req1","error":{"code":-32603,"message":"You've reached your Fable 5 limit.","data":{"errorKind":"rate_limit"}}}` + "\n")

	if out, _ := c.toEditor(notice); out != nil {
		t.Fatalf("the limit notice chunk must be held, not forwarded, got:\n%s", out)
	}
	// A usage_update between the notice and the error must NOT flush the held notice (the bug).
	if out, _ := c.toEditor(usage); strings.Contains(string(out), "reached your Fable 5 limit") {
		t.Errorf("usage_update flushed the held notice — it must stay buffered:\n%s", out)
	}
	// The error rotates and drops the held notice; it never reaches the editor.
	out, restart := c.toEditor(errLine)
	if !restart {
		t.Fatal("the rate-limit error should rotate")
	}
	if strings.Contains(string(out), "reached your Fable 5 limit") {
		t.Errorf("the limit notice leaked on the rotate:\n%s", out)
	}
	if got := c.takeHeld("sess1"); got != nil {
		t.Errorf("the held notice should have been dropped by the rotation, got:\n%s", got)
	}
}

// TestFormatWait: MM:SS under an hour, Hh MMm at/over an hour, clamped at zero.
func TestFormatWait(t *testing.T) {
	cases := map[time.Duration]string{
		90 * time.Second:                      "01:30",
		30 * time.Second:                      "00:30",
		time.Hour + time.Minute + time.Second: "1h01m",
		2*time.Hour + 5*time.Minute:           "2h05m",
		-5 * time.Second:                      "00:00",
	}
	for d, want := range cases {
		if got := formatWait(d); got != want {
			t.Errorf("formatWait(%s) = %q, want %q", d, got, want)
		}
	}
}

// TestWaitForReset: no-op when unlimited, blocks until a near reset, aborts on ctx cancel.
func TestWaitForReset(t *testing.T) {
	c := newTestControl(t)

	start := time.Now()
	c.WaitForReset(context.Background(), "claude", "personal")
	if time.Since(start) > 100*time.Millisecond {
		t.Error("waitForReset must be a no-op for an unlimited credential")
	}

	c.limited[accountLimitKey("claude", "personal")] = time.Now().Add(60 * time.Millisecond)
	start = time.Now()
	c.WaitForReset(context.Background(), "claude", "personal")
	if d := time.Since(start); d < 40*time.Millisecond {
		t.Errorf("waitForReset returned too early (%s) — it must wait for the reset", d)
	}

	c.limited[accountLimitKey("claude", "personal")] = time.Now().Add(10 * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	c.WaitForReset(ctx, "claude", "personal")
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Errorf("waitForReset must abort on ctx cancel, took %s", d)
	}
}

// presetControlFor is presetControl for an arbitrary lead agent — the structural-limit
// tests build one per provider, because each session classifies by ITS adapter's signals.
func presetControlFor(t *testing.T, lead string) *Control {
	t.Helper()
	dir := t.TempDir()
	c := New(&config.Config{ConfigDir: dir}, lead, "m", "", dir, Selection{}, []string{"frontier"}, nil, testHost())
	c.sel = Selection{Preset: "frontier"}
	c.rotFor = c.sel
	c.rot = ladder.NewRotation([]agents.Target{
		{Provider: lead, Model: "m1", Accounts: []string{"personal"}},
		{Provider: lead, Model: "m2", Accounts: []string{"personal"}},
	})
	prompt := []byte(`{"jsonrpc":"2.0","id":"req1","method":"session/prompt","params":{"sessionId":"sess1","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	fromEditorPrompt(c, prompt)
	return c
}

// TestACPControlStructuralLimits verifies exact structured provider signals, not just prose, drive
// rate-limit rotation — and that each session matches only ITS OWN adapter's signals (the seam:
// acpcontrol carries no provider constants; Agent.ACPRateLimitSignals owns them).
func TestACPControlStructuralLimits(t *testing.T) {
	cases := []struct {
		name    string
		lead    string
		error   string
		restart bool
	}{
		{
			"codex top-level usageLimitExceeded",
			"codex",
			`{"code":-32603,"message":"provider declined the request","codexErrorInfo":"usageLimitExceeded"}`,
			true,
		},
		{
			"codex nested usageLimitExceeded",
			"codex",
			`{"code":-32603,"message":"provider declined the request","data":{"codexErrorInfo":"usageLimitExceeded"}}`,
			true,
		},
		{
			"antigravity resource exhausted",
			"antigravity",
			`{"code":-32603,"message":"provider declined the request","data":{"code":"RESOURCE_EXHAUSTED"}}`,
			true,
		},
		{
			"claude errorKind rate_limit",
			"claude",
			`{"code":-32603,"message":"provider declined the request","data":{"errorKind":"rate_limit"}}`,
			true,
		},
		{
			"grok rate limited",
			"grok",
			`{"code":-32003,"message":"Rate limited","data":"API error (status 429 Too Many Requests): rate_limit_exceeded: Too many requests."}`,
			true,
		},
		{
			"grok out of credits",
			"grok",
			`{"code":-32603,"message":"Internal error","data":{"message":"API error (status 402 Payment Required): insufficient_credits: You have run out of credits.","http_status":402}}`,
			true,
		},
		{
			"grok authentication failure",
			"grok",
			`{"code":-32603,"message":"Internal error","data":{"message":"Auth recovery succeeded but 4 authenticated inference requests were still rejected (401); giving up after 3 retries.","http_status":401}}`,
			false,
		},
		{
			"grok status is foreign on a codex session",
			"codex",
			`{"code":-32603,"message":"Internal error","data":{"message":"provider declined the request","http_status":402}}`,
			false,
		},
		{
			"codexErrorInfo field with non-limit value",
			"codex",
			`{"code":-32603,"message":"provider declined the request","codexErrorInfo":"internalServerError"}`,
			false,
		},
		{
			// Ownership: another provider's marker on a claude-led session is foreign — the
			// claude adapter never emits it, so it must not drive a rotation.
			"codex marker is foreign on a claude session",
			"claude",
			`{"code":-32603,"message":"provider declined the request","codexErrorInfo":"usageLimitExceeded"}`,
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := presetControlFor(t, tc.lead)
			line := []byte(`{"jsonrpc":"2.0","id":"req1","error":` + tc.error + `}` + "\n")
			_, restart := c.toEditor(line)
			if restart != tc.restart {
				t.Fatalf("restart = %v, want %v", restart, tc.restart)
			}
		})
	}
}

func TestACPControlOutputLimitDoesNotRotateOrHold(t *testing.T) {
	c := presetControl(t)
	errLine := []byte(`{"jsonrpc":"2.0","id":"req1","error":{"message":"Output Limit Reached: maximum output length"}}` + "\n")
	out, restart := c.toEditor(errLine)
	if restart {
		t.Fatal("an ACP output limit is not a rate limit and must not rotate")
	}
	if !strings.Contains(string(out), "Output Limit Reached") {
		t.Fatalf("output-limit error should pass through, got: %s", out)
	}

	c = presetControl(t)
	chunk := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Output Limit Reached: maximum output length"}}}}` + "\n")
	out, restart = c.toEditor(chunk)
	if restart {
		t.Fatal("an ACP output-limit chunk is not a rate limit and must not rotate")
	}
	if !strings.Contains(string(out), "Output Limit Reached") {
		t.Fatalf("output-limit chunk should pass through immediately, got: %s", out)
	}
	if got := c.takeHeld("sess1"); got != nil {
		t.Fatalf("output-limit chunk must not be held as a rate-limit notice, got: %s", got)
	}
}

// TestACPFailoverGiveUpCap: the transparent failover must not respawn/wait forever. A free
// rung rotates (and resets the chain); once every rung is limited, each wait counts, and
// past maxACPLimitWaits the REAL limit error is forwarded to the editor instead of another
// silent wait — the ACP analog of the loop's maxLimitWaits.
func TestACPFailoverGiveUpCap(t *testing.T) {
	c := presetControl(t)
	prompt := []byte(`{"jsonrpc":"2.0","id":"req1","method":"session/prompt","params":{"sessionId":"sess1","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	errLine := []byte(`{"jsonrpc":"2.0","id":"req1","error":{"code":-32603,"message":"reached your limit","data":{"errorKind":"rate_limit"}}}` + "\n")

	// First limit: the second rung is free — a rotation, not a wait.
	if _, restart := c.toEditor(errLine); !restart {
		t.Fatal("first limit should rotate to the free rung")
	}
	// All rungs limited now: exactly maxACPLimitWaits silent waits are allowed…
	for i := 1; i <= maxACPLimitWaits; i++ {
		fromEditorPrompt(c, prompt)
		if _, restart := c.toEditor(errLine); !restart {
			t.Fatalf("wait %d/%d should still be a silent wait", i, maxACPLimitWaits)
		}
	}
	// …then the chain is over: the raw error reaches the editor (no restart).
	fromEditorPrompt(c, prompt)
	out, restart := c.toEditor(errLine)
	if restart {
		t.Fatalf("wait %d should give up, not restart again", maxACPLimitWaits+1)
	}
	if !strings.Contains(string(out), "reached your limit") {
		t.Fatalf("the real limit error should be forwarded, got: %s", out)
	}
	// The give-up cleared the chain — the next limit starts a fresh cycle (a wait again).
	fromEditorPrompt(c, prompt)
	if _, restart := c.toEditor(errLine); !restart {
		t.Fatal("after a give-up, a new limit starts a fresh wait chain")
	}
}

// TestACPHeldChunkFlushedOnErrorResponse: an "approaching your limit" advisory chunk is
// held awaiting the turn's outcome; a NON-limit error response is a terminal outcome too —
// the notice must flush ahead of it (and the tracking clear), not orphan in the buffer.
func TestACPHeldChunkFlushedOnErrorResponse(t *testing.T) {
	c := newTestControl(t)
	c.sel = Selection{Account: "personal"}
	prompt := []byte(`{"jsonrpc":"2.0","id":"req1","method":"session/prompt","params":{"sessionId":"sess1","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	fromEditorPrompt(c, prompt)

	warn := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"you are approaching your rate limit"}}}}` + "\n")
	if out, restart := c.toEditor(warn); out != nil || restart {
		t.Fatalf("the limit advisory should be held, got out=%s restart=%v", out, restart)
	}

	errResp := []byte(`{"jsonrpc":"2.0","id":"req1","error":{"code":-1,"message":"tool exploded"}}` + "\n")
	out, restart := c.toEditor(errResp)
	if restart {
		t.Fatal("a non-limit error must not rotate")
	}
	warnIdx := strings.Index(string(out), "approaching your rate limit")
	errIdx := strings.Index(string(out), "tool exploded")
	if warnIdx == -1 || errIdx == -1 || warnIdx > errIdx {
		t.Fatalf("held advisory should flush ahead of the terminal error, got: %s", out)
	}
	if held := c.takeHeld("sess1"); held != nil {
		t.Fatalf("the buffer must be cleared after the flush, still holds: %s", held)
	}
}

// sleepUntilReset shares the wall-clock-remaining logic with the loop's sleepForLimit, so it too is
// suspend-robust and honors ctx cancellation. A canceled ctx must end the wait promptly rather than
// sit on a long monotonic timer.
func TestSleepUntilReset(t *testing.T) {
	c := newTestControl(t)
	// A reset already in the past is a no-op.
	start := time.Now()
	c.sleepUntilReset(context.Background(), time.Now().Add(-time.Hour), "past")
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Errorf("past reset slept %s, want ~0", el)
	}

	// A canceled ctx bails out of a long wait promptly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	c.sleepUntilReset(ctx, time.Now().Add(time.Hour), "cred")
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("canceled wait took %s, want prompt return", el)
	}
}

// TestACPControlOpportunisticModelCache: a normal ACP session/new refreshes `coop models`
// for free — the claude configOptions `model` select is handed to WriteModelsCache as coop
// rewrites the toolbar. The real on-disk cache format is cli-owned (internal/cli/modelscache.go)
// and unreachable from this package's tests (RISK 2 in spec.md), so this asserts on what the
// control asked to be cached instead of round-tripping through a real file.
func TestACPControlOpportunisticModelCache(t *testing.T) {
	captured := map[string][]agents.Model{}
	c := newTestControlWithHost(t, withTestAccounts(testHostCapturingModels(captured), map[string][]string{"claude": {"personal", "work"}}))
	in := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","configOptions":[` +
		`{"id":"model","type":"select","currentValue":"default","options":[{"value":"opus[1m]","name":"Opus"},{"value":"sonnet","name":"Sonnet"}]}]}}` + "\n"
	toEd(c, []byte(in))
	got := captured["claude"]
	if len(got) != 2 || got[0].ID != "opus[1m]" || got[1].ID != "sonnet" {
		t.Fatalf("claude session/new should cache the model option ids, got %v", got)
	}
}

func TestACPControlOpportunisticCatalogIsProtocolGeneric(t *testing.T) {
	for _, provider := range agents.Names() {
		for _, shape := range []string{"options", "models"} {
			t.Run(provider+"/"+shape, func(t *testing.T) {
				captured := map[string][]agents.Model{}
				cfg := &config.Config{ConfigDir: t.TempDir()}
				c := New(cfg, provider, "", "", t.TempDir(), Selection{}, nil, nil, testHostCapturingModels(captured))
				raw := `{"sessionId":"s1","configOptions":[{"id":"model","type":"select","options":[{"value":"first","name":"First"},{"value":12},{"value":"second","name":"Second"}]}]}`
				if shape == "models" {
					raw = `{"sessionId":"s1","models":{"availableModels":[{"modelId":"first","name":"First"},{"modelId":"second","name":"Second"}]}}`
				}
				toEd(c, []byte(`{"jsonrpc":"2.0","id":1,"result":`+raw+"}\n"))
				got := captured[provider]
				if len(got) != 2 || got[0].ID != "first" || got[1].ID != "second" {
					t.Fatalf("cached = %v", got)
				}
			})
		}
	}
}

// TestACPControlOpportunisticModelsFieldCache: the same free refresh for a `models` field (Grok's:
// no native model option, coop synthesizes the dropdown) reaches WriteModelsCache. See
// TestACPControlOpportunisticModelCache for why this asserts on the captured call, not a file.
func TestACPControlOpportunisticModelsFieldCache(t *testing.T) {
	captured := map[string][]agents.Model{}
	c := newGrokControlWithHost(t, "", testHostCapturingModels(captured))
	toEd(c, []byte(grokSessionNew))
	got := captured["grok"]
	if len(got) != 2 || got[0].ID != "grok-4.5" || got[1].ID != "grok-4.6" {
		t.Fatalf("grok session/new should cache the availableModels ids, got %v", got)
	}
}

// spawnTarget resolves each selection kind to ONE full target and re-derives the per-lead
// state on a provider change — the cross-provider switch's foundation.
func TestACPSpawnTarget(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"work"}})

	// A credential selection: current lead + coop's model + the picked account.
	c.sel = Selection{Account: "work"}
	tt, ps, ok := c.SpawnTarget()
	if !ok || ps != "" || tt.String() != "claude:opus[1m]@work" {
		t.Fatalf("cred selection = (%q, %q, %v), want claude:opus[1m]@work", tt, ps, ok)
	}
	if c.lead != "claude" {
		t.Fatalf("cred selection must not retarget the lead, got %q", c.lead)
	}

	// A provider selection: that provider bare (default model + account), and the control
	// retargets — creds/accounts belong to the new lead, the old model pick dies.
	c.sel = Selection{Provider: "codex"}
	tt, ps, ok = c.SpawnTarget()
	if !ok || ps != "" || tt.String() != "codex@work" {
		t.Fatalf("agent selection = (%q, %q, %v), want codex@work", tt, ps, ok)
	}
	if c.lead != "codex" || c.model != "" || c.leadUsesSetModel {
		t.Errorf("retarget: lead=%q model=%q setModel=%v, want codex/\"\"/false", c.lead, c.model, c.leadUsesSetModel)
	}
	if len(c.accounts) != 1 || c.accounts[0] != "work" {
		t.Errorf("retarget accounts = %v, want codex's signed-in [work]", c.accounts)
	}
}

func TestACPSpawnTargetResolvesAutoAfterProviderRetarget(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir}
	c := New(cfg, "claude", "", "", dir, Selection{}, nil, nil, withTestAccounts(testHost(), map[string][]string{"claude": {"work"}, "codex": {"default"}}))

	first, _, ok := c.SpawnTarget()
	if !ok || first.String() != "claude@work" {
		t.Fatalf("initial automatic target = (%q, %v), want claude@work", first, ok)
	}
	c.sel = Selection{Provider: "codex"}
	next, _, ok := c.SpawnTarget()
	if !ok || next.String() != "codex@default" {
		t.Fatalf("retargeted automatic target = (%q, %v), want codex@default", next, ok)
	}
	if c.autoAccount != "default" || !slices.Equal(c.accounts, []string{"default"}) {
		t.Fatalf("retargeted automatic state = account %q, accounts %v", c.autoAccount, c.accounts)
	}
}

func TestACPSpawnTargetAutoUsesHostRunnableAccount(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir}
	c := New(cfg, "claude", "", "", dir, Selection{}, nil, nil, withTestAccounts(testHost(), map[string][]string{"claude": {"work"}}))

	target, _, ok := c.SpawnTarget()
	if !ok || target.String() != "claude@work" || c.autoAccount != "work" {
		t.Fatalf("automatic target = (%q, %v), state=%q; want signed claude@work", target, ok, c.autoAccount)
	}
}

func TestACPSpawnTargetPreservesExplicitEffort(t *testing.T) {
	dir := t.TempDir()
	c := New(
		&config.Config{ConfigDir: dir},
		"codex", "gpt-5.6-sol", "xhigh", dir,
		Selection{Provider: "codex"}, nil, nil, testHost(),
	)
	target, presetName, ok := c.SpawnTarget()
	if !ok || presetName != "" || target.Provider != "codex" || target.Model != "gpt-5.6-sol" || target.Effort != "xhigh" {
		t.Fatalf("explicit direct target = (%+v, %q, %v), want codex:gpt-5.6-sol/xhigh", target, presetName, ok)
	}
}

func TestACPCodexSpeedFollowsAcceptedSwitches(t *testing.T) {
	dir := t.TempDir()
	c := New(&config.Config{ConfigDir: dir}, "codex", "gpt-6.2-sol", "high", dir, Selection{Provider: "codex"}, nil, nil, testHost())
	request := func(id int, key, value string) {
		c.ObserveNativeTargetRequest(fmt.Appendf(nil, `{"id":%d,"method":"session/set_config_option","params":{"sessionId":"S","configId":%q,"value":%q}}`, id, key, value))
	}
	check := func(want string) {
		t.Helper()
		settings := string(bytes.Join(c.sessionReady("S"), nil))
		for _, value := range []string{"fast", "ultrafast"} {
			if strings.Contains(settings, `"configId":"fast-mode","sessionId":"S","value":"`+value+`"`) != (want == value) {
				t.Fatalf("wanted only %q enabled after reload, got %s", want, settings)
			}
		}
	}
	request(1, "fast-mode", "fast")
	request(2, "fast-mode", "ultrafast")
	c.ObserveNativeTargetResponse([]byte(`{"id":2,"result":{}}`))
	c.ObserveNativeTargetResponse([]byte(`{"id":1,"result":{}}`))
	check("ultrafast")
	request(3, "fast-mode", "fast")
	c.ObserveNativeTargetResponse([]byte(`{"id":3,"error":{"message":"unavailable"}}`))
	check("ultrafast")
	request(4, "fast-mode", "fast")
	c.ObserveNativeTargetResponse([]byte(`{"id":4,"result":{}}`))
	check("fast")
	request(5, "fast-mode", "off")
	c.ObserveNativeTargetResponse([]byte(`{"id":5,"result":{}}`))
	check("")
}

// TestACPLaunchFastModeReachesEveryBox: `coop acp codex+fast` turns fast mode on. Each box's spawn
// target carries +fast (the inner box writes Codex's service tier from it), the session's answer
// and settings show and set the adapter's fast-mode, and only the editor turning it off ends it.
func TestACPLaunchFastModeReachesEveryBox(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir}
	cfg.SetActiveFast("codex", true)
	c := New(cfg, "codex", "gpt-6-luna", "high", dir, Selection{Provider: "codex"}, nil, nil, testHost())
	if target, _, ok := c.SpawnTarget(); !ok || !target.Fast || target.String() != "codex:gpt-6-luna/high+fast" {
		t.Fatalf("spawn target = %q (ok %v), want codex:gpt-6-luna/high+fast", target, ok)
	}
	options := `[{"id":"model","type":"select","currentValue":"gpt-6-luna","options":[{"value":"gpt-6-luna","name":"Luna"}]},` +
		`{"id":"fast-mode","type":"select","currentValue":"off","options":[{"value":"off","name":"Standard"},{"value":"fast","name":"Fast"}]}]`
	answer := string(toEd(c, []byte(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"S","configOptions":`+options+`}}`+"\n")))
	if !strings.Contains(answer, `"currentValue":"fast","id":"fast-mode"`) {
		t.Errorf("session/new answer does not show fast mode on:\n%s", answer)
	}
	if joined := string(bytes.Join(c.sessionReady("S"), nil)); !strings.Contains(joined, `"configId":"fast-mode","sessionId":"S","value":"fast"`) {
		t.Errorf("session settings do not turn fast mode on:\n%s", joined)
	}
	off := []byte(`{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":"S","configId":"fast-mode","value":"off"}}` + "\n")
	if handled, _, _, _ := c.fromEditor(off); handled {
		t.Fatal("the editor's fast-mode setting must reach the adapter")
	}
	toEd(c, []byte(`{"jsonrpc":"2.0","id":3,"result":{"configOptions":[]}}`+"\n"))
	if target, _, _ := c.SpawnTarget(); target.Fast {
		t.Errorf("after the editor turned fast mode off, the next box still asks for it: %q", target)
	}
	if joined := string(bytes.Join(c.sessionReady("S"), nil)); strings.Contains(joined, "fast-mode") {
		t.Errorf("a recreated session turns fast mode back on:\n%s", joined)
	}
	// A provider the launch target did not name starts at its own speed.
	plain := New(&config.Config{ConfigDir: dir}, "codex", "", "", dir, Selection{Provider: "codex"}, nil, nil, testHost())
	if target, _, _ := plain.SpawnTarget(); target.Fast {
		t.Errorf("a launch without +fast spawns %q", target)
	}
}

// A preset selection spawns the ACTIVE rung as the full target — a cross-provider rung swaps
// the lead. The rotation is pre-built (bypassing disk) exactly like presetControl does.
func TestACPSpawnTargetCrossProviderRung(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestAccounts(c.host, map[string][]string{"antigravity": {"personal"}})
	c.sel = Selection{Preset: "frontier"}
	c.rotFor = c.sel
	c.rot = ladder.NewRotation([]agents.Target{
		{Provider: "claude", Model: "claude-fable-5", Accounts: []string{"personal"}},
		{Provider: "antigravity", Model: "gemini-3.1-pro", Accounts: []string{"personal"}},
	})
	c.rot.Focus(c.rot.Members()[1]) // the ladder rotated onto the antigravity rung

	tt, ps, ok := c.SpawnTarget()
	if !ok || ps != "frontier" || tt.String() != "antigravity:gemini-3.1-pro@personal" {
		t.Fatalf("cross-provider rung = (%q, %q, %v), want antigravity:gemini-3.1-pro@personal + preset frontier", tt, ps, ok)
	}
	if c.lead != "antigravity" || !slices.Equal(c.accounts, []string{"personal"}) {
		t.Errorf("retarget onto the rung's provider: lead=%q accounts=%v", c.lead, c.accounts)
	}
}

// The selected preset's dropdown help summarizes its subagents — each role's name, target, and
// routing hints — under the active lead target, so the whole recipe (not just the lead) is
// visible without opening the YAML. Roles load from the real file; the rotation is pre-built
// (like presetControl) so an active target resolves without signed-in creds.
func TestACPPresetHelpSummarizesRoles(t *testing.T) {
	c := newTestControl(t)
	writeACPTestPreset(t, c.repo, "frontier", `lead: {agent: claude:claude-fable-5@personal}
roles:
  thinker: {mode: consult, agent: codex:gpt-5.6-terra/xhigh, when: [architecture, debugging]}
  critic: {mode: consult, agent: grok:grok-4.5/high, when: [plan-review, tradeoffs]}
  fast: {mode: delegate, agent: codex:gpt-5.6-luna/xhigh, commit: never, concurrent: never}
`)
	c.sel = Selection{Preset: "frontier"}
	c.rotFor = c.sel
	c.rot = ladder.NewRotation([]agents.Target{{Provider: "claude", Model: "claude-fable-5", Accounts: []string{"personal"}}})

	got := string(c.coopOptions()[0])
	for _, want := range []string{
		"Active target: claude:claude-fable-5@personal",
		"Subagents:",
		`thinker (read-only) — codex:gpt-5.6-terra/xhigh — for architecture, debugging`,
		`critic (read-only) — grok:grok-4.5/high — for plan-review, tradeoffs`,
		`fast (writes) — codex:gpt-5.6-luna/xhigh`, // delegate + no `when:` → no "for" clause
	} {
		if !strings.Contains(got, want) {
			t.Errorf("preset help missing %q:\n%s", want, got)
		}
	}
	// A role with no routing hints must not sprout a dangling "— for".
	if strings.Contains(got, `codex:gpt-5.6-luna/xhigh — for`) {
		t.Errorf("a hint-less role rendered a dangling for-clause:\n%s", got)
	}
}

// An UNSELECTED preset still previews its recipe on hover: the dropdown option leads with the
// declared lead ladder ("Lead: …") and lists the roster, so you can read what a preset does
// before switching to it — without a live "Active target:" (that's only the running rung).
func TestACPPresetHelpPreviewsUnselectedPreset(t *testing.T) {
	c := newTestControl(t)
	writeACPTestPreset(t, c.repo, "frontier", `lead:
  agent: [claude:claude-fable-5/xhigh, codex:gpt-5.6-sol/xhigh]
roles:
  thinker: {mode: consult, agent: codex:gpt-5.6-terra/xhigh, when: [architecture, debugging]}
  fast: {mode: delegate, agent: codex:gpt-5.6-luna/xhigh}
`)
	// newTestControl leaves sel empty (no preset selected), so "frontier" is an unselected option.

	got := string(c.coopOptions()[0])
	for _, want := range []string{
		`Lead: claude:claude-fable-5/xhigh → codex:gpt-5.6-sol/xhigh`,
		"Subagents:",
		`thinker (read-only) — codex:gpt-5.6-terra/xhigh — for architecture, debugging`,
		`fast (writes) — codex:gpt-5.6-luna/xhigh`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("unselected preset preview missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Active target:") {
		t.Errorf("an unselected preset must not claim a live Active target:\n%s", got)
	}
}

func writeACPTestPreset(t *testing.T, repo, name, body string) {
	t.Helper()
	dir := filepath.Join(repo, ".agent", "presets", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func coopCurrentValues(t *testing.T, raw []json.RawMessage) map[string]string {
	t.Helper()
	values := map[string]string{}
	for _, item := range raw {
		var option struct {
			ID           string `json:"id"`
			CurrentValue string `json:"currentValue"`
		}
		if err := json.Unmarshal(item, &option); err != nil {
			t.Fatal(err)
		}
		values[option.ID] = option.CurrentValue
	}
	return values
}

func selectorSet(t *testing.T, c *Control, configID, value string) (bool, bool, []string) {
	t.Helper()
	line := []byte(`{"jsonrpc":"2.0","id":"selector","method":"session/set_config_option","params":{"sessionId":"s","configId":"` + configID + `","value":"` + value + `"}}` + "\n")
	handled, ack, _, restart := c.fromEditor(line)
	ids, _ := configOptionIDs(t, ack)
	return handled, restart, ids
}

func TestACPPlainSelectorSwitches(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"work"}})
	if handled, restart, ids := selectorSet(t, c, CoopProviderID, "codex"); !handled || !restart || !slices.Equal(ids, []string{CoopPresetID, CoopProviderID, CoopAccountID}) {
		t.Fatalf("plain provider switch = handled %v restart %v options %v", handled, restart, ids)
	}
	if got := c.selection(); got != (Selection{Provider: "codex"}) {
		t.Fatalf("plain provider selection = %+v, want codex", got)
	}

	c = newTestControl(t)
	if handled, restart, ids := selectorSet(t, c, CoopAccountID, "work"); !handled || !restart || !slices.Equal(ids, []string{CoopPresetID, CoopAccountID}) {
		t.Fatalf("plain account switch = handled %v restart %v options %v", handled, restart, ids)
	}
	if got := c.selection(); got != (Selection{Account: "work"}) {
		t.Fatalf("plain account selection = %+v, want work", got)
	}
}

func TestACPEnteringPresetClearsPlainSelection(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestLadderReplies(t, c.host, testLadderReply{provider: "claude", rungs: []agents.Target{{Provider: "claude", Model: "fable", Accounts: []string{"personal"}}}, targets: []agents.Target{{Provider: "claude", Model: "fable", Accounts: []string{"personal"}}}})
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"work"}})
	writeACPTestPreset(t, c.repo, "frontier", "lead: {agent: claude:fable@personal}\n")
	c.sel = Selection{Provider: "codex", Account: "work"}

	handled, restart, ids := selectorSet(t, c, CoopPresetID, "frontier")
	if !handled || !restart || !slices.Equal(ids, []string{CoopPresetID}) {
		t.Fatalf("entering preset = handled %v restart %v options %v", handled, restart, ids)
	}
	if got := c.selection(); got != (Selection{Preset: "frontier"}) {
		t.Fatalf("preset selection = %+v, want preset-only", got)
	}
}

func TestACPZedProviderThenPresetUsesPresetLadder(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestLadderReplies(t, c.host, testLadderReply{provider: "claude", rungs: []agents.Target{{Provider: "claude", Model: "fable", Accounts: []string{"personal"}}, {Provider: "codex", Model: "gpt-5.5", Accounts: []string{"work"}}}, targets: []agents.Target{{Provider: "claude", Model: "fable", Accounts: []string{"personal"}}, {Provider: "codex", Model: "gpt-5.5", Accounts: []string{"work"}}}})
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"work"}})
	writeACPTestPreset(t, c.repo, "frontier", "lead:\n  agent: [claude:fable@personal, codex:gpt-5.5@work]\n")

	if handled, restart, _ := selectorSet(t, c, CoopProviderID, "codex"); !handled || !restart {
		t.Fatalf("Zed provider replay = handled %v restart %v", handled, restart)
	}
	if got := c.selection(); got != (Selection{Provider: "codex"}) {
		t.Fatalf("after provider replay selection = %+v", got)
	}
	if handled, restart, ids := selectorSet(t, c, CoopPresetID, "frontier"); !handled || !restart || !slices.Equal(ids, []string{CoopPresetID}) {
		t.Fatalf("Zed preset replay = handled %v restart %v options %v", handled, restart, ids)
	}
	if got := c.selection(); got != (Selection{Preset: "frontier"}) {
		t.Fatalf("after preset replay selection = %+v, want preset-only", got)
	}
	if rot := c.presetRotation(); rot == nil {
		t.Fatal("frontier must have a preset rotation")
	}
	target, presetName, ok := c.SpawnTarget()
	if !ok || presetName != "frontier" || target.String() != "claude:fable@personal" {
		t.Fatalf("frontier first spawn = (%q, %q, %v), want claude:fable@personal", target, presetName, ok)
	}
}

func TestACPActivePresetRejectsProviderAndAccount(t *testing.T) {
	c := newTestControl(t)
	c.sel = Selection{Preset: "frontier"}
	for _, tc := range []struct {
		configID string
		value    string
	}{
		{CoopProviderID, "codex"},
		{CoopAccountID, "work"},
	} {
		handled, restart, ids := selectorSet(t, c, tc.configID, tc.value)
		if !handled || restart || !slices.Equal(ids, []string{CoopPresetID}) {
			t.Errorf("active %s set = handled %v restart %v options %v", tc.configID, handled, restart, ids)
		}
		if got := c.selection(); got != (Selection{Preset: "frontier"}) {
			t.Errorf("active %s set changed selection to %+v", tc.configID, got)
		}
	}
}

func TestACPLeavingPresetKeepsEffectiveProvider(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"codex-only"}})
	c.sel = Selection{Preset: "frontier"}
	c.mu.Lock()
	c.retargetLocked("codex")
	c.mu.Unlock()
	handled, restart, ids := selectorSet(t, c, CoopPresetID, "none")
	if !handled || !restart || !slices.Equal(ids, []string{CoopPresetID, CoopProviderID, CoopAccountID}) {
		t.Fatalf("leaving preset = handled %v restart %v options %v", handled, restart, ids)
	}
	if got := c.selection(); got != (Selection{Provider: "codex"}) {
		t.Fatalf("leaving selection = %+v, want provider codex and automatic account", got)
	}
	values := coopCurrentValues(t, c.coopOptions())
	if values[CoopProviderID] != "codex" || values[CoopAccountID] != "auto" {
		t.Fatalf("plain values after leaving preset = %v", values)
	}
	if got := string(c.coopOptions()[2]); !strings.Contains(got, `"value":"codex-only"`) {
		t.Fatalf("plain account options after leaving did not retarget to codex: %s", got)
	}
}

func TestACPLeavingPresetRestoresSameProviderPlainTargetAndControls(t *testing.T) {
	c := newTestControl(t)
	toEd(c, []byte(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s","configOptions":[{"id":"model","type":"select","currentValue":"opus[1m]","options":[{"value":"opus[1m]","name":"Opus"},{"value":"sonnet","name":"Sonnet"}]},{"id":"effort","type":"select","currentValue":"high","options":[{"value":"high","name":"High"},{"value":"xhigh","name":"Extra high"}]}]}}`+"\n"))
	c.plainTargets["claude"] = targetPreference{Model: "sonnet", Effort: "high"}
	c.sel = Selection{Preset: "frontier"}
	c.model = "claude-fable-5"
	c.target = agents.Target{Provider: "claude", Model: "claude-fable-5", Effort: "xhigh"}

	// A same-provider preset replay may omit metadata. It must render only the preset selector without
	// destroying the separately cached native truth needed when the user leaves the preset.
	if got := string(c.rewriteConfigOptions(json.RawMessage(`[]`), nil, "s", true)); strings.Contains(got, `"id":"model"`) {
		t.Fatalf("preset replay exposed native controls: %s", got)
	}
	handled, restart, ids := selectorSet(t, c, CoopPresetID, "none")
	if !handled || !restart || !slices.Contains(ids, "model") || !slices.Contains(ids, "effort") {
		t.Fatalf("leaving same-provider preset = handled %v restart %v controls %v", handled, restart, ids)
	}
	target, presetName, ok := c.SpawnTarget()
	if !ok || presetName != "" || target.Provider != "claude" || target.Model != "sonnet" || target.Effort != "high" {
		t.Fatalf("plain target after preset = (%+v, %q, %v), want claude:sonnet/high", target, presetName, ok)
	}
}

func TestACPReplayNativeCacheIsProviderScopedPerSession(t *testing.T) {
	c := newTestControl(t)
	for _, sid := range []string{"s1", "s2"} {
		toEd(c, []byte(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"`+sid+`","configOptions":[{"id":"model","type":"select","currentValue":"opus[1m]","options":[{"value":"opus[1m]","name":"Opus"}]}]}}`+"\n"))
	}
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"default"}})
	if handled, restart, _ := selectorSet(t, c, CoopProviderID, "codex"); !handled || !restart {
		t.Fatalf("provider switch = handled %v restart %v", handled, restart)
	}
	for _, sid := range []string{"s1", "s2"} {
		got := string(c.rewriteConfigOptions(json.RawMessage(`[]`), nil, sid, true))
		if strings.Contains(got, `"id":"model"`) || strings.Contains(got, "opus[1m]") {
			t.Fatalf("session %s replay resurrected Claude controls on Codex: %s", sid, got)
		}
	}
}

func TestACPSelectionNormalizesMixedState(t *testing.T) {
	dir := t.TempDir()
	mixed := Selection{Provider: "codex", Account: "work", Preset: "frontier"}
	c := New(&config.Config{ConfigDir: dir}, "claude", "opus", "", dir, mixed, []string{"frontier"}, nil, testHost())
	if got := c.selection(); got != (Selection{Preset: "frontier"}) {
		t.Fatalf("constructor normalized selection = %+v", got)
	}

	c2 := New(&config.Config{ConfigDir: dir}, "claude", "opus", "", dir, Selection{}, []string{"frontier"}, nil, testHost())
	c2.Restore(Snapshot{Selection: mixed, Lead: "codex"})
	if got := c2.selection(); got != (Selection{Preset: "frontier"}) {
		t.Fatalf("restored normalized selection = %+v", got)
	}

}

// The controller must begin in the launch's preset state; otherwise the first toolbar says None
// while the inner box has already mounted the preset.
func TestACPInitialPresetSelection(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestLadderReplies(t, c.host, testLadderReply{provider: "claude", rungs: []agents.Target{{Provider: "claude", Model: "fable", Accounts: []string{"work"}}}, targets: []agents.Target{{Provider: "claude", Model: "fable", Accounts: []string{"work"}}}})
	writeACPTestPreset(t, c.repo, "frontier", "lead: {agent: claude:fable@work}\n")
	c.sel = Selection{Preset: "frontier"}
	target, presetName, ok := c.SpawnTarget()
	if !ok || target.String() != "claude:fable@work" || presetName != "frontier" {
		t.Fatalf("initial preset target = (%q, %q, %v)", target, presetName, ok)
	}
	values := coopCurrentValues(t, c.coopOptions())
	if values[CoopPresetID] != "frontier" || len(values) != 1 {
		t.Errorf("initial preset-owned values = %v", values)
	}
}

// The Provider dropdown offers the current lead plus other SIGNED-IN providers (never unsigned
// ones); each plain dropdown changes its own selection field, and a value that could never spawn is
// refused instead of sending the respawn loop chasing it.
func TestACPProviderSelector(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestLadderReplies(t, c.host, testLadderReply{provider: "claude", rungs: []agents.Target{{Provider: "claude", Accounts: []string{"work"}}}, targets: []agents.Target{{Provider: "claude", Accounts: []string{"work"}}}})
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"work"}})
	writeACPTestPreset(t, c.repo, "frontier", `lead: {agent: claude@work}
roles:
  critic: {mode: consult, agent: codex}
`)

	optValues := func(raw json.RawMessage) []string {
		var opt struct {
			ID      string   `json:"id"`
			Options []Option `json:"options"`
		}
		if err := json.Unmarshal(raw, &opt); err != nil {
			t.Fatal(err)
		}
		var vals []string
		for _, o := range opt.Options {
			vals = append(vals, o.Value)
		}
		return vals
	}
	coop := c.coopOptions()
	if len(coop) != 3 {
		t.Fatalf("want preset+provider+account dropdowns, got %d", len(coop))
	}
	// Preset leads: it's the top-level selector (it embeds provider, model, effort, roles).
	if preset := optValues(coop[0]); !slices.Contains(preset, "none") || !slices.Contains(preset, "frontier") {
		t.Errorf("Preset dropdown %v must offer none + the presets", preset)
	}
	provider := optValues(coop[1])
	if !slices.Contains(provider, "claude") || !slices.Contains(provider, "codex") {
		t.Errorf("Provider dropdown %v must offer the lead and the signed-in codex", provider)
	}
	// Values are grammar tokens; the LABELS are the product names.
	if raw := string(coop[1]); !strings.Contains(raw, `"name":"Claude Code"`) || !strings.Contains(raw, `"name":"Codex"`) {
		t.Errorf("Provider dropdown labels must be product names:\n%s", raw)
	}
	if slices.Contains(provider, "antigravity") || slices.Contains(provider, "grok") {
		t.Errorf("Provider dropdown %v must not offer unsigned providers", provider)
	}
	if account := optValues(coop[2]); !slices.Contains(account, "auto") || !slices.Contains(account, "work") {
		t.Errorf("Account dropdown %v must offer auto + the lead's accounts", account)
	}

	set := func(configID, value string) (bool, bool) {
		line := []byte(`{"jsonrpc":"2.0","id":"sx","method":"session/set_config_option","params":{"sessionId":"sess1","configId":"` + configID + `","value":"` + value + `"}}` + "\n")
		handled, _, _, restart := c.fromEditor(line)
		return handled, restart
	}
	// A bogus provider is refused — acked, no restart, selection unchanged.
	if handled, restart := set("coop_provider", "bogus"); !handled || restart || c.sel.Provider == "bogus" {
		t.Errorf("bogus provider: handled=%v restart=%v sel=%+v, want a refused ack", handled, restart, c.sel)
	}
	// A real signed-in provider restarts onto it.
	if _, restart := set("coop_provider", "codex"); !restart || c.sel.Provider != "codex" {
		t.Errorf("provider set: restart=%v sel=%+v, want provider codex", restart, c.sel)
	}
	// SpawnTarget resolved Auto to codex@work, so selecting work pins the running account.
	if _, restart := set("coop_account", "work"); restart || c.sel != (Selection{Provider: "codex", Account: "work"}) {
		t.Errorf("account set: restart=%v sel=%+v, want work pinned without restart", restart, c.sel)
	}
	// Auto clears an explicit account selection; unknown accounts are refused no-ops.
	if _, restart := set("coop_account", "auto"); !restart || c.sel.Account != "" {
		t.Errorf("auto should clear the selection and restart: restart=%v sel=%+v", restart, c.sel)
	}
	if _, restart := set("coop_account", "ghost"); restart || c.sel.Account != "" {
		t.Errorf("unknown account: restart=%v sel=%+v, want a refused ack", restart, c.sel)
	}
	if _, restart := set("coop_account", "work"); restart || c.sel != (Selection{Provider: "codex", Account: "work"}) {
		t.Fatalf("pinning the Auto-resolved work account: restart=%v sel=%+v, want no restart and work pinned", restart, c.sel)
	}
	// Preset on clears plain state; while active Provider and Account replay is a no-op.
	if _, restart := set("coop_preset", "frontier"); !restart || c.sel != (Selection{Preset: "frontier"}) {
		t.Errorf("preset set: restart=%v sel=%+v, want preset-only", restart, c.sel)
	}
	if _, restart := set("coop_provider", "claude"); restart || c.sel != (Selection{Preset: "frontier"}) {
		t.Errorf("active provider replay: restart=%v sel=%+v, want no-op", restart, c.sel)
	}
	if _, restart := set("coop_account", "work"); restart || c.sel != (Selection{Preset: "frontier"}) {
		t.Errorf("active account replay: restart=%v sel=%+v, want no-op", restart, c.sel)
	}
	if _, restart := set("coop_preset", "none"); !restart || c.sel != (Selection{Provider: "claude"}) {
		t.Errorf("preset none: restart=%v sel=%+v, want effective preset lead claude + auto", restart, c.sel)
	}
	// Zed replays a saved Auto at session start. A spawn resolves Auto to the default account, and
	// that is no change: restarting would lose the new session's load.
	_, _, _ = c.SpawnTarget()
	if c.autoAccount != "personal" {
		t.Fatalf("a spawn on Auto resolved %q, want the default account", c.autoAccount)
	}
	if _, restart := set("coop_account", "auto"); restart {
		t.Error("replaying Auto on an Auto session restarted the box")
	}
	// After a recovery rotation moved Auto off the default account, Auto starts over from it.
	_, _, _ = c.SpawnTarget()
	c.mu.Lock()
	c.autoAccount = "work"
	c.mu.Unlock()
	if _, restart := set("coop_account", "auto"); !restart {
		t.Error("Auto after a rotation should restart on the default account")
	}
	// Under a preset an Account write is a refused no-op, even with a plain Auto account left over.
	if _, restart := set("coop_preset", "frontier"); !restart {
		t.Fatal("preset set should restart")
	}
	_, _, _ = c.SpawnTarget()
	c.mu.Lock()
	c.autoAccount = "work"
	rotation := c.rot
	c.mu.Unlock()
	if _, restart := set("coop_account", "auto"); restart || c.sel != (Selection{Preset: "frontier"}) {
		t.Errorf("Auto replay under a preset: restart=%v sel=%+v, want a no-op", restart, c.sel)
	}
	c.mu.Lock()
	kept := rotation != nil && c.rot == rotation
	c.mu.Unlock()
	if !kept {
		t.Error("Auto replay under a preset reset the preset's rotation")
	}
}

func TestACPControlPinResolvedAccount(t *testing.T) {
	const session = "pin-session"
	prompt := []byte(`{"jsonrpc":"2.0","id":"pin-prompt","method":"session/prompt","params":{"sessionId":"` + session + `","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	limitErr := []byte(`{"jsonrpc":"2.0","id":"pin-prompt","error":{"code":-32000,"message":"You've hit your session limit"}}` + "\n")
	cases := []struct {
		name               string
		initialAutoAccount string
		replayValues       []string
		pendingProvider    string
		preset             bool
		value              string
		wantSelection      Selection
		wantCurrentValue   string
		wantAccountOption  bool
		wantSpawnAccount   string
		wantRestart        bool
		wantResend         bool
		checkPinnedLimit   bool
	}{
		{
			name:              "default personal pins without restart",
			value:             "personal",
			wantSelection:     Selection{Account: "personal"},
			wantCurrentValue:  "personal",
			wantAccountOption: true,
			wantSpawnAccount:  "personal",
			checkPinnedLimit:  true,
		},
		{
			name:              "Auto replay then personal pins without restart",
			replayValues:      []string{"auto"},
			value:             "personal",
			wantSelection:     Selection{Account: "personal"},
			wantCurrentValue:  "personal",
			wantAccountOption: true,
			wantSpawnAccount:  "personal",
		},
		{
			name:              "refused replays then personal pins without restart",
			replayValues:      []string{"ghost", ""},
			value:             "personal",
			wantSelection:     Selection{Account: "personal"},
			wantCurrentValue:  "personal",
			wantAccountOption: true,
			wantSpawnAccount:  "personal",
		},
		{
			name:               "rotated Auto on work pins without restart",
			initialAutoAccount: "work",
			value:              "work",
			wantSelection:      Selection{Account: "work"},
			wantCurrentValue:   "work",
			wantAccountOption:  true,
			wantSpawnAccount:   "work",
		},
		{
			name:              "different account restarts and resends",
			value:             "work",
			wantSelection:     Selection{Account: "work"},
			wantCurrentValue:  "work",
			wantAccountOption: true,
			wantSpawnAccount:  "work",
			wantRestart:       true,
			wantResend:        true,
		},
		{
			name:              "another provider still restarts",
			pendingProvider:   "codex",
			value:             "personal",
			wantSelection:     Selection{Provider: "codex", Account: "personal"},
			wantCurrentValue:  "personal",
			wantAccountOption: true,
			wantSpawnAccount:  "personal",
			wantRestart:       true,
			wantResend:        true,
		},
		{
			name:              "Auto replay stays Auto",
			value:             "auto",
			wantSelection:     Selection{},
			wantCurrentValue:  "auto",
			wantAccountOption: true,
			wantSpawnAccount:  "personal",
		},
		{
			name:              "unknown account is refused",
			value:             "ghost",
			wantSelection:     Selection{},
			wantCurrentValue:  "auto",
			wantAccountOption: true,
			wantSpawnAccount:  "personal",
		},
		{
			name:             "preset refuses account write",
			preset:           true,
			value:            "work",
			wantSelection:    Selection{Preset: "frontier"},
			wantCurrentValue: "frontier",
			wantSpawnAccount: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestControl(t)
			c.accounts = []string{"personal", "work"}
			if tc.preset {
				c.sel = Selection{Preset: "frontier"}
			} else if tc.initialAutoAccount != "" {
				// An earlier automatic rotation has already moved this session to work.
				c.mu.Lock()
				c.autoAccount = tc.initialAutoAccount
				c.mu.Unlock()
			}
			before, _, ok := c.SpawnTarget()
			if !ok {
				t.Fatal("initial SpawnTarget was not available")
			}
			if tc.initialAutoAccount != "" && before.Account() != tc.initialAutoAccount {
				t.Fatalf("initial target account = %q, want rotated Auto account %q", before.Account(), tc.initialAutoAccount)
			}
			if handled, _, _, restart := fromEditorPrompt(c, prompt); handled || restart {
				t.Fatalf("prompt fixture was handled or restarted (handled=%v restart=%v)", handled, restart)
			}
			if tc.pendingProvider != "" {
				c.host = withTestAccounts(c.host, map[string][]string{tc.pendingProvider: {"personal"}})
				c.sel.Provider = tc.pendingProvider
			}
			for _, value := range tc.replayValues {
				line := []byte(`{"jsonrpc":"2.0","id":"account-replay","method":"session/set_config_option","params":{"sessionId":"` + session + `","configId":"coop_account","value":"` + value + `"}}`)
				if handled, _, _, restart := c.fromEditor(line); !handled || restart {
					t.Fatalf("replay %q: handled=%v restart=%v, want a no-op ack", value, handled, restart)
				}
			}

			line := []byte(`{"jsonrpc":"2.0","id":"pin-selector","method":"session/set_config_option","params":{"sessionId":"` + session + `","configId":"coop_account","value":"` + tc.value + `"}}` + "\n")
			handled, ack, toAdapter, restart := c.fromEditor(line)
			if !handled || len(ack) == 0 || len(toAdapter) != 0 {
				t.Fatalf("account selector = handled %v ack %s toAdapter %s; want handled ack and no adapter request", handled, ack, toAdapter)
			}
			if restart != tc.wantRestart {
				t.Errorf("restart = %v, want %v", restart, tc.wantRestart)
			}
			ids, result := configOptionIDs(t, ack)
			var options []json.RawMessage
			if err := json.Unmarshal(result["configOptions"], &options); err != nil {
				t.Fatalf("ack configOptions: %v", err)
			}
			values := coopCurrentValues(t, options)
			if tc.wantAccountOption {
				if got := values[CoopAccountID]; got != tc.wantCurrentValue {
					t.Errorf("ack Account currentValue = %q, want %q (options %v)", got, tc.wantCurrentValue, ids)
				}
			} else if got := values[CoopPresetID]; got != tc.wantCurrentValue || slices.Contains(ids, CoopAccountID) {
				t.Errorf("preset ack currentValue = %q, options %v; want preset %q and no Account option", got, ids, tc.wantCurrentValue)
			}
			if got := c.selection(); got != tc.wantSelection {
				t.Errorf("selection = %+v, want %+v", got, tc.wantSelection)
			}
			if tc.wantSelection.Account != "" && c.autoAccount != "" {
				t.Errorf("pinned selection retained Auto account %q", c.autoAccount)
			}
			if got := c.resumePrompt(session); tc.wantResend {
				if !bytes.Equal(got, prompt) {
					t.Errorf("armed resend = %s, want captured prompt %s", got, prompt)
				}
			} else if got != nil {
				t.Errorf("unexpected in-flight prompt resend: %s", got)
			}
			after, _, ok := c.SpawnTarget()
			if !ok || after.Account() != tc.wantSpawnAccount {
				t.Errorf("next SpawnTarget account = %q (ok=%v), want %q", after.Account(), ok, tc.wantSpawnAccount)
			}

			if tc.checkPinnedLimit {
				out, restart := c.toEditor(limitErr)
				if !restart || !bytes.Contains(out, []byte(`Waiting for account \"personal\" on Claude Code to reset its usage limit`)) {
					t.Fatalf("same-account pin limit should wait on personal: restart=%v output=%s", restart, out)
				}
				if c.selection() != (Selection{Account: "personal"}) || !c.Cooling("claude", "personal") || c.Cooling("claude", "work") {
					t.Errorf("rate limit changed the pinned account or cooled the wrong account: selection=%+v personal=%v work=%v", c.selection(), c.Cooling("claude", "personal"), c.Cooling("claude", "work"))
				}
				if got := c.resumePrompt(session); !bytes.Equal(got, prompt) {
					t.Errorf("pinned wait resend = %s, want captured prompt %s", got, prompt)
				}
				if target, _, ok := c.SpawnTarget(); !ok || target.Account() != "personal" {
					t.Errorf("pinned wait next SpawnTarget account = %q (ok=%v), want personal", target.Account(), ok)
				}
			}
		})
	}
}

// The carried history records (user, assistant) pairs: fromEditor captures the prompt text,
// toEditor accumulates the turn's chunks and flushes on the prompt's terminal response —
// bounded per entry and per session.
func TestACPHistoryCapture(t *testing.T) {
	c := newTestControl(t)
	prompt := []byte(`{"jsonrpc":"2.0","id":"r1","method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"what is two plus two?"}]}}` + "\n")
	fromEditorPrompt(c, prompt)
	for _, chunk := range []string{"it is ", "four."} {
		line := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + chunk + `"}}}}` + "\n")
		c.captureTurn(line)
	}
	c.captureTurn([]byte(`{"jsonrpc":"2.0","id":"r1","result":{"stopReason":"end_turn"}}` + "\n"))

	c.mu.Lock()
	h := c.history["s1"]
	c.mu.Unlock()
	if h == nil || len(h.entries) != 2 {
		t.Fatalf("history = %+v, want the (user, assistant) pair", h)
	}
	if h.entries[0].role != "user" || h.entries[0].text != "what is two plus two?" {
		t.Errorf("user entry = %+v", h.entries[0])
	}
	if h.entries[1].role != "assistant" || h.entries[1].text != "it is four." {
		t.Errorf("assistant entry = %+v", h.entries[1])
	}
	if h.entries[0].provider != "claude" || h.entries[1].provider != "claude" {
		t.Errorf("history providers = %q/%q, want claude", h.entries[0].provider, h.entries[1].provider)
	}
}

// History is byte-bounded: a long assistant turn keeps its TAIL, and a session over the cap
// evicts oldest-first instead of growing without bound.
func TestACPHistoryBounds(t *testing.T) {
	c := newTestControl(t)
	c.mu.Lock()
	long := strings.Repeat("x", historyEntryBytes) + "THE-END"
	c.turnText["s1"] = nil
	c.mu.Unlock()
	// Feed one oversized turn through the chunk path.
	line := []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + long + `"}}}}` + "\n")
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"r1","method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"go"}]}}`+"\n"))
	c.captureTurn(line)
	c.captureTurn([]byte(`{"jsonrpc":"2.0","id":"r1","result":{}}` + "\n"))
	c.mu.Lock()
	got := c.history["s1"].entries[1].text
	c.mu.Unlock()
	if len(got) != historyEntryBytes || !strings.HasSuffix(got, "THE-END") {
		t.Errorf("assistant entry len=%d suffix=%q — want the %d-byte TAIL kept", len(got), got[max(0, len(got)-7):], historyEntryBytes)
	}
	// Session budget (COOP_ACP_CARRY_TOKENS × 4 bytes): the oldest entries evict, the eviction
	// is remembered, and the preamble says so instead of implying completeness.
	c.mu.Lock()
	c.carryBytes = 8 << 10 // shrink the budget so the test doesn't shovel megabytes
	for i := 0; i < 40; i++ {
		c.appendHistoryLocked("s2", "claude", "user", strings.Repeat("y", 1024)+strconv.Itoa(i))
	}
	h := c.history["s2"]
	if h.size > c.carryBytes+historyEntryBytes {
		t.Errorf("history size %d blew the budget %d", h.size, c.carryBytes)
	}
	if strings.HasSuffix(h.entries[0].text, "0") {
		t.Error("oldest entry survived eviction")
	}
	if !h.evicted {
		t.Error("eviction must be remembered for the preamble's omission marker")
	}
	c.appendHistoryLocked("s2", "claude", "assistant", "latest answer") // trailing user entry would be dropped from the preamble
	pre := c.preambleLocked("s2", true)
	c.mu.Unlock()
	if !strings.Contains(pre, "earlier context omitted") {
		t.Errorf("preamble must name the omission after eviction:\n%s", pre[:200])
	}
}

// After SessionRecreated, the editor's NEXT prompt is rewritten with the labeled preamble —
// once. A session that reloaded fine never gets one.
func TestACPPreambleOnNextPrompt(t *testing.T) {
	c := newTestControl(t)
	// Prior conversation, recorded while the session ran on claude.
	c.mu.Lock()
	c.appendHistoryLocked("s1", "claude", "user", "explain the bug")
	c.appendHistoryLocked("s1", "claude", "assistant", "it is a race in the loop")
	c.mu.Unlock()
	c.sessionRecreated("s1")

	prompt := []byte(`{"jsonrpc":"2.0","id":"r9","method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"now fix it"}]}}` + "\n")
	handled, _, toAdapter, restart := fromEditorPrompt(c, prompt)
	if handled || restart {
		t.Fatalf("a prompt rewrite must not be handled/restart (got %v/%v)", handled, restart)
	}
	s := string(toAdapter)
	if s == "" {
		t.Fatal("expected a rewritten prompt carrying the preamble")
	}
	for _, want := range []string{"carried over from claude", "explain the bug", "it is a race in the loop", "now fix it", `"id":"r9"`} {
		if !strings.Contains(s, want) {
			t.Errorf("rewritten prompt missing %q:\n%s", want, s)
		}
	}
	if strings.Count(s, "now fix it") != 1 {
		t.Errorf("the outgoing prompt must not be duplicated into its own preamble:\n%s", s)
	}
	if got := string(c.lastPrompt["s1"]); got != string(prompt) {
		t.Errorf("stored prompt must stay byte-identical to editor input\ngot:  %s\nwant: %s", got, prompt)
	}
	// One-shot: the following prompt goes through untouched.
	prompt2 := []byte(`{"jsonrpc":"2.0","id":"r10","method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"thanks"}]}}` + "\n")
	if _, _, toAdapter2, _ := fromEditorPrompt(c, prompt2); toAdapter2 != nil {
		t.Errorf("second prompt after the re-create must pass through, got rewrite: %s", toAdapter2)
	}
	// A session that never re-created is never wrapped.
	other := []byte(`{"jsonrpc":"2.0","id":"r11","method":"session/prompt","params":{"sessionId":"s2","prompt":[{"type":"text","text":"hi"}]}}` + "\n")
	if _, _, toAdapter3, _ := fromEditorPrompt(c, other); toAdapter3 != nil {
		t.Errorf("an intact session must not be wrapped, got: %s", toAdapter3)
	}
	// A non-text prompt has no current user history entry to omit; prior text must remain intact.
	c3 := newTestControl(t)
	c3.mu.Lock()
	c3.appendHistoryLocked("s3", "claude", "user", "prior text question")
	c3.appendHistoryLocked("s3", "claude", "assistant", "prior answer")
	c3.mu.Unlock()
	c3.sessionRecreated("s3")
	nonText := []byte(`{"jsonrpc":"2.0","id":"r12","method":"session/prompt","params":{"sessionId":"s3","prompt":[{"type":"image","data":"AA==","mimeType":"image/png"}]}}` + "\n")
	if _, _, rewritten, _ := fromEditorPrompt(c3, nonText); !strings.Contains(string(rewritten), "prior text question") {
		t.Errorf("non-text prompt dropped prior user context: %s", rewritten)
	}
}

// A transparent resend after a re-create carries the preamble too — the rate-limit rotation
// landed on another provider mid-turn, and the in-flight prompt is the fresh thread's first.
func TestACPPreambleOnResend(t *testing.T) {
	c := newTestControl(t)
	prompt := []byte(`{"jsonrpc":"2.0","id":"r1","method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"summarize the incident"}]}}` + "\n")
	fromEditorPrompt(c, prompt) // records lastPrompt + the user history entry
	c.mu.Lock()
	c.appendHistoryLocked("s1", "claude", "assistant", "half an answer before the limit")
	c.resend["s1"] = true
	c.mu.Unlock()
	c.sessionRecreated("s1")

	out := string(c.resumePrompt("s1"))
	for _, want := range []string{"carried over from claude", "half an answer before the limit", "summarize the incident", `"id":"r1"`} {
		if !strings.Contains(out, want) {
			t.Errorf("resent prompt missing %q:\n%s", want, out)
		}
	}
	if retry := string(c.resumePrompt("s1")); retry != out {
		t.Error("unadmitted resend did not remain retryable")
	}
	c.promptForwarded([]byte(out), true)
	if c.resumePrompt("s1") != nil {
		t.Error("admitted resend was not consumed")
	}
	if got := string(c.lastPrompt["s1"]); got != string(prompt) {
		t.Errorf("resend must not replace the raw stored prompt\ngot:  %s\nwant: %s", got, prompt)
	}
	// Without a re-create, a resend stays byte-identical to the original prompt.
	c2 := newTestControl(t)
	fromEditorPrompt(c2, prompt)
	c2.mu.Lock()
	c2.resend["s1"] = true
	c2.mu.Unlock()
	if got := string(c2.resumePrompt("s1")); strings.Contains(got, "carried over") {
		t.Errorf("same-store resend must not grow a preamble: %s", got)
	}
}

func TestACPPreambleCrossProviderPartialDoesNotDuplicatePrompt(t *testing.T) {
	c := newTestControl(t)
	prompt := []byte(`{"jsonrpc":"2.0","id":"r1","method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"diagnose once"}]}}` + "\n")
	fromEditorPrompt(c, prompt)
	toEd(c, []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"claude partial"}}}}`+"\n"))
	c.mu.Lock()
	c.retargetLocked("codex")
	c.resend["s1"] = true
	c.mu.Unlock()
	c.sessionRecreated("s1")

	resumed := c.resumePrompt("s1")
	text := string(resumed)
	for _, want := range []string{"diagnose once", "claude partial"} {
		if got := strings.Count(text, want); got != 1 {
			t.Errorf("resumed cross-provider prompt contains %q %d times, want once:\n%s", want, got, text)
		}
	}
	if got := strings.Count(text, "[coop] This thread continues"); got != 1 {
		t.Errorf("resumed prompt has %d carry wrappers, want one:\n%s", got, text)
	}
	if got := string(c.lastPrompt["s1"]); got != string(prompt) {
		t.Errorf("cross-provider resume replaced raw lastPrompt\ngot:  %s\nwant: %s", got, prompt)
	}

	c.promptForwarded(resumed, true)
	toEd(c, []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"codex completion"}}}}`+"\n"))
	toEd(c, []byte(`{"jsonrpc":"2.0","id":"r1","result":{"stopReason":"end_turn"}}`+"\n"))
	c.mu.Lock()
	h := c.history["s1"]
	c.mu.Unlock()
	wantProviders := []string{"claude", "claude", "codex"}
	if h == nil || len(h.entries) != len(wantProviders) {
		t.Fatalf("cross-provider partial history = %+v", h)
	}
	for i, want := range wantProviders {
		if h.entries[i].provider != want {
			t.Errorf("entry %d provider = %q, want %q", i, h.entries[i].provider, want)
		}
	}
}

func TestACPPreamblePreservesRepeatedProviderTransitions(t *testing.T) {
	c := newTestControl(t)
	c.mu.Lock()
	for _, entry := range []histEntry{
		{provider: "claude", role: "user", text: "u1"},
		{provider: "claude", role: "assistant", text: "a1"},
		{provider: "codex", role: "user", text: "u2"},
		{provider: "codex", role: "assistant", text: "a2"},
		{provider: "claude", role: "user", text: "u3"},
		{provider: "claude", role: "assistant", text: "a3"},
		{provider: "grok", role: "user", text: "current"},
	} {
		c.appendHistoryLocked("s1", entry.provider, entry.role, entry.text)
	}
	pre := c.preambleLocked("s1", true)
	c.mu.Unlock()
	if !strings.Contains(pre, "carried over from claude, then codex, then claude") {
		t.Errorf("repeated provider transition missing from header:\n%s", pre)
	}
	if got := strings.Count(pre, "[provider] claude"); got != 2 {
		t.Errorf("claude transition groups = %d, want two:\n%s", got, pre)
	}
	if strings.Contains(pre, "current") {
		t.Errorf("current prompt must be omitted from carried context:\n%s", pre)
	}
}

// Two provider switches preserve each real turn exactly once and label it with the provider that
// actually produced it. Carry wrappers sent to adapters are never stored as editor prompts/history,
// so the second re-create cannot recursively embed the first wrapper.
func TestACPPreambleAcrossTwoProviderSwitches(t *testing.T) {
	c := newTestControl(t)
	turn := func(id, question, answer string) []byte {
		prompt := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":%q}]}}`, id, question) + "\n")
		_, _, rewritten, restart := fromEditorPrompt(c, prompt)
		if restart {
			t.Fatalf("prompt %s unexpectedly requested restart", id)
		}
		toEd(c, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}}}`, answer)+"\n"))
		toEd(c, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"stopReason":"end_turn"}}`, id)+"\n"))
		return rewritten
	}

	if rewritten := turn("r1", "first question", "claude answer"); rewritten != nil {
		t.Fatalf("initial provider prompt should not carry context: %s", rewritten)
	}
	c.mu.Lock()
	c.retargetLocked("codex")
	c.mu.Unlock()
	c.sessionRecreated("s1")
	second := turn("r2", "second question", "codex answer")
	if !strings.Contains(string(second), "claude answer") {
		t.Fatalf("first switch did not carry the claude turn: %s", second)
	}

	c.mu.Lock()
	c.retargetLocked("grok")
	c.mu.Unlock()
	c.sessionRecreated("s1")
	thirdPrompt := []byte(`{"jsonrpc":"2.0","id":"r3","method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"third question"}]}}` + "\n")
	_, _, third, _ := fromEditorPrompt(c, thirdPrompt)
	carried := string(third)
	for _, text := range []string{"first question", "claude answer", "second question", "codex answer", "third question"} {
		if got := strings.Count(carried, text); got != 1 {
			t.Errorf("%q occurs %d times in second carry, want exactly once:\n%s", text, got, carried)
		}
	}
	if got := strings.Count(carried, "[coop] This thread continues"); got != 1 {
		t.Errorf("carry wrapper occurs %d times, want one:\n%s", got, carried)
	}
	for _, provider := range []string{"[provider] claude", "[provider] codex"} {
		if !strings.Contains(carried, provider) {
			t.Errorf("second carry missing source %q:\n%s", provider, carried)
		}
	}
	if got := string(c.lastPrompt["s1"]); got != string(thirdPrompt) {
		t.Errorf("stored third prompt is not raw\ngot:  %s\nwant: %s", got, thirdPrompt)
	}

	c.mu.Lock()
	h := c.history["s1"]
	c.mu.Unlock()
	wantProviders := []string{"claude", "claude", "codex", "codex", "grok"}
	if h == nil || len(h.entries) != len(wantProviders) {
		t.Fatalf("history = %+v, want %d real entries", h, len(wantProviders))
	}
	for i, want := range wantProviders {
		if h.entries[i].provider != want {
			t.Errorf("history entry %d provider = %q, want %q", i, h.entries[i].provider, want)
		}
	}
}

// Tool calls ride the carried history as one-line narration — title remembered from the
// initial tool_call, the line emitted on its terminal update, payloads never included.
func TestACPHistoryToolNarration(t *testing.T) {
	c := newTestControl(t)
	fromEditorPrompt(c, []byte(`{"jsonrpc":"2.0","id":"r1","method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"fix the bug"}]}}`+"\n"))
	feed := func(l string) { c.captureTurn([]byte(l + "\n")) }
	feed(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Read main.go","kind":"read","status":"pending"}}}`)
	feed(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"looking…"}}}}`)
	feed(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed"}}}`)
	feed(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t2","title":"Run tests","kind":"execute","status":"pending"}}}`)
	feed(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t2","status":"failed"}}}`)
	feed(`{"jsonrpc":"2.0","id":"r1","result":{"stopReason":"end_turn"}}`)

	c.mu.Lock()
	h := c.history["s1"]
	c.mu.Unlock()
	if h == nil || len(h.entries) != 2 {
		t.Fatalf("history = %+v, want (user, assistant)", h)
	}
	turn := h.entries[1].text
	for _, want := range []string{"looking…", "[tool] Read main.go — completed", "[tool] Run tests — failed"} {
		if !strings.Contains(turn, want) {
			t.Errorf("turn narrative missing %q:\n%s", want, turn)
		}
	}
	c.mu.Lock()
	stale := len(c.toolTitle["s1"])
	c.mu.Unlock()
	if stale != 0 {
		t.Errorf("tool title tracking must clear with the turn, %d left", stale)
	}
}

// TestACPControlProviderSwitchAckShowsNewProvider: the ack to a coop_provider switch must render
// the NEW lead (provider dropdown + its accounts), not echo the old one — retargeting used to
// happen only at spawn time, so the ack showed the previous provider and the editor's dropdown
// visibly flipped back until the respawn's config_option_update arrived.
func TestACPControlProviderSwitchAckShowsNewProvider(t *testing.T) {
	c := newTestControl(t)
	// A signed-in codex account, so the provider switch is spawnable (selectorSel refuses otherwise).
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"personal"}})
	// Prime the cache as a claude session/new would — its NATIVE model menu is claude's.
	toEd(c, []byte(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s","configOptions":[{"id":"model","type":"select","currentValue":"default","options":[{"value":"opus[1m]","name":"Opus"}]}]}}`))
	handled, resp, _, restart := c.fromEditor([]byte(`{"jsonrpc":"2.0","id":11,"method":"session/set_config_option","params":{"sessionId":"s","configId":"coop_provider","value":"codex"}}`))
	if !handled || !restart {
		t.Fatalf("a provider switch must be handled and restart the box (handled=%v restart=%v)", handled, restart)
	}
	ids, res := configOptionIDs(t, resp)
	var opts []struct {
		ID      string `json:"id"`
		Current string `json:"currentValue"`
	}
	json.Unmarshal(res["configOptions"], &opts)
	for _, o := range opts {
		if o.ID == "coop_provider" && o.Current != "codex" {
			t.Errorf("ack renders provider %q, want codex (the switch already applied)", o.Current)
		}
	}
	// The old lead's NATIVE model menu must NOT survive into the ack — it would list claude
	// models on what is now a codex session; the new box's truth brings the right one.
	if slices.Contains(ids, "model") {
		t.Errorf("ack still carries the previous provider's model dropdown: %v", ids)
	}
	// The per-lead state followed: the next spawn resolves codex with its default account.
	if tgt, _, ok := c.SpawnTarget(); !ok || tgt.Provider != "codex" {
		t.Errorf("spawnTarget after the switch = %+v ok=%v, want provider codex", tgt, ok)
	}
	// The respawned box's session/new truth restores the native menu (the new lead's).
	toEd(c, []byte(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s","configOptions":[{"id":"model","type":"select","currentValue":"gpt-5.5","options":[{"value":"gpt-5.5","name":"gpt-5.5"},{"value":"gpt-5","name":"GPT-5"}]}]}}`))
	if ids2, _ := configOptionIDs(t, c.ackOptions(json.RawMessage("13"), "s")); !slices.Contains(ids2, "model") {
		t.Errorf("after the new box's truth the model dropdown must be back: %v", ids2)
	}
}

// TestACPPresetOwnsToolbar: plain sessions expose the normal trio; a preset exposes only its
// selector because its ladder owns provider, model, effort, account, and roles.
func TestACPPresetOwnsToolbar(t *testing.T) {
	c := newTestControl(t)
	ids := coopIDs(c.coopOptions())
	if len(ids) != 3 || ids[0] != "coop_preset" || ids[1] != "coop_provider" || ids[2] != "coop_account" {
		t.Fatalf("plain lead wants preset+provider+account, got %v", ids)
	}
	c.sel = Selection{Preset: "frontier"}
	if ids := coopIDs(c.coopOptions()); !slices.Equal(ids, []string{CoopPresetID}) {
		t.Errorf("preset toolbar must contain only coop_preset, got %v", ids)
	}
}

// coopIDs pulls the ordered ids out of a coopOptions() slice.
func coopIDs(opts []json.RawMessage) []string {
	var ids []string
	for _, o := range opts {
		var h struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(o, &h)
		ids = append(ids, h.ID)
	}
	return ids
}

// TestACPControlSnapshotRestore: the selection state survives a supervisor re-exec — snapshot a
// non-default lead/model/set-model, restore into a fresh controller, assert it comes back.
func TestACPControlSnapshotRestore(t *testing.T) {
	dir := t.TempDir()
	c := New(&config.Config{ConfigDir: dir}, "claude", "opus", "", dir, Selection{}, nil, nil, testHost())
	c.sel, c.lead, c.model, c.leadUsesSetModel = Selection{Provider: "codex"}, "codex", "gpt-5.6-sol", true
	c.target = agents.Target{Provider: "codex", Model: "gpt-5.6-sol", Effort: "xhigh"}
	c.plainTargets = map[string]targetPreference{
		"claude": {Model: "opus", Effort: "high"},
		"codex":  {Model: "gpt-5.6-sol", Effort: "xhigh"},
	}
	c.cached["s1"] = json.RawMessage(`[{"id":"model","type":"select","currentValue":"gpt-5.6-sol","options":[{"value":"gpt-5.6-sol","name":"Sol"}]}]`)
	c.nativeCache["s1"] = nativeOptionCache{
		Provider: "codex",
		Options:  json.RawMessage(`[{"id":"model","type":"select","currentValue":"gpt-5.6-sol","options":[{"value":"gpt-5.6-sol","name":"Sol"}]}]`),
	}
	c.recreate["s1"] = true
	c.autoAccount = "work"
	c.authFailed = map[string]bool{"codex@default": true}
	snap := c.Snapshot()

	c2 := New(&config.Config{ConfigDir: dir}, "claude", "opus", "", dir, Selection{}, nil, nil, testHost())
	c2.Restore(snap)
	if c2.sel != (Selection{Provider: "codex"}) || c2.lead != "codex" || c2.model != "gpt-5.6-sol" ||
		c2.target.Provider != "codex" || c2.target.Model != "gpt-5.6-sol" || c2.target.Effort != "xhigh" || !c2.leadUsesSetModel ||
		c2.autoAccount != "work" || !c2.authFailed["codex@default"] ||
		c2.plainTargets["claude"] != (targetPreference{Model: "opus", Effort: "high"}) {
		t.Errorf("restore mismatch: sel=%+v lead=%q model=%q target=%+v setModel=%v auto=%q failed=%v",
			c2.sel, c2.lead, c2.model, c2.target, c2.leadUsesSetModel, c2.autoAccount, c2.authFailed)
	}
	if got := string(c2.rewriteConfigOptions(json.RawMessage(`[]`), nil, "s1", true)); !strings.Contains(got, `"id":"model"`) ||
		!strings.Contains(got, `"currentValue":"gpt-5.6-sol"`) {
		t.Errorf("same-provider replay did not restore cached model options: %s", got)
	}
	if !c2.shouldRecreateSession("s1") {
		t.Error("snapshot restore lost forced session recreation intent")
	}
}

func TestACPControlSnapshotRestoreKeepsPresetRung(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{ConfigDir: t.TempDir()}
	host := withTestAccounts(testHost(), map[string][]string{"claude": {"default"}, "codex": {"default"}})
	host = withTestLadderReplies(t, host, testLadderReply{
		provider: "claude",
		rungs:    []agents.Target{{Provider: "claude", Model: "claude-fable-5", Effort: "xhigh"}, {Provider: "codex", Model: "gpt-5.6-sol", Effort: "xhigh"}},
		targets:  []agents.Target{{Provider: "claude", Model: "claude-fable-5", Effort: "xhigh", Accounts: []string{"default"}}, {Provider: "codex", Model: "gpt-5.6-sol", Effort: "xhigh", Accounts: []string{"default"}}},
	})
	writeACPTestPreset(t, repo, "frontier", "lead:\n  agent: [claude:claude-fable-5/xhigh, codex:gpt-5.6-sol/xhigh]\n")

	c := New(cfg, "codex", "gpt-5.6-sol", "xhigh", repo, Selection{Preset: "frontier"}, []string{"frontier"}, nil, host)
	c.target = agents.Target{Provider: "codex", Model: "gpt-5.6-sol", Effort: "xhigh", Accounts: []string{"default"}}
	rot := c.presetRotation()
	rot.Focus(rot.Members()[1])
	limitedUntil := time.Now().Add(time.Hour).Round(time.Second)
	rot.SetLimits(map[string]time.Time{rot.Members()[0]: limitedUntil})
	c.limited[accountLimitKey("claude", "default")] = limitedUntil
	snapshot := c.Snapshot()

	restored := New(cfg, "claude", "claude-fable-5", "xhigh", repo, Selection{}, []string{"frontier"}, nil, host)
	restored.Restore(snapshot)
	target, presetName, ok := restored.SpawnTarget()
	if !ok || presetName != "frontier" || target.String() != "codex:gpt-5.6-sol/xhigh@default" {
		t.Fatalf("restored preset target = (%q, %q, %v), want Codex/Sol rung", target, presetName, ok)
	}
	if got := restored.rot.LimitedUntil(rot.Members()[0]); !got.Equal(limitedUntil) {
		t.Fatalf("restored Frontier cooldown = %s, want %s", got, limitedUntil)
	}
	if got := restored.limited[accountLimitKey("claude", "default")]; !got.Equal(limitedUntil) {
		t.Fatalf("restored account cooldown = %s, want %s", got, limitedUntil)
	}
}

func TestACPControlSessionClosedPreservesDurableCarry(t *testing.T) {
	c := newTestControl(t)
	const sid = "S1"
	history := &sessHistory{entries: []histEntry{{role: "user", text: "x"}}}
	c.cached[sid] = json.RawMessage(`[]`)
	c.lastPrompt[sid] = []byte("prompt")
	c.resend[sid] = true
	c.heldChunk[sid] = []byte("held")
	c.waits[sid] = 1
	c.reported[sid] = true
	c.history[sid] = history
	c.turnText[sid] = []byte("turn")
	c.turnProvider[sid] = "claude"
	c.turnActive[sid] = true
	c.toolTitle[sid] = map[string]string{"tool": "title"}
	c.needPreamble[sid] = true
	c.promptSession["request"] = sid

	c.sessionClosed(sid)
	if c.cached[sid] != nil || c.lastPrompt[sid] != nil || c.resend[sid] || c.heldChunk[sid] != nil ||
		c.waits[sid] != 0 || c.reported[sid] || c.turnText[sid] != nil || c.turnProvider[sid] != "" ||
		c.turnActive[sid] || c.toolTitle[sid] != nil || c.promptSession["request"] != "" {
		t.Fatalf("closed session retained active controller state: %+v", c)
	}
	if c.history[sid] != history || !c.needPreamble[sid] {
		t.Fatalf("closed session lost durable carry state: history=%+v needPreamble=%v", c.history[sid], c.needPreamble[sid])
	}
}

func TestACPControlSessionEndedClearsPerSessionState(t *testing.T) {
	c := newTestControl(t)
	const sid = "S1"
	c.cached[sid] = json.RawMessage(`[]`)
	c.lastPrompt[sid] = []byte("prompt")
	c.resend[sid] = true
	c.heldChunk[sid] = []byte("held")
	c.waits[sid] = 1
	c.reported[sid] = true
	c.history[sid] = &sessHistory{entries: []histEntry{{role: "user", text: "x"}}}
	c.turnText[sid] = []byte("turn")
	c.turnProvider[sid] = "claude"
	c.turnActive[sid] = true
	c.toolTitle[sid] = map[string]string{"tool": "title"}
	c.needPreamble[sid] = true
	c.promptSession["request"] = sid

	c.sessionEnded(sid)
	if c.cached[sid] != nil || c.lastPrompt[sid] != nil || c.resend[sid] || c.heldChunk[sid] != nil ||
		c.waits[sid] != 0 || c.reported[sid] || c.history[sid] != nil || c.turnText[sid] != nil ||
		c.turnProvider[sid] != "" || c.turnActive[sid] || c.toolTitle[sid] != nil || c.needPreamble[sid] ||
		c.promptSession["request"] != "" {
		t.Fatalf("closed session retained controller state: %+v", c)
	}
}

// newCwdControl is a Control whose mounted repo is dir — the only thing the cwd rewrite reads.
func newCwdControl(t *testing.T, dir string) *Control {
	t.Helper()
	return New(&config.Config{ConfigDir: t.TempDir()}, "claude", "opus", "", dir, Selection{}, nil, nil, testHost())
}

func sessionLine(t *testing.T, method, cwd string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": method,
		"params": map[string]any{"cwd": cwd, "mcpServers": []any{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func cwdOf(t *testing.T, line []byte) string {
	t.Helper()
	var h struct {
		Params struct {
			CWD        string            `json:"cwd"`
			MCPServers []json.RawMessage `json:"mcpServers"`
		} `json:"params"`
	}
	if err := json.Unmarshal(line, &h); err != nil {
		t.Fatalf("rewritten line is not valid JSON: %v\n%s", err, line)
	}
	if h.Params.MCPServers == nil {
		t.Errorf("the rewrite dropped mcpServers from params:\n%s", line)
	}
	// Framing, not just content: the adapter reads newline-delimited JSON, so a rewrite that drops
	// the terminator does not fail loudly — it hangs the session forever waiting for the rest.
	if !bytes.HasSuffix(line, []byte("\n")) {
		t.Errorf("rewritten line is not newline-terminated:\n%q", line)
	}
	return h.Params.CWD
}

// coop mounts the repo at git's spelling, and inside the box — Linux, case-sensitive — that is the
// ONLY path that exists. An editor holding a different spelling of the SAME directory (macOS is
// case-insensitive; a worktree can sit behind a symlink) must still land in the mount, or the
// adapter rejects a cwd that is plainly there on the host and the session never starts.
func TestACPControlCanonicalizesSessionCwd(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "Repo")
	other := filepath.Join(base, "other")
	for _, dir := range []string{repo, other} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}

	// Every session-creating method carries a cwd, so every one of them must be normalized.
	for _, method := range []string{"session/new", "session/load", "session/resume"} {
		t.Run(method, func(t *testing.T) {
			c := newCwdControl(t, repo)
			handled, resp, toAdapter, restart := c.fromEditor(sessionLine(t, method, alias))
			if handled || restart || len(resp) != 0 {
				t.Fatalf("a cwd rewrite must stay a pass-through rewrite (handled=%v restart=%v resp=%s)", handled, restart, resp)
			}
			if got := cwdOf(t, toAdapter); got != repo {
				t.Errorf("cwd = %q, want the mounted spelling %q", got, repo)
			}
		})
	}

	// The real macOS case: same directory, different case. Skipped where the host disagrees.
	t.Run("case variant", func(t *testing.T) {
		variant := filepath.Join(base, "repo")
		v, err := os.Stat(variant)
		if err != nil {
			t.Skip("host filesystem is case-sensitive; the case variant is not the same directory")
		}
		r, err := os.Stat(repo)
		if err != nil || !os.SameFile(v, r) {
			t.Skip("host filesystem is case-sensitive; the case variant is not the same directory")
		}
		c := newCwdControl(t, repo)
		_, _, toAdapter, _ := c.fromEditor(sessionLine(t, "session/new", variant))
		if got := cwdOf(t, toAdapter); got != repo {
			t.Errorf("cwd = %q, want the mounted spelling %q", got, repo)
		}
	})

	// Nothing to fix, nothing to rewrite: the proxy must forward the editor's own bytes.
	for _, tc := range []struct{ name, cwd string }{
		{"exact match", repo},
		{"a genuinely different directory", other},
		{"a path that does not exist", filepath.Join(base, "gone")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCwdControl(t, repo)
			handled, resp, toAdapter, restart := c.fromEditor(sessionLine(t, "session/new", tc.cwd))
			if handled || restart || len(resp) != 0 || toAdapter != nil {
				t.Errorf("cwd %q must be forwarded untouched (handled=%v restart=%v resp=%s toAdapter=%s)",
					tc.cwd, handled, restart, resp, toAdapter)
			}
		})
	}
}

// TestACPControlSelectProviderForReopenedThread: a reopened thread bound to another provider switches
// the plain lead the way the dropdown does — once; the same, an unknown or a preset-owned selection
// is a no-op so the proxy never restarts for nothing.
func TestACPControlSelectProviderForReopenedThread(t *testing.T) {
	c := newTestControl(t)
	c.host = withTestAccounts(c.host, map[string][]string{"codex": {"personal"}})
	if !c.SelectProvider("codex") {
		t.Fatal("a signed-in other provider must change the selection")
	}
	if tgt, _, ok := c.SpawnTarget(); !ok || tgt.Provider != "codex" {
		t.Fatalf("SpawnTarget after SelectProvider = %+v ok=%v, want codex", tgt, ok)
	}
	if c.SelectProvider("codex") {
		t.Fatal("re-selecting the active provider must not report a change")
	}
	if c.SelectProvider("antigravity") {
		t.Fatal("a signed-out provider must not change the selection")
	}
	if c.SelectProvider("not-a-provider") {
		t.Fatal("an unknown provider must not change the selection")
	}
	c.mu.Lock()
	c.sel = Selection{Preset: "frontier"}
	c.mu.Unlock()
	if c.SelectProvider("claude") {
		t.Fatal("a preset owns the selection; SelectProvider must not override it")
	}
}

// A peek answers what the next spawn would run — an in-place model change included — and records
// nothing; a selection that hands the lead to another provider has nothing to peek at.
func TestACPPeekSpawnTargetMatchesTheNextSpawnWithoutSideEffects(t *testing.T) {
	dir := t.TempDir()
	c := New(&config.Config{ConfigDir: dir}, "claude", "", "", dir, Selection{}, nil, nil,
		withTestAccounts(testHost(), map[string][]string{"claude": {"work"}, "codex": {"default"}}))
	peek, _, ok := c.PeekSpawnTarget()
	if !ok || peek.String() != "claude@work" || c.autoAccount != "" {
		t.Fatalf("peek = (%q, %v) with autoAccount %q, want claude@work and nothing recorded", peek, ok, c.autoAccount)
	}
	if spawn, _, _ := c.SpawnTarget(); spawn.String() != peek.String() {
		t.Fatalf("the spawn ran %q, the peek said %q", spawn, peek)
	}
	// The editor's model dropdown changes the plain target in place, without a spawn.
	c.mu.Lock()
	c.plainTargets["claude"] = targetPreference{Model: "claude-fable-5", Effort: "high"}
	before := c.target
	c.mu.Unlock()
	peek, _, ok = c.PeekSpawnTarget()
	if !ok || peek.String() != "claude:claude-fable-5/high@work" {
		t.Fatalf("peek after a model change = (%q, %v), want claude:claude-fable-5/high@work", peek, ok)
	}
	if c.target.String() != before.String() {
		t.Fatalf("the peek recorded its target: %q", c.target)
	}
	if spawn, _, _ := c.SpawnTarget(); spawn.String() != peek.String() {
		t.Fatalf("the spawn ran %q, the peek said %q", spawn, peek)
	}
	c.sel = Selection{Provider: "codex"}
	if _, _, ok := c.PeekSpawnTarget(); ok || c.lead != "claude" {
		t.Fatalf("a peek across a provider switch answered (%v) or moved the lead to %q", ok, c.lead)
	}
}

// The model cache is keyed by the lead, which a retarget changes under c.mu; the race detector
// fails this test if cacheModels reads the lead without the lock.
func TestCacheModelsReadsTheLeadUnderTheLock(t *testing.T) {
	c := newTestControlWithHost(t, testHost())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			c.cacheModels(nil)
		}
	}()
	for range 100 {
		c.mu.Lock()
		c.lead = "codex"
		c.mu.Unlock()
	}
	<-done
}
