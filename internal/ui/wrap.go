package ui

import "strings"

// WrapLines wraps plain display text to width before callers add ANSI styling. Long tokens are
// split rather than left to the terminal, where an implicit wrap can corrupt a live region.
func WrapLines(text string, width int) []string {
	if width < 1 {
		width = 1
	}
	var lines []string
	line := ""
	for word := range strings.FieldsSeq(text) {
		n := len([]rune(word))
		if line != "" {
			if len([]rune(line))+1+n <= width {
				line += " " + word
				continue
			}
			lines = append(lines, line)
		}
		if n > width {
			runes := []rune(word)
			for len(runes) > width {
				lines = append(lines, string(runes[:width]))
				runes = runes[width:]
			}
			word = string(runes)
		}
		line = word
	}
	return append(lines, line)
}

// PrefixedLines wraps a value under its label. A long indivisible value gets its own indented
// row, keeping canonical targets and commands readable rather than squeezing them after a label.
func PrefixedLines(prefix, value string, width int) []string {
	available := width - len([]rune(prefix))
	if available <= 0 {
		return WrapLines(prefix+value, width)
	}
	if !strings.ContainsAny(value, " \t\n") && len([]rune(value)) > available {
		lines := []string{strings.TrimSpace(prefix)}
		for _, line := range WrapLines(value, width-2) {
			lines = append(lines, "  "+line)
		}
		return lines
	}
	wrapped := WrapLines(value, available)
	indent := strings.Repeat(" ", width-available)
	for i := range wrapped {
		if i == 0 {
			wrapped[i] = prefix + wrapped[i]
		} else {
			wrapped[i] = indent + wrapped[i]
		}
	}
	return wrapped
}
