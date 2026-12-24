// Package skills reads and writes agent skills: folders with a SKILL.md, whose first lines say when an
// agent should use it. It also fetches them from a web address, pinned to an exact version. Nothing
// here runs a file of a skill.
package skills

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	// Main is the file every skill has.
	Main = "SKILL.md"

	maxFiles     = 200
	maxFileBytes = 1 << 20
	maxBytes     = 8 << 20
	maxPath      = 200
	maxDepth     = 8
)

// File is one file of a skill.
type File struct {
	Data       []byte `json:"data"`
	Executable bool   `json:"executable,omitempty"`
}

// Files is a whole skill, by slash paths inside its folder.
type Files map[string]File

var nameShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// CheckName says why name cannot be a skill's folder.
func CheckName(name string) error {
	if !nameShape.MatchString(name) {
		return errors.New("a skill's name has letters, digits, - and _, at most 64")
	}
	return nil
}

// Check says why files cannot be a skill: every path must land inside its folder on any computer, and
// no two may be one file on a disk that ignores case.
func (f Files) Check() error {
	if _, ok := f[Main]; !ok {
		return errors.New("the skill has no " + Main)
	}
	if len(f) > maxFiles {
		return fmt.Errorf("the skill has more than %d files", maxFiles)
	}
	total := 0
	seen := map[string]string{} // folded path of a file or folder, and how it was written
	files := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(f)) {
		if err := checkPath(name); err != nil {
			return err
		}
		if len(f[name].Data) > maxFileBytes {
			return fmt.Errorf("%s is larger than 1 MiB", name)
		}
		total += len(f[name].Data)
		for at := name; at != "."; at = path.Dir(at) {
			folded := strings.ToLower(at)
			if was, some := seen[folded]; some && was != at || files[folded] {
				return fmt.Errorf("%s has the name of another file or folder", name)
			}
			seen[folded] = at
			if at == name {
				files[folded] = true
			}
		}
	}
	if total > maxBytes {
		return errors.New("the skill is larger than 8 MiB")
	}
	if !utf8.Valid(f[Main].Data) {
		return errors.New(Main + " is not text")
	}
	return nil
}

func checkPath(name string) error {
	// Only ASCII: disks disagree about which other letters are the same name.
	bad := func(r rune) bool { return r < ' ' || r > '~' || r == '\\' || r == ':' }
	if len(name) > maxPath || strings.ContainsFunc(name, bad) ||
		name == "." || path.Clean(name) != name || !filepath.IsLocal(name) || strings.Count(name, "/") >= maxDepth {
		return fmt.Errorf("the skill has a file name co:op does not accept: %.80q", name)
	}
	return nil
}

// Digest names exactly these files.
func (f Files) Digest() string {
	hash := sha256.New()
	field := func(data []byte) {
		_ = binary.Write(hash, binary.BigEndian, uint64(len(data)))
		hash.Write(data)
	}
	for _, name := range slices.Sorted(maps.Keys(f)) {
		field([]byte(name))
		field(f[name].Data)
		_ = binary.Write(hash, binary.BigEndian, f[name].Executable)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// Plain is the text of a file a person can read, and whether it is one.
func (f Files) Plain(name string) (string, bool) {
	data := f[name].Data
	return string(data), utf8.Valid(data) && !bytes.ContainsRune(data, 0)
}

// Hidden says whether a file's text has characters a person cannot see but an agent reads: controls,
// and the marks that hide text or turn its direction. The joiner inside an emoji is not one.
func (f Files) Hidden(name string) bool {
	text, plain := f.Plain(name)
	return plain && strings.ContainsFunc(strings.TrimPrefix(text, "\ufeff"), func(r rune) bool {
		return r != '\u200d' && !strings.ContainsRune("\t\n\r", r) && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r))
	})
}

var scriptEndings = []string{".sh", ".bash", ".zsh", ".fish", ".py", ".rb", ".pl", ".php", ".js", ".mjs", ".cjs", ".ts", ".lua", ".ps1", ".bat", ".cmd", ".command", ".exe"}

// Script says whether name is a file made to be run.
func (f Files) Script(name string) bool {
	file := f[name]
	return file.Executable || bytes.HasPrefix(file.Data, []byte("#!")) || bytes.HasPrefix(file.Data, []byte("\x7fELF")) ||
		slices.Contains(scriptEndings, strings.ToLower(path.Ext(name)))
}

// split cuts a SKILL.md into its settings block and the instructions under it.
func split(text string) (settings, body string, some bool) {
	rest, some := strings.CutPrefix(strings.TrimPrefix(text, "\ufeff"), "---\n")
	if !some {
		return "", text, false
	}
	if after, none := strings.CutPrefix(rest, "---\n"); none {
		return "", after, true
	}
	settings, body, some = strings.Cut(rest, "\n---\n")
	if !some {
		if settings, some = strings.CutSuffix(rest, "\n---"); !some {
			return "", text, false
		}
	}
	return settings + "\n", body, true
}

func settingsNode(settings string) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(settings), &doc); err != nil {
		return nil, errors.New("the lines between --- at the top of " + Main + " are not valid YAML")
	}
	if len(doc.Content) == 0 {
		return &yaml.Node{Kind: yaml.MappingNode}, nil
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("the lines between --- at the top of " + Main + " are not a list of settings")
	}
	return doc.Content[0], nil
}

func setting(node *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func normal(data []byte) string { return strings.ReplaceAll(string(data), "\r\n", "\n") }

// Text reads when an agent uses the skill and what it then follows.
func (f Files) Text() (when, body string, err error) {
	settings, body, some := split(normal(f[Main].Data))
	body = strings.TrimLeft(body, "\n")
	if !some {
		return "", body, nil
	}
	node, err := settingsNode(settings)
	if err != nil {
		return "", body, err
	}
	if value := setting(node, "description"); value != nil && value.Kind == yaml.ScalarNode {
		when = strings.Join(strings.Fields(value.Value), " ")
	}
	return when, body, nil
}

// SetText changes the two texts and keeps every other setting of the skill. Texts it already has leave
// the file as it is.
func (f Files) SetText(name, when, body string) error {
	when = strings.Join(strings.Fields(when), " ")
	body = strings.TrimLeft(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	if when == "" {
		return errors.New("say when agents should use the skill")
	}
	if len(when) > 1024 {
		return errors.New("the line that says when to use it is longer than 1024 letters")
	}
	if strings.TrimSpace(body) == "" {
		return errors.New("write the skill's instructions")
	}
	old, some := f[Main]
	if some {
		if oldWhen, oldBody, err := f.Text(); err != nil {
			return err
		} else if oldWhen == when && oldBody == body {
			return nil
		}
	}
	settings, _, _ := split(normal(old.Data))
	node, err := settingsNode(settings)
	if err != nil {
		return err
	}
	set := func(key, value string) {
		scalar := yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
		if at := setting(node, key); at != nil {
			*at = scalar
			return
		}
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, &scalar)
	}
	if setting(node, "name") == nil {
		set("name", name)
	}
	set("description", when)
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := encoder.Encode(node); err != nil {
		return err
	}
	text := "---\n" + out.String() + "---\n\n" + strings.TrimRight(body, "\n") + "\n"
	f[Main] = File{Data: []byte(text), Executable: old.Executable}
	if gotWhen, _, err := f.Text(); err != nil || gotWhen != when {
		return errors.New("the text could not be written to " + Main)
	}
	return nil
}
