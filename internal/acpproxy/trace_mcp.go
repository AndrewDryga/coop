package acpproxy

import (
	"bytes"
	"encoding/json"
	"slices"
)

// redactTraceMCP copies only secret value spans: re-encoding a map would lose duplicate keys,
// field order and the original formatting. The caller still owns the untouched wire bytes.
func redactTraceMCP(line []byte) []byte {
	// An escaped key can spell mcpServers without containing its literal bytes.
	if !bytes.Contains(line, []byte("mcpServers")) && !bytes.Contains(line, []byte(`\u`)) {
		return line
	}
	const malformed = "[REDACTED: malformed MCP frame]"
	if !json.Valid(line) {
		return []byte(malformed)
	}
	// Each level selects object keys; nil selects every array element.
	path := [][]string{{"params"}, {"mcpServers"}, nil, {"env", "headers"}, nil, {"value"}}
	if bytes.HasPrefix(bytes.TrimSpace(line), []byte("[")) {
		// Tracing precedes protocol parsing, so even a refused batch must hide its secrets.
		path = append([][]string{nil}, path...)
	}
	var out bytes.Buffer
	copied := 0
	var walk func(json.RawMessage, int, int) error
	walk = func(raw json.RawMessage, offset, depth int) error {
		if depth == len(path) {
			out.Write(line[copied:offset])
			out.WriteString(`"[REDACTED]"`)
			copied = offset + len(raw)
			return nil
		}
		keys := path[depth]
		opening := json.Delim('{')
		if keys == nil {
			opening = '['
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		token, err := dec.Token()
		if err != nil {
			return err
		}
		if token != opening {
			return nil // no matching field path in this value (including null)
		}
		for dec.More() {
			match := keys == nil
			if keys != nil {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				name, _ := key.(string)
				match = slices.Contains(keys, name)
			}
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				return err
			}
			if match {
				start := offset + int(dec.InputOffset()) - len(value)
				if err := walk(value, start, depth+1); err != nil {
					return err
				}
			}
		}
		_, err = dec.Token()
		return err
	}
	if err := walk(line, 0, 0); err != nil {
		return []byte(malformed)
	}
	if copied == 0 {
		return line
	}
	out.Write(line[copied:])
	return out.Bytes()
}
