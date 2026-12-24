package secretscan

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestRedactToolInputs(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`[{"input_values" :{"x":"blue"},"n":123456789012345678999}, {"input\u005fvalues":null,"input_values":"red"}]`,
			`[{"input_values" :"[REDACTED]","n":123456789012345678999}, {"input\u005fvalues":"[REDACTED]","input_values":"[REDACTED]"}]`},
		{`{"arguments":{"input_values":["one","two"], "selection":"explicit"}}`, `{"arguments":{"input_values":"[REDACTED]", "selection":"explicit"}}`},
		{`{"command":"print input_values","input_values_hint":3}`, `{"command":"print input_values","input_values_hint":3}`},
		{`{"input_values": {"x":"incomplete"`, `"[REDACTED]"`},
	} {
		raw := []byte(tc.in)
		got := RedactToolInputs(raw)
		if string(got) != tc.want || !bytes.Equal(raw, []byte(tc.in)) || !bytes.Equal(got, RedactToolInputs(got)) {
			t.Errorf("got %s, want %s, original %s", got, tc.want, raw)
		}
	}
}

func TestPrivateInputPreview(t *testing.T) {
	for preview, want := range map[string]bool{
		`{"arguments":"{\"input\\u005fvalues\":{\"code\":\"orchard`: true,
		`{"arguments":"{\"input_values\":{\"code\":\"orchard\u00`:   true,
		`{"arguments":"{\"input_values\":\"orchard\`:                true,
		`{"arguments":"{\"command\":\"echo input_values`:            false,
		`{"content":[{"text":"{\"input_values\":\"[REDACTED]\"}"}`:  false,
		`{"raw":"\u003cdiv\u003e`:                                   false,
		`{"command":"echo input_values","output":"...`:              false,
		`{"label":"input_values", "active":1`:                       false,
		`{"arguments":{"input\u005fvalues" : {"code":"or`:           true,
		`{"input_values":"[REDACTED]","extra":"lo`:                  false,
		`{"input_values":"[REDACTED]","input_values":"orchard"`:     true,
	} {
		if got := PrivateInputPreview(preview); got != want {
			t.Errorf("%s: got %v, want %v", preview, got, want)
		}
	}
}

func TestRedactQuotedToolInputs(t *testing.T) {
	t.Run("limits", func(t *testing.T) {
		nested := `{"input_values":"orchard"}`
		for i := 0; i < maxQuotedDepth+2; i++ {
			body, err := json.Marshal(map[string]string{"data": nested})
			if err != nil {
				t.Fatal(err)
			}
			nested = string(body)
		}
		if got := string(RedactToolInputs([]byte(nested))); strings.Contains(got, "orchard") || !json.Valid([]byte(got)) {
			t.Fatalf("depth: %s", got)
		}
		for _, frame := range []string{`["{\"input_values\":1}","safe"]`, `["{\"input_values\":1}","{\"input_values\":2}","safe"]`} {
			for _, limit := range []inputBudget{18, 36, 64} {
				first, second := limit, limit
				masked := first.redact([]byte(frame), 0)
				if !bytes.Equal(masked, second.redact(masked, 0)) || !bytes.Contains(masked, []byte("safe")) {
					t.Errorf("unstable replay with %d bytes: %s", limit, masked)
				}
			}
		}
		budget := inputBudget(40)
		got := budget.redact([]byte(`["{\"input_values\":1}","{\"input_values\":2,\"other\":1}","safe"]`), 0)
		if string(got) != `["{\"input_values\":\"[REDACTED]\"}","[REDACTED]","safe"]` {
			t.Fatalf("budget: %s", got)
		}
	})
	for _, tc := range []struct{ in, want string }{
		{`{"id":1234567890123456789, "text" : "{\"input_values\":{\"value\":\"orchard\"}, \"ok\":true}"}`,
			`{"id":1234567890123456789, "text" : "{\"input_values\":\"[REDACTED]\", \"ok\":true}"}`},
		{`["[{\"input\\u005fvalues\":\"orchard\",\"input_values\":3}]"]`,
			`["[{\"input\\u005fvalues\":\"[REDACTED]\",\"input_values\":\"[REDACTED]\"}]"]`},
		{`{"warning":"input_values is required","note":"use {input_values}"}`,
			`{"warning":"input_values is required","note":"use {input_values}"}`},
		{`{"text":"{\"note\":\"specify input_values\",\"id\":3}","text":"[input_values]"}`,
			`{"text":"{\"note\":\"specify input_values\",\"id\":3}","text":"[input_values]"}`},
		{`{"text":"{\"data\":\"{\\\"input_values\\\":42}\"}"}`,
			`{"text":"{\"data\":\"{\\\"input_values\\\":\\\"[REDACTED]\\\"}\"}"}`},
	} {
		raw := []byte(tc.in)
		got := RedactToolInputs(raw)
		if string(got) != tc.want || string(raw) != tc.in || !bytes.Equal(got, RedactToolInputs(got)) {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestToolInputTextFragments(t *testing.T) {
	prose := strings.Repeat("[info] ", 300) + `"input_values" is required`
	if RedactToolText(prose) != prose {
		t.Fatal("ordinary log lines were hidden")
	}
	for _, tc := range []struct{ text, want string }{
		{`[info] plan {"id":"release","input_values":{"code":"orchard"}} done`,
			`[info] plan {"id":"release","input_values":"[REDACTED]"} done`},
		{"plan\n" + `{"input\u005fvalues":3} / [{"input_values":"orchard"}]`,
			"plan\n" + `{"input\u005fvalues":"[REDACTED]"} / [{"input_values":"[REDACTED]"}]`},
		{`note {"result":"{\"input_values\":42}"} end`, `note {"result":"{\"input_values\":\"[REDACTED]\"}"} end`},
		{`tool returned {"input_values":{"code":"orchard`, "[REDACTED]"},
		{`[warn] usage: input_values is required; try {input_values}`, `[warn] usage: input_values is required; try {input_values}`},
		{`[input_values] {"id":1} end`, `[input_values] {"id":1} end`},
	} {
		raw, _ := json.Marshal(tc.text)
		before := bytes.Clone(raw)
		got := RedactToolInputs(raw)
		var text string
		if err := json.Unmarshal(got, &text); err != nil || text != tc.want || !bytes.Equal(raw, before) || !bytes.Equal(got, RedactToolInputs(got)) {
			t.Fatalf("masked %q = %q, want %q (%v)", tc.text, got, tc.want, err)
		}
	}
	if !PrivateInputPreview(`{"text":"[info] tool returned {\"input_values\":{\"code\":\"orchard`) {
		t.Fatal("clipped log prefix retained private inputs")
	}
}
