package secretscan

import (
	"bytes"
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
		`{"raw":"\u003cdiv\u003e`:                               false,
		`{"command":"echo input_values","output":"...`:          false,
		`{"label":"input_values", "active":1`:                   false,
		`{"arguments":{"input\u005fvalues" : {"code":"or`:       true,
		`{"input_values":"[REDACTED]","extra":"lo`:              false,
		`{"input_values":"[REDACTED]","input_values":"orchard"`: true,
	} {
		if got := PrivateInputPreview(preview); got != want {
			t.Errorf("%s: got %v, want %v", preview, got, want)
		}
	}
}
