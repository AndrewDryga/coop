package secretscan

import (
	"bytes"
	"encoding/json"
)

// RedactToolInputs removes structured input_values from diagnostic copies.
// The worker has no runbook schema telling it which entries are sensitive.
// Keep the operation, IDs and surrounding evidence byte-for-byte, including
// duplicate keys. Never edit the provider frame that the caller forwards.
func RedactToolInputs(raw []byte) []byte {
	if !possibleInputs(raw) {
		return raw
	}
	if !json.Valid(raw) {
		return []byte(redactedInput)
	}
	var out bytes.Buffer
	copied := 0
	if !walkInputValues(raw, func(start, end int) {
		out.Write(raw[copied:start])
		out.WriteString(redactedInput)
		copied = end
	}) {
		return []byte(redactedInput)
	}
	if copied == 0 {
		return raw
	}
	out.Write(raw[copied:])
	return out.Bytes()
}

const redactedInput = `"[REDACTED]"`

func possibleInputs(raw []byte) bool {
	return bytes.Contains(raw, []byte("input_values")) || bytes.Contains(raw, []byte(`\u`))
}

// PrivateInputPreview checks a legacy JSON prefix. A truncated value under
// the protected key must be withheld. Unrelated incomplete text can stay.
func PrivateInputPreview(preview string) bool {
	raw := []byte(preview)
	if !possibleInputs(raw) {
		return false
	}
	private := false
	complete := walkInputValues(raw, func(_, _ int) { private = true })
	return private || !complete
}

// Only a key can be followed by a colon. Inspect the decoded token so
// Unicode escapes in a key work even when the value ends mid-preview.
func walkInputValues(raw []byte, visit func(int, int)) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	for {
		token, err := dec.Token()
		if err != nil {
			return true // no more complete keys in the available prefix
		}
		if token != "input_values" || !bytes.HasPrefix(bytes.TrimLeft(raw[dec.InputOffset():], " \t\r\n"), []byte(":")) {
			continue
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return false
		}
		if string(value) != redactedInput {
			end := int(dec.InputOffset())
			visit(end-len(value), end)
		}
	}
}
