package acpproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	traceMCPKey      = regexp.MustCompile(`(?i)mcpServers`)
	traceTerminalKey = regexp.MustCompile(`(?i)terminal_output_delta`)
)

// redactTraceMCP copies only secret value spans: re-encoding a map would lose duplicate keys,
// field order and the original formatting. The caller still owns the untouched wire bytes.
func redactTraceMCP(line []byte) []byte {
	escaped := bytes.Contains(line, []byte(`\u`))
	mcp := escaped || traceMCPKey.Match(line)
	chunk := escaped || bytes.Contains(line, []byte("_chunk"))
	terminal := escaped || traceTerminalKey.Match(line)
	if !mcp && !chunk && !terminal {
		return line
	}
	if !json.Valid(line) {
		return []byte(malformedTrace)
	}
	if mcp {
		line = maskTracePath(line, [][]string{{"params"}, {"mcpServers"}, nil, {"env", "headers"}, nil, {"value"}}, false)
	}
	// A trace can start mid-stream. A value split across frames might
	// arrive without its key, so log the size and keep the event metadata.
	if chunk {
		line = maskTracePath(line, [][]string{{"params"}, {"update"}, {"content"}, {"text"}}, true)
	}
	if terminal {
		line = maskTracePath(line, [][]string{{"params"}, {"update"}, {"_meta"}, {"terminal_output_delta"}, {"data"}}, true)
	}
	return line
}

const malformedTrace = "[REDACTED: malformed MCP frame]"

// Each level selects object keys. A nil level selects every array element.
func maskTracePath(line []byte, path [][]string, fragment bool) []byte {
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
			var text string
			if fragment && json.Unmarshal(raw, &text) == nil {
				fmt.Fprintf(&out, `"[stream fragment, %d bytes]"`, len(text))
			} else {
				out.WriteString(`"[REDACTED]"`)
			}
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
				match = slices.ContainsFunc(keys, func(key string) bool { return strings.EqualFold(key, name) })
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
		return []byte(malformedTrace)
	}
	if copied == 0 {
		return line
	}
	out.Write(line[copied:])
	return out.Bytes()
}
