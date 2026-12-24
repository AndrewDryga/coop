package secretscan

import (
	"bytes"
	"encoding/json"
	"strings"
)

// RedactToolInputs removes structured input_values from diagnostic copies.
// The worker has no runbook schema telling it which entries are sensitive.
// Never edit the provider frame that the caller forwards.
func RedactToolInputs(raw []byte) []byte {
	if !possibleInputs(raw) {
		return raw
	}
	if !json.Valid(raw) {
		return []byte(redactedInput)
	}
	budget := inputBudget(maxQuotedBytes)
	return budget.redact(raw, 0)
}

const (
	redactedInput  = `"[REDACTED]"`
	maxQuotedDepth = 4
	maxQuotedBytes = 8 << 20
)

type inputBudget int

func possibleInputs(raw []byte) bool {
	return bytes.Contains(raw, []byte("input_values")) || bytes.Contains(raw, []byte(`\u`))
}

// Only replace spans with private values. Re-encoding a map would erase
// duplicate keys, change large numbers and rewrite unrelated evidence.
func (budget *inputBudget) redact(raw []byte, depth int) []byte {
	var out bytes.Buffer
	copied := 0
	if !budget.walk(raw, depth, func(start, end int, replacement []byte) {
		out.Write(raw[copied:start])
		out.Write(replacement)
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

// PrivateInputPreview checks a legacy JSON prefix. A truncated value under
// the protected key must be withheld. Unrelated incomplete text can stay.
func PrivateInputPreview(preview string) bool {
	if preview == "[REDACTED]" {
		return true // an incomplete structured result was omitted during replay
	}
	raw := []byte(preview)
	if !possibleInputs(raw) {
		return false
	}
	budget := inputBudget(maxQuotedBytes)
	return !budget.walk(raw, 0, nil)
}

// A nil visitor checks a preview, returning false on the first private
// input. A full frame is valid JSON, but an old preview can end in a string.
func (budget *inputBudget) walk(raw []byte, depth int, visit func(int, int, []byte)) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	for {
		before := int(dec.InputOffset())
		token, err := dec.Token()
		if err != nil {
			if visit == nil {
				return budget.quoted(previewString(raw[before:]), depth, nil, 0, 0)
			}
			return true
		}
		text, ok := token.(string)
		if !ok {
			continue
		}
		end := int(dec.InputOffset())
		// Only a key can be followed by a colon. Decode its Unicode escapes
		// even if the following value ends mid-preview.
		if !bytes.HasPrefix(bytes.TrimLeft(raw[end:], " \t\r\n"), []byte(":")) {
			if !budget.quoted(text, depth, visit, before+bytes.IndexByte(raw[before:end], '"'), end) {
				return false
			}
			continue
		}
		if text != "input_values" {
			continue
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return false
		}
		if string(value) != redactedInput {
			if visit == nil {
				return false
			}
			end = int(dec.InputOffset())
			visit(end-len(value), end, []byte(redactedInput))
		}
	}
}

// MCP text blocks and arguments can hold another JSON document. Bound all
// nested copies together and omit only the string that exceeds the limit.
func (budget *inputBudget) quoted(text string, depth int, visit func(int, int, []byte), start, end int) bool {
	body := strings.TrimLeft(text, " \n\r\t")
	if len(body) == 0 || body[0] != '{' && body[0] != '[' || !strings.Contains(body, "input_values") && !strings.Contains(body, `\u`) {
		return true
	}
	if depth >= maxQuotedDepth || len(text) > int(*budget) {
		if visit == nil {
			return false
		}
		visit(start, end, []byte(redactedInput))
		return true
	}
	*budget -= inputBudget(len(text))
	raw := []byte(text)
	if visit == nil {
		return budget.walk(raw, depth+1, nil)
	}
	// A producer may already have clipped the inner JSON. Hide that
	// string if its prefix includes a private field. Keep plain text.
	if !json.Valid(raw) {
		if !budget.walk(raw, depth+1, nil) {
			visit(start, end, []byte(redactedInput))
		}
		return true
	}
	if clean := budget.redact(raw, depth+1); !bytes.Equal(clean, raw) {
		// A short input (for example 1) grows when masked. Account for
		// the larger copy now so replay cannot lose unrelated fields.
		growth := inputBudget(max(0, len(clean)-len(raw)))
		if growth > *budget {
			visit(start, end, []byte(redactedInput))
			return true
		}
		*budget -= growth
		quoted, _ := json.Marshal(string(clean))
		visit(start, end, quoted)
	}
	return true
}

// Token cannot return the unfinished string. Complete its available
// prefix, dropping at most the trailing partial escape (such as \u00).
func previewString(raw []byte) string {
	raw = bytes.TrimLeft(raw, " \t\r\n,:")
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	buf := append(bytes.Clone(raw), '"')
	var text string
	if json.Unmarshal(buf, &text) == nil {
		return text
	}
	if at := bytes.LastIndexByte(raw, '\\'); at > 0 && len(raw)-at <= 5 {
		buf[at] = '"'
		_ = json.Unmarshal(buf[:at+1], &text)
	}
	return text
}
