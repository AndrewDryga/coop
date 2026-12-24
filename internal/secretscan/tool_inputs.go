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
func possibleToolText(text string) bool {
	return strings.ContainsAny(text, "{[") && strings.Contains(text, `"`) &&
		(strings.Contains(text, "input_values") || strings.Contains(text, `\u`))
}

func (budget *inputBudget) quoted(text string, depth int, visit func(int, int, []byte), start, end int) bool {
	if !possibleToolText(text) {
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
	clean, ok := budget.fragments(raw, depth+1, visit == nil)
	if visit == nil {
		return ok
	}
	if !ok {
		visit(start, end, []byte(redactedInput))
		return true
	}
	if !bytes.Equal(clean, raw) {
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

// A terminal line can contain a timestamp, prose and several JSON results.
// Parse complete documents separately. If a private value is clipped there is
// no reliable end position, so omit the enclosing string. Bound speculative
// parses of brackets in prose as well as the total decoded bytes.
func (budget *inputBudget) fragments(raw []byte, depth int, preview bool) ([]byte, bool) {
	var out bytes.Buffer
	copied, pos := 0, 0
	for attempts := 0; ; {
		at := bytes.IndexAny(raw[pos:], "{[")
		if at < 0 {
			break
		}
		pos += at
		doc := raw[pos:]
		// A log level such as [info] is not the start of JSON.
		next := bytes.TrimLeft(doc[1:], " \t\r\n")
		if len(next) == 0 || (doc[0] == '{' && next[0] != '"') ||
			(doc[0] == '[' && !strings.ContainsRune(`"[{0123456789-tfn`, rune(next[0]))) {
			pos++
			continue
		}
		if attempts >= 256 {
			return nil, false
		}
		attempts++
		dec := json.NewDecoder(bytes.NewReader(doc))
		var piece json.RawMessage
		if err := dec.Decode(&piece); err != nil {
			n := len(doc)
			if syntax, ok := err.(*json.SyntaxError); ok {
				n = int(syntax.Offset)
			}
			if n > int(*budget) {
				return nil, false
			}
			*budget -= inputBudget(n)
			if !budget.walk(doc[:n], depth, nil) {
				return nil, false
			}
			pos++
			continue
		}
		if preview {
			if !budget.walk(piece, depth, nil) {
				return nil, false
			}
		} else if clean := budget.redact(piece, depth); !bytes.Equal(piece, clean) {
			out.Write(raw[copied:pos])
			out.Write(clean)
			copied = pos + len(piece)
		}
		pos += len(piece)
	}
	if copied == 0 {
		return raw, true
	}
	out.Write(raw[copied:])
	return out.Bytes(), true
}

// RedactToolText applies the same rule to a diagnostic field that was
// already decoded, such as a tool title. Keep its original spelling.
func RedactToolText(text string) string {
	if !possibleToolText(text) {
		return text
	}
	if len(text) <= maxQuotedBytes {
		budget := inputBudget(maxQuotedBytes - len(text))
		if clean, ok := budget.fragments([]byte(text), 1, false); ok {
			return string(clean)
		}
	}
	return "[REDACTED]"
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
