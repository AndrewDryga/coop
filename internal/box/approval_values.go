package box

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The review of an agent's own settings and plugins never carries their text: they can hold keys.
// The desktop app asks for the changed lines on their own, for the exact review a person has open,
// and gets them with every value that looks like a key hidden.

// HiddenValue stands for a value left out of ApprovalFileText.
const HiddenValue = "••••••"

const (
	approvalTextFiles = 200
	approvalTextRows  = 4000
)

// ApprovalFileText is the changed text of one file of a settings or plugins review.
type ApprovalFileText struct {
	// Change is the path of the review's change this file belongs to, and Path the file's own:
	// a plugin folder is one change that holds many files.
	Change, Path string
	// Operation is create, modify, delete or mode.
	Operation string
	Diff      []HostFileDiffRow
}

// ReadApprovalFileText is the text behind the personal review digest names. It is refused when
// that review is no longer the one that waits.
func ReadApprovalFileText(cfg *config.Config, repo, digest string) ([]ApprovalFileText, error) {
	groups, err := ReviewApprovalGroups(cfg, repo)
	if err != nil {
		return nil, err
	}
	hidden := slices.DeleteFunc(groups, func(r HostFilesReview) bool {
		kind := r.PersonalKind()
		return kind != "settings" && kind != "plugins"
	})
	if len(hidden) == 0 {
		return nil, errors.New("no settings or plugins wait for approval")
	}
	review, ok := FindApprovalGroup(hidden, digest)
	if !ok {
		return nil, ErrHostFilesChanged
	}
	h := review.personal.home
	approved, err := h.read()
	if err != nil {
		return nil, err
	}
	var out []ApprovalFileText
	for _, change := range review.Changes {
		if change.Refused != "" {
			continue
		}
		path := strings.TrimPrefix(change.Path, h.sub+"/")
		old, had := approved.Files[path]
		data, has := review.personal.draft.Files[path]
		if personalHash(old.Data, had) != change.BaseSHA256 {
			return nil, ErrHostFilesChanged
		}
		if h.kind != "plugins" {
			out = append(out, ApprovalFileText{change.Path, change.Path, change.Operation, hiddenDiff(change.Path, old.Data, data.Data)})
			continue
		}
		var before, after map[string]personalFile
		if had {
			if before, err = h.checkedPlugins(old, false); err != nil {
				return nil, err
			}
		}
		if has {
			if after, err = h.checkedPlugins(data, review.personal.id == ""); err != nil {
				return nil, err
			}
		}
		out = append(out, folderText(change.Path, before, after)...)
	}
	return out, nil
}

// folderText is each file that differs between two versions of a folder. What does not fit is
// counted, never dropped in silence.
func folderText(change string, before, after map[string]personalFile) []ApprovalFileText {
	paths := slices.Collect(maps.Keys(before))
	for path := range after {
		if _, ok := before[path]; !ok {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	var out []ApprovalFileText
	rows, more := 0, 0
	for _, path := range paths {
		old, had := before[path]
		now, has := after[path]
		if had && has && bytes.Equal(old.Data, now.Data) && old.Executable == now.Executable {
			continue
		}
		if len(out) == approvalTextFiles {
			more++
			continue
		}
		file := ApprovalFileText{Change: change, Path: filepath.Join(change, path), Operation: "modify"}
		switch {
		case !had:
			file.Operation = "create"
		case !has:
			file.Operation = "delete"
		case bytes.Equal(old.Data, now.Data):
			file.Operation = "mode"
		}
		if has && now.Executable && !old.Executable {
			file.Diff = append(file.Diff, HostFileDiffRow{Kind: "note", Text: "Can be run as a program."})
		}
		if rows < approvalTextRows {
			file.Diff = append(file.Diff, hiddenDiff(path, old.Data, now.Data)...)
		} else {
			file.Diff = append(file.Diff, HostFileDiffRow{Kind: "note", Text: "Not shown: the folder changes too many lines. Open it to read this file."})
		}
		rows += len(file.Diff)
		out = append(out, file)
	}
	if more > 0 {
		out = append(out, ApprovalFileText{Change: change, Path: change, Operation: "modify",
			Diff: []HostFileDiffRow{{Kind: "note", Text: fmt.Sprintf("%d more files changed. Open the folder to read them.", more)}}})
	}
	return out
}

// hiddenDiff compares the real lines, so a changed key still shows as a changed line, and writes
// them with their keys hidden.
func hiddenDiff(path string, before, after []byte) []HostFileDiffRow {
	note := func(text string) []HostFileDiffRow { return []HostFileDiffRow{{Kind: "note", Text: text}} }
	for _, data := range [][]byte{before, after} {
		if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
			return note("Not a text file, so its change cannot be shown.")
		}
	}
	a, short := settingLines(before)
	b, brief := settingLines(after)
	if !short || !brief {
		return note(fmt.Sprintf("More than %d lines, so its change cannot be shown.", maxHostFileDiffLines))
	}
	all, _, _ := ui.LineDiff(a, b)
	toml := strings.HasSuffix(path, ".toml")
	was, now := hideValues(a, toml), hideValues(b, toml)
	rows := make([]HostFileDiffRow, 0, len(all))
	keep := make([]bool, len(all))
	i, j := 0, 0
	for at, line := range all {
		row := HostFileDiffRow{Kind: "context"}
		switch line[:2] {
		case "- ":
			row.Kind, row.Text = "remove", was[i]
			i++
		case "+ ":
			row.Kind, row.Text = "add", now[j]
			j++
		default:
			row.Text = now[j]
			i, j = i+1, j+1
		}
		if row.Kind != "context" {
			for k := max(0, at-hostFileDiffContext); k <= min(len(all)-1, at+hostFileDiffContext); k++ {
				keep[k] = true
			}
		}
		rows = append(rows, row)
	}
	var out []HostFileDiffRow
	for at, row := range rows {
		if keep[at] {
			out = append(out, row)
		} else if at == 0 || keep[at-1] {
			out = append(out, HostFileDiffRow{Kind: "gap"})
		}
	}
	return out
}

// settingLines is a file's lines, and false when they are more than a review shows. JSON written
// on one line is laid out first: as one line it shows neither what changed nor which value is a key.
func settingLines(data []byte) ([]string, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, true
	}
	// Laid out without its indentation first: deep nesting would make that many times the file.
	var laid bytes.Buffer
	if json.Indent(&laid, data, "", "") == nil {
		if bytes.Count(laid.Bytes(), []byte("\n")) >= maxHostFileDiffLines {
			return nil, false
		}
		laid.Reset()
		_ = json.Indent(&laid, data, "", "  ")
		data = laid.Bytes()
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	return lines, len(lines) <= maxHostFileDiffLines
}

const keyWord = `(?:token|secret|passw|passphrase|pass\b|pwd|credential|creds?\b|authorization|cookie|private|signature|api[-_]?key|access[-_]?key|auth[-_]?key|[-_]key|\bkey|\bpin\b)`

const quotedValue = `"(?:[^"\\]|\\.)*(?:"|$)|'[^']*(?:'|$)`

var (
	// A key's own name, then its value: JSON, TOML, an environment assignment or a header. The
	// first form of a value is JSON written inside a JSON string.
	namedValue = regexp.MustCompile(`(?i)([\w.\-]*` + keyWord + `[\w.\-]*(?:\\?["'])?\s*[:=]\s*)(\\"(?:[^"\\]|\\\\.)*(?:\\"|$)|` + quotedValue + `|[^\s,;}\]"'\[{\\]+)`)
	// The same as a command's flag, with the value after = or a space, or as the next string.
	flagValue   = regexp.MustCompile(`(?i)(--?[\w\-]*` + keyWord + `[\w\-]*(?:["']\s*,\s*["']|=|\s+))([^\s"',]+)`)
	userValue   = regexp.MustCompile(`((?:-u|--user)(?:["']\s*,\s*["']|=|\s*)[^\s:"',/]+:)[^\s"',/]+`)
	loginWord   = regexp.MustCompile(`^(\s*["'][^\s:"',/]+:)[^\s"',/]+`)
	mysqlValue  = regexp.MustCompile(`(\bmysql\w*\b.*\s-p)[^\s"',]+`)
	schemeValue = regexp.MustCompile(`(?i)\b((?:bearer|basic)\s+)[^\s"',]+`)
	headerValue = regexp.MustCompile(`(?i)((?:authorization|cookie)\s*[:=]\s*)[^"']+`)
	urlUser     = regexp.MustCompile(`(://)[^/\s@"']+@`)
	urlQuery    = regexp.MustCompile(`([?&][^=\s&"']+=)[^&\s"'#]+`)
	keyShape    = regexp.MustCompile(`\b(?:sk-|gh[pousr]_|github_pat_|xox[a-z]-|AKIA|AIza|eyJ|glpat-)[\w.\-]{6,}`)
	longWord    = regexp.MustCompile(`[A-Za-z0-9_+=\-]{24,}`)
	quotedText  = regexp.MustCompile(quotedValue)
	plainValue  = regexp.MustCompile(`^(?:true|false|null|-?[\d.]{1,7})$`)
	// A setting whose value is a command, whatever its name says it returns.
	commandName = regexp.MustCompile(`(?i)(?:helper|export|refresh|command|cmd|script)\\?["']?\s*[:=]\s*$`)
	// Headers on one line, and a list of keys on one line.
	inlineGroup = regexp.MustCompile(`(?i)(?:headers["']?\s*[:=]\s*\{[^}]*(?:\}|$)|` + keyWord + `[\w.\-]*["']?\s*[:=]\s*\[[^\]]*(?:\]|$))`)
	groupValue  = regexp.MustCompile(`([:=\[,]\s*)(` + quotedValue + `)(\s*[:=])?`)
	opensGroup  = regexp.MustCompile(`(?i)(?:headers|` + keyWord + `)[\w.\-]*["']?\s*[:=]\s*[\[{]\s*$`)
	groupHead   = regexp.MustCompile(`^\s*\[+([^\[\]]+)\]+\s*(?:#.*)?$`)
	serverName  = regexp.MustCompile(`^\s*mcp_servers\.(?:"[^"]*"|'[^']*'|[^.]+)`)
	secretHead  = regexp.MustCompile(`(?i)(?:` + keyWord + `|headers)`)
	opensText   = regexp.MustCompile(`(?i)` + keyWord + `[\w.\-]*["']?\s*=\s*("""|''')`)
	flagAlone   = regexp.MustCompile(`(?i)["']--?[\w\-]*` + keyWord + `[\w\-]*["']\s*,?\s*$`)
	userAlone   = regexp.MustCompile(`["'](?:-u|--user)["']\s*,?\s*$`)
	lineName    = regexp.MustCompile(`^\s*["']?([\w.\-]+)["']?\s*[:=]`)
	startsKey   = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	keyBody     = regexp.MustCompile(`^\s*["']?[A-Za-z0-9+/=]+["']?,?\s*$`)
)

// opens are the parts of a server a person decides on. A box chooses the server's name, so the
// name alone never hides them.
func opens(line string) bool {
	name := lineName.FindStringSubmatch(line)
	return name != nil && slices.Contains([]string{"command", "args", "url", "type", "cwd", "transport"}, strings.ToLower(name[1]))
}

func isComment(line string) bool {
	line = strings.TrimSpace(line)
	return strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//")
}

// hideValues is the lines with every value that looks like a key replaced, one for one. It hides
// too much rather than too little; names, commands and addresses stay readable. Text that goes
// over several lines is hidden only in a form that ends by itself, so no line can hide the file
// below it. toml: the file has multi-line strings.
func hideValues(lines []string, toml bool) []string {
	out := make([]string, len(lines))
	// Every string after the name goes. A line with no name is an item of a list.
	hide := func(line string) string {
		at := 0
		if name := lineName.FindStringIndex(line); name != nil {
			at = name[1]
		}
		name, value := line[:at], line[at:]
		if quotedText.MatchString(value) {
			return name + quotedText.ReplaceAllString(value, `"`+HiddenValue+`"`)
		}
		if word := strings.Trim(value, " \t\r,[]{}"); word == "" || plainValue.MatchString(word) {
			return line
		}
		return name + " " + HiddenValue
	}
	depth, shown, section, next, login, until, pem := 0, 0, false, false, false, "", false
	for i, line := range lines {
		line = clipLine(line)
		if until != "" {
			out[i] = HiddenValue
			if strings.Contains(line, until) {
				until = ""
			}
			continue
		}
		if pem = pem && keyBody.MatchString(line); pem {
			out[i] = HiddenValue
			continue
		}
		if startsKey.MatchString(line) {
			at := startsKey.FindStringIndex(line)
			out[i], pem = hideInLine(line[:at[0]])+HiddenValue, true
			continue
		}
		if isComment(line) {
			out[i] = hideInLine(line)
			continue
		}
		if head := groupHead.FindStringSubmatch(line); toml && head != nil && depth == 0 {
			section, next, login = secretHead.MatchString(serverName.ReplaceAllString(head[1], "")), false, false
			out[i] = line
			continue
		}
		if quote := opensText.FindStringSubmatchIndex(line); toml && quote != nil {
			mark := line[quote[2]:quote[3]]
			// Only a string that ends later in the file goes over several lines.
			if !strings.Contains(line[quote[3]:], mark) && slices.ContainsFunc(lines[i+1:], func(l string) bool { return strings.Contains(l, mark) }) {
				until = mark
			}
			out[i] = line[:quote[2]] + HiddenValue
			continue
		}
		bare := quotedText.ReplaceAllString(line, "")
		moved := strings.Count(bare, "{") + strings.Count(bare, "[") - strings.Count(bare, "}") - strings.Count(bare, "]")
		open := shown > 0 || opens(line)
		switch {
		case next || (depth > 0 || section) && !open:
			out[i] = hide(line)
			next = false
		case login:
			out[i] = hideInLine(loginWord.ReplaceAllString(line, "${1}"+HiddenValue))
		default:
			out[i] = hideInLine(line)
		}
		if open {
			shown = max(0, shown+moved)
		}
		switch {
		case depth > 0:
			depth = max(0, depth+moved)
		case !open && opensGroup.MatchString(line):
			depth = max(1, moved)
		}
		next, login = flagAlone.MatchString(line), userAlone.MatchString(line)
	}
	return out
}

// clipLine is as much of a line as a review shows. A word cut at the end goes, since half a key
// is not recognized as one.
func clipLine(line string) string {
	if len(line) <= maxHostFileLineBytes {
		return line
	}
	line = strings.ToValidUTF8(line[:maxHostFileLineBytes], "")
	if at := strings.LastIndexAny(line, " \t,"); at > 0 {
		line = line[:at]
	} else {
		line = HiddenValue
	}
	return line + " … (the line is longer)"
}

func hideInLine(line string) string {
	line = headerValue.ReplaceAllString(line, "${1}"+HiddenValue)
	line = schemeValue.ReplaceAllString(line, "${1}"+HiddenValue)
	line = inlineGroup.ReplaceAllStringFunc(line, func(group string) string {
		return groupValue.ReplaceAllStringFunc(group, func(found string) string {
			parts := groupValue.FindStringSubmatch(found)
			if parts[3] != "" {
				return found
			}
			return parts[1] + `"` + HiddenValue + `"`
		})
	})
	line = namedValue.ReplaceAllStringFunc(line, func(found string) string {
		parts := namedValue.FindStringSubmatch(found)
		name, value := parts[1], parts[2]
		word := strings.TrimLeft(value, `\"'`)
		// A command, or a value read from somewhere else, is what a person decides on.
		if word == "" || strings.HasPrefix(word, "$") || strings.HasPrefix(word, "`") || commandName.MatchString(name) || plainValue.MatchString(value) {
			return found
		}
		quote := value[:len(value)-len(word)]
		return name + quote + HiddenValue + quote
	})
	line = flagValue.ReplaceAllStringFunc(line, func(found string) string {
		parts := flagValue.FindStringSubmatch(found)
		if strings.HasPrefix(parts[2], "$") || strings.HasPrefix(parts[2], "`") {
			return found
		}
		return parts[1] + HiddenValue
	})
	line = userValue.ReplaceAllString(line, "${1}"+HiddenValue)
	line = mysqlValue.ReplaceAllString(line, "${1}"+HiddenValue)
	line = urlUser.ReplaceAllString(line, "${1}"+HiddenValue+"@")
	line = urlQuery.ReplaceAllString(line, "${1}"+HiddenValue)
	line = keyShape.ReplaceAllString(line, HiddenValue)
	return longWord.ReplaceAllStringFunc(line, func(word string) string {
		if strings.ContainsAny(word, "0123456789") && strings.IndexFunc(word, func(r rune) bool { return r >= 'A' && r <= 'z' }) >= 0 {
			return HiddenValue
		}
		return word
	})
}
